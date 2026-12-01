package controller

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/kgateway-dev/kgateway/v2/api/conditions"
	"github.com/kgateway-dev/kgateway/v2/pkg/sds/testutils"
)

// TestXdsCAReplacedWhileGatewayNotDeployed tests that a new xDS CA reaches the ConfigMap
// of a Gateway whose objects are not deployed, and changes nothing else. It covers two
// reasons the objects are not deployed:
//   - a rejected bootstrap overlay;
//   - an invalid parametersRef.
//
// It also tests that a Gateway that was never deployed still has no ConfigMap. The test
// starts its own controller with xDS TLS on. Turning it on in ControllerSuite would add
// ca.crt to the ConfigMap of every Gateway the other tests create.
func TestXdsCAReplacedWhileGatewayNotDeployed(t *testing.T) {
	ctx := context.Background()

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
	s.waitForBootstrapApplied(rejected, metav1.ConditionFalse, conditions.KgatewayReasonBootstrapInvalidValue, false)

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
	s.waitForBootstrapApplied(created, metav1.ConditionFalse, conditions.KgatewayReasonBootstrapInvalidValue, true)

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

	// The new Gateway still has no ConfigMap.
	s.Never(func() bool {
		return s.client.Get(ctx, created, &corev1.ConfigMap{}) == nil
	}, 2*time.Second, 200*time.Millisecond, "a Gateway that was never deployed should get no ConfigMap")

	// Fixing the overlay deploys the objects, which keep the new CA.
	s.updateOverlay(rejected, `{"stats_flush_interval": "10s"}`)
	s.waitForBootstrapApplied(rejected, metav1.ConditionTrue, conditions.KgatewayReasonBootstrapApplied, false)
	s.waitForXdsCACert(rejected, ca2)
}

// waitForXdsCACert waits until the ConfigMap of the Gateway named by key holds ca.
func (s *ControllerSuite) waitForXdsCACert(key types.NamespacedName, ca []byte) {
	s.Require().EventuallyWithT(func(c *assert.CollectT) {
		cm := &corev1.ConfigMap{}
		require.NoError(c, s.client.Get(context.Background(), key, cm))
		require.Equal(c, string(ca), cm.Data["ca.crt"])
	}, defaultPollTimeout, 500*time.Millisecond, "timed out waiting for the xDS CA in the ConfigMap of Gateway %s", key)
}
