package controller

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/kgateway-dev/kgateway/v2/api/conditions"
	"github.com/kgateway-dev/kgateway/v2/pkg/sds/testutils"
)

// TestXdsCAReplacedWhileGatewayNotDeployed tests that a new xDS CA reaches the ConfigMap
// of a Gateway whose objects are not deployed, and changes nothing else. It covers these
// reasons the objects are not deployed:
//   - a rejected bootstrap overlay;
//   - an invalid parametersRef;
//   - a deploy that fails before it applies the ConfigMap.
//
// It also tests that:
//   - a failed write of the CA is retried;
//   - a Gateway that was never deployed still has no ConfigMap.
//
// The test starts its own controller with xDS TLS on. Turning it on in ControllerSuite
// would add ca.crt to the ConfigMap of every Gateway the other tests create.
func TestXdsCAReplacedWhileGatewayNotDeployed(t *testing.T) {
	ctx := context.Background()

	// reconcileAnnotation is set as a Gateway infrastructure annotation. The deployer adds
	// it to every object it renders, so setting it makes the next deploy update every
	// object. Setting it also changes the Gateway's generation, which waitForReconciled
	// checks.
	const reconcileAnnotation = "xds-ca-test/reconcile"
	annotate := func(gw *gwv1.Gateway) {
		gw.Spec.Infrastructure.Annotations = map[gwv1.AnnotationKey]gwv1.AnnotationValue{reconcileAnnotation: "true"}
	}

	// Write the controller's serving certificate and the xDS CA.
	dir := t.TempDir()
	certPath, keyPath, caPath := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"), filepath.Join(dir, "ca.crt")
	writeXdsTLS := func(keyPEM, certPEM, caPEM []byte) {
		require.NoError(t, os.WriteFile(keyPath, keyPEM, 0o600))
		require.NoError(t, os.WriteFile(certPath, certPEM, 0o600))
		require.NoError(t, os.WriteFile(caPath, caPEM, 0o600))
	}
	key1, cert1, ca1 := testutils.MustSelfSignedPEM()
	writeXdsTLS(key1, cert1, ca1)

	// Start a controller with xDS TLS. A serving certificate change reconciles every Gateway.
	certWatcher, err := certwatcher.New(certPath, keyPath)
	require.NoError(t, err)
	s := &ControllerSuite{gatewayConfig: func(cfg *GatewayConfig) {
		cfg.ControlPlane.XdsTLS = true
		cfg.ControlPlane.XdsTlsCaPath = caPath
		cfg.CertWatcher = certWatcher
	}}
	s.SetT(t)

	// Tear down even when SetupSuite fails after it starts envtest.
	t.Cleanup(func() {
		if s.env != nil {
			s.TearDownSuite()
		}
	})
	s.SetupSuite()

	// Deploy a Gateway, then reject its overlay.
	rejected := types.NamespacedName{Name: "xds-ca-overlay-rejected", Namespace: defaultNamespace}
	s.createGatewayWithOverlay(rejected, `{"stats_flush_interval": "10s"}`)
	s.waitForBootstrapApplied(rejected, metav1.ConditionTrue, conditions.KgatewayReasonBootstrapApplied, false)
	s.waitForXdsCACert(rejected, ca1)
	s.updateOverlay(rejected, `{"layerd_runtime": {}}`)
	s.waitForBootstrapApplied(rejected, metav1.ConditionFalse, conditions.KgatewayReasonBootstrapValidationFailed, false)

	// Deploy a Gateway, then break its parametersRef, so nothing is rendered.
	unrendered := types.NamespacedName{Name: "xds-ca-params-invalid", Namespace: defaultNamespace}
	s.createGatewayWithOverlay(unrendered, `{"stats_flush_interval": "10s"}`)
	s.waitForBootstrapApplied(unrendered, metav1.ConditionTrue, conditions.KgatewayReasonBootstrapApplied, false)
	s.waitForXdsCACert(unrendered, ca1)
	s.updateGateway(unrendered, func(gw *gwv1.Gateway) {
		gw.Spec.Infrastructure.ParametersRef.Kind = "InvalidKindName"
	})
	s.waitForBootstrapApplied(unrendered, "", "", true)

	// Create a Gateway whose overlay is rejected from the start, so it has no ConfigMap.
	created := types.NamespacedName{Name: "xds-ca-new", Namespace: defaultNamespace}
	s.createGatewayWithOverlay(created, `{"layerd_runtime": {}}`)
	s.waitForBootstrapApplied(created, metav1.ConditionFalse, conditions.KgatewayReasonBootstrapValidationFailed, true)

	// Deploy a Gateway and reject its overlay. Then deny updates to its ConfigMap, so the
	// controller cannot write a new CA to it.
	writeDenied := types.NamespacedName{Name: "xds-ca-write-denied", Namespace: defaultNamespace}
	s.createGatewayWithOverlay(writeDenied, `{"stats_flush_interval": "10s"}`)
	s.waitForBootstrapApplied(writeDenied, metav1.ConditionTrue, conditions.KgatewayReasonBootstrapApplied, false)
	s.waitForXdsCACert(writeDenied, ca1)
	s.updateOverlay(writeDenied, `{"layerd_runtime": {}}`)
	s.waitForBootstrapApplied(writeDenied, metav1.ConditionFalse, conditions.KgatewayReasonBootstrapValidationFailed, false)
	allowConfigMapUpdates := s.denyUpdates("configmaps", &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: writeDenied.Name, Namespace: writeDenied.Namespace},
	})

	// Deploy a Gateway and deny updates to its ServiceAccount. Then set the annotation.
	// The deploy applies the ServiceAccount before the ConfigMap, so each deploy now fails
	// before it reaches the ConfigMap.
	deployFails := types.NamespacedName{Name: "xds-ca-deploy-fails", Namespace: defaultNamespace}
	s.createGatewayWithOverlay(deployFails, `{"stats_flush_interval": "10s"}`)
	s.waitForBootstrapApplied(deployFails, metav1.ConditionTrue, conditions.KgatewayReasonBootstrapApplied, false)
	s.waitForXdsCACert(deployFails, ca1)
	s.denyUpdates("serviceaccounts", &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: deployFails.Name, Namespace: deployFails.Namespace},
	})
	s.updateGateway(deployFails, annotate)
	s.waitForReconciled(deployFails)

	// Record the objects of the two existing Gateways.
	type gatewayObjects struct {
		dep *appsv1.Deployment
		svc *corev1.Service
		cm  *corev1.ConfigMap
	}
	existing := []types.NamespacedName{rejected, unrendered}
	before := map[types.NamespacedName]gatewayObjects{}
	for _, key := range existing {
		objs := gatewayObjects{dep: &appsv1.Deployment{}, svc: &corev1.Service{}, cm: &corev1.ConfigMap{}}
		s.Require().NoError(s.client.Get(ctx, key, objs.dep))
		s.Require().NoError(s.client.Get(ctx, key, objs.svc))
		s.Require().NoError(s.client.Get(ctx, key, objs.cm))
		before[key] = objs
	}

	// Replace the CA and the serving certificate.
	key2, cert2, ca2 := testutils.MustSelfSignedPEMRotation1()
	writeXdsTLS(key2, cert2, ca2)
	s.Require().NoError(certWatcher.ReadCertificate())

	for _, key := range existing {
		// Only ca.crt changes in the ConfigMap.
		s.waitForXdsCACert(key, ca2)
		got := &corev1.ConfigMap{}
		s.Require().NoError(s.client.Get(ctx, key, got))
		wantData := maps.Clone(before[key].cm.Data)
		wantData["ca.crt"] = string(ca2)
		s.Equal(wantData, got.Data, "only ca.crt should change for Gateway %s", key)
		s.Equal(before[key].cm.Labels, got.Labels, "the labels should not change for Gateway %s", key)
		s.Equal(before[key].cm.OwnerReferences, got.OwnerReferences, "the owner should not change for Gateway %s", key)

		// The controller's apply still owns ca.crt, so a later apply that leaves ca.crt out
		// removes it.
		var applied bool
		for _, mf := range got.ManagedFields {
			if mf.Manager != gatewayControllerName {
				continue
			}
			s.Equal(metav1.ManagedFieldsOperationApply, mf.Operation, "the controller should write the ConfigMap only by applying it")
			s.Require().NotNil(mf.FieldsV1)
			s.Contains(mf.FieldsV1.GetRawString(), `"f:ca.crt"`, "the controller's apply should own ca.crt")
			applied = true
		}
		s.True(applied, "the controller should own fields of the ConfigMap of Gateway %s", key)

		// The Deployment and the Service are unchanged.
		for _, obj := range []client.Object{before[key].dep, before[key].svc} {
			cur := obj.DeepCopyObject().(client.Object)
			s.Require().NoError(s.client.Get(ctx, key, cur))
			s.Equal(obj.GetResourceVersion(), cur.GetResourceVersion(), "writing the CA should leave %T of Gateway %s unchanged", obj, key)
		}
	}

	// The Gateway whose deploy fails gets the new CA. The deploy did not write it: neither
	// the ConfigMap nor the ServiceAccount has the annotation.
	s.waitForXdsCACert(deployFails, ca2)
	cm := &corev1.ConfigMap{}
	s.Require().NoError(s.client.Get(ctx, deployFails, cm))
	s.NotContains(cm.Annotations, reconcileAnnotation, "the deploy should fail before it applies the ConfigMap")
	sa := &corev1.ServiceAccount{}
	s.Require().NoError(s.client.Get(ctx, deployFails, sa))
	s.NotContains(sa.Annotations, reconcileAnnotation, "the ServiceAccount update should be denied")

	// Change the Gateway whose ConfigMap cannot be updated, and wait until the controller
	// reconciles the change. That reconcile runs after the CA change, and its write fails,
	// so the ConfigMap still holds the old CA.
	s.updateGateway(writeDenied, annotate)
	s.waitForReconciled(writeDenied)
	s.Require().NoError(s.client.Get(ctx, writeDenied, cm))
	s.Equal(string(ca1), cm.Data["ca.crt"], "the ConfigMap should keep the old CA while updates to it are denied")

	// Allow updates to the ConfigMap. Nothing else changes the Gateway or its objects, so
	// only the retry of the failed reconcile can write the new CA.
	allowConfigMapUpdates()
	s.waitForXdsCACert(writeDenied, ca2)

	// The new Gateway still has no ConfigMap.
	s.Never(func() bool {
		return s.client.Get(ctx, created, &corev1.ConfigMap{}) == nil
	}, 2*time.Second, 200*time.Millisecond, "a Gateway that was never deployed should get no ConfigMap")

	// Fixing the overlay deploys the objects, which keep the new CA.
	s.updateOverlay(rejected, `{"stats_flush_interval": "10s"}`)
	s.waitForBootstrapApplied(rejected, metav1.ConditionTrue, conditions.KgatewayReasonBootstrapApplied, false)
	s.waitForXdsCACert(rejected, ca2)
}

// waitForXdsCACert waits until the ConfigMap of the Gateway named by key holds ca. The
// timeout is long enough for a write that is retried. The reconcile queue waits up to 10
// seconds between retries.
func (s *ControllerSuite) waitForXdsCACert(key types.NamespacedName, ca []byte) {
	s.Require().EventuallyWithT(func(c *assert.CollectT) {
		cm := &corev1.ConfigMap{}
		require.NoError(c, s.client.Get(context.Background(), key, cm))
		require.Equal(c, string(ca), cm.Data["ca.crt"])
	}, 3*defaultPollTimeout, 500*time.Millisecond, "timed out waiting for the xDS CA in the ConfigMap of Gateway %s", key)
}

// waitForReconciled waits until the deployer's verdict for the Gateway named by key has
// the Gateway's current generation. Reconcile publishes the verdict before it writes the
// CA, so the write may still be running when this returns.
func (s *ControllerSuite) waitForReconciled(key types.NamespacedName) {
	ctx := context.Background()
	s.Require().EventuallyWithT(func(c *assert.CollectT) {
		gw := &gwv1.Gateway{}
		require.NoError(c, s.client.Get(ctx, key, gw))
		verdict := s.verdictFor(key)
		require.NotNil(c, verdict, "the deployer should publish its verdict")
		require.Equal(c, gw.Generation, verdict.ObservedGeneration())
	}, defaultPollTimeout, 500*time.Millisecond, "timed out waiting for the controller to reconcile Gateway %s", key)
}

// denyUpdates makes the API server deny every update to obj. resource is obj's resource
// in the core API group, such as "configmaps". It returns a function that allows updates
// again. Updates are also allowed again when the test ends.
func (s *ControllerSuite) denyUpdates(resource string, obj client.Object) func() {
	ctx := context.Background()
	clientset, err := kubernetes.NewForConfig(s.env.Config)
	s.Require().NoError(err)
	policies := clientset.AdmissionregistrationV1().ValidatingAdmissionPolicies()
	bindings := clientset.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings()

	// Create a policy that denies every update to the object, and bind it.
	name := "deny-updates-" + obj.GetName()
	allow := sync.OnceFunc(func() {
		s.NoError(client.IgnoreNotFound(bindings.Delete(ctx, name, metav1.DeleteOptions{})))
		s.NoError(client.IgnoreNotFound(policies.Delete(ctx, name, metav1.DeleteOptions{})))
	})
	s.T().Cleanup(allow)
	_, err = policies.Create(ctx, &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					ResourceNames: []string{obj.GetName()},
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{""},
							APIVersions: []string{"v1"},
							Resources:   []string{resource},
						},
					},
				}},
			},
			Validations: []admissionregistrationv1.Validation{{
				Expression: "false",
				Message:    "the test denies updates to this object",
			}},
		},
	}, metav1.CreateOptions{})
	s.Require().NoError(err)
	_, err = bindings.Create(ctx, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        name,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
		},
	}, metav1.CreateOptions{})
	s.Require().NoError(err)

	// Wait until the API server denies an update. The update is a dry run, so it changes
	// nothing when it is allowed.
	s.Require().EventuallyWithT(func(c *assert.CollectT) {
		require.NoError(c, s.client.Get(ctx, client.ObjectKeyFromObject(obj), obj))
		require.ErrorContains(c, s.client.Update(ctx, obj, client.DryRunAll), name)
	}, 3*defaultPollTimeout, 500*time.Millisecond, "timed out waiting for the API server to deny updates to %s %s", resource, obj.GetName())

	return allow
}
