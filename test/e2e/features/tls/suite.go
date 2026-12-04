//go:build e2e

package tls

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"net/http"
	"time"

	adminv3 "github.com/envoyproxy/go-control-plane/envoy/admin/v3"
	"github.com/onsi/gomega"
	"github.com/stretchr/testify/suite"
	"istio.io/istio/pkg/test/util/retry"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/kgateway-dev/kgateway/v2/api/conditions"
	"github.com/kgateway-dev/kgateway/v2/api/v1alpha1/kgateway"
	"github.com/kgateway-dev/kgateway/v2/pkg/utils/requestutils/curl"
	"github.com/kgateway-dev/kgateway/v2/test/e2e"
	"github.com/kgateway-dev/kgateway/v2/test/e2e/common"
	testdefaults "github.com/kgateway-dev/kgateway/v2/test/e2e/defaults"
	"github.com/kgateway-dev/kgateway/v2/test/e2e/tests/base"
	"github.com/kgateway-dev/kgateway/v2/test/envoyutils/admincli"
	"github.com/kgateway-dev/kgateway/v2/test/gomega/matchers"
)

const (
	// caPropagationTimeout bounds waiting for a Secret or ConfigMap change to reach a
	// pod's mounted volume. The kubelet syncs those volumes about once a minute.
	caPropagationTimeout = 3 * time.Minute
	statusTimeout        = 2 * time.Minute
	pollInterval         = 2 * time.Second
)

// TODO: Add negative test case to verify that invalid/malformed TLS certificates
// prevent the control plane from starting or cause traffic to fail. This validates
// proper error handling and ensures the system fails closed rather than falling back
// to insecure communication.

var _ e2e.NewSuiteFunc = NewTestingSuite

type testingSuite struct {
	*base.BaseTestingSuite
}

func NewTestingSuite(ctx context.Context, testInst *e2e.TestInstallation) suite.TestingSuite {
	setup := base.TestCase{
		Manifests: []string{
			testdefaults.HttpbinManifest,
			routeManifest,
		},
	}
	testCases := map[string]*base.TestCase{
		"TestTLSControlPlaneBasicFunctionality": {},
		"TestTLSCertificateRotation":            {},
		"TestXdsCAReplacedWhileOverlayRejected": {
			Manifests: []string{xdsCAGatewayManifest},
		},
	}
	return &testingSuite{
		base.NewBaseTestingSuite(ctx, testInst, setup, testCases),
	}
}

// TestTLSControlPlaneBasicFunctionality validates that the control plane with TLS enabled
// can successfully configure a basic Gateway and route traffic.
func (s *testingSuite) TestTLSControlPlaneBasicFunctionality() {
	common.BaseGateway.Send(
		s.T(),
		&matchers.HttpResponse{
			StatusCode: http.StatusOK,
			Body:       gomega.ContainSubstring("test.example.com"),
		},
		curl.WithHostHeader("test.example.com"),
		curl.WithPath("/headers"),
		curl.WithPort(8080),
	)
}

// TestTLSCertificateRotation validates that the control plane handles cert
// rotation correctly by updating the TLS secret and verifying continued operation.
func (s *testingSuite) TestTLSCertificateRotation() {
	// validate initial traffic works with the original certificate
	common.BaseGateway.Send(
		s.T(),
		&matchers.HttpResponse{
			StatusCode: http.StatusOK,
			Body:       gomega.ContainSubstring("test.example.com"),
		},
		curl.WithHostHeader("test.example.com"),
		curl.WithPath("/headers"),
		curl.WithPort(8080),
	)

	// generate a new certificate for rotation and update Secret
	rotatedSecretYAML, err := SecretManifest(s.TestInstallation.Metadata.InstallNamespace, DefaultExpiration)
	s.Require().NoError(err, "failed to generate rotated certificate")

	err = s.TestInstallation.ClusterContext.Manifests().Apply(rotatedSecretYAML)
	s.Require().NoError(err, "failed to apply rotated TLS secret")

	// wait for certificate rotation to propagate. arbitrary sleep used here to allow
	// time for kubelet and the control plane's certificate watcher to detect the change
	// and propagate the change throughout.
	time.Sleep(10 * time.Second)

	// verify traffic still works after rotation
	common.BaseGateway.Send(
		s.T(),
		&matchers.HttpResponse{
			StatusCode: http.StatusOK,
			Body:       gomega.ContainSubstring("test.example.com"),
		},
		curl.WithHostHeader("test.example.com"),
		curl.WithPath("/headers"),
		curl.WithPort(8080),
	)
}

// TestXdsCAReplacedWhileOverlayRejected checks that a replaced xDS CA reaches the proxy
// of a Gateway whose objects the controller does not deploy because its bootstrap
// overlay is rejected. It checks that:
//   - the controller writes the new CA to the Gateway's ConfigMap;
//   - Envoy loads the new CA without a pod restart;
//   - after the controller restarts with the new serving certificate, the proxy
//     reconnects and receives a route change.
func (s *testingSuite) TestXdsCAReplacedWhileOverlayRejected() {
	gw := common.NewGateway(s.Ctx, s.T(), s.TestInstallation, types.NamespacedName{
		Name:      xdsCAObjectMeta.Name,
		Namespace: xdsCAObjectMeta.Namespace,
	})
	request := func(host string) []curl.Option {
		return []curl.Option{curl.WithHostHeader(host), curl.WithPort(8081), curl.WithPath("/status/200")}
	}

	// The overlay applies and the proxy serves the route.
	s.eventuallyBootstrapApplied(metav1.ConditionTrue, conditions.KgatewayReasonBootstrapApplied)
	gw.Send(s.T(), &matchers.HttpResponse{StatusCode: http.StatusOK}, request("xds-ca.example.com")...)

	// Replace the overlay with one that sets a field the bootstrap does not have. The
	// controller rejects it and stops deploying the Gateway's objects.
	s.patchXdsCAGatewayParameters(func(gwp *kgateway.GatewayParameters) {
		gwp.Spec.Kube.EnvoyContainer.Bootstrap.Overlay.Value = apiextensionsv1.JSON{Raw: []byte(`{"layerd_runtime": {}}`)}
	})
	s.eventuallyBootstrapApplied(metav1.ConditionFalse, conditions.KgatewayReasonBootstrapInvalidValue)

	// Record the proxy Deployment and pod, to check below that neither changes.
	dep := s.xdsCADeployment()
	pod := s.xdsCAProxyPod(dep)

	// Replace the CA and the controller's serving certificate.
	secretYAML, caPEM, err := secretManifestWithCA(s.TestInstallation.Metadata.InstallNamespace, DefaultExpiration)
	s.Require().NoError(err, "can generate a new certificate")
	s.Require().NoError(s.TestInstallation.ClusterContext.Manifests().Apply(secretYAML), "can apply the new TLS Secret")

	// The controller reads the new certificate from its mounted Secret and writes the
	// new CA to the ConfigMap.
	s.TestInstallation.AssertionsT(s.T()).Gomega.Eventually(func(g gomega.Gomega) {
		cm := &corev1.ConfigMap{}
		err := s.TestInstallation.ClusterContext.Client.Get(s.Ctx, client.ObjectKey{
			Namespace: xdsCAObjectMeta.Namespace,
			Name:      xdsCAObjectMeta.Name,
		}, cm)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		g.Expect(cm.Data).To(gomega.HaveKeyWithValue("ca.crt", string(caPEM)), "the ConfigMap should hold the new CA")
	}).WithTimeout(caPropagationTimeout).WithPolling(pollInterval).Should(gomega.Succeed())

	// Envoy loads the new CA once the kubelet updates the mounted ConfigMap.
	s.eventuallyProxyCA(caPEM)

	// The Deployment's spec and the pod are unchanged.
	s.Require().Equal(dep.Generation, s.xdsCADeployment().Generation, "writing the CA should not change the proxy Deployment")
	cur := s.xdsCAProxyPod(dep)
	s.Require().Equal(pod.UID, cur.UID, "writing the CA should not replace the proxy pod")
	s.Require().Equal(restartCount(pod), restartCount(cur), "writing the CA should not restart the proxy container")

	// Restart the controller. It serves the new certificate, so the proxy reconnects and
	// verifies it with the new CA.
	err = s.TestInstallation.Actions.Kubectl().RestartDeploymentAndWait(s.Ctx, "kgateway",
		"-n", s.TestInstallation.Metadata.InstallNamespace)
	s.Require().NoError(err, "can restart the kgateway controller")

	// Change the route's hostname. The proxy serves the new hostname only if it receives
	// the change over xDS.
	route := &gwv1.HTTPRoute{}
	routeKey := client.ObjectKey{Namespace: xdsCAObjectMeta.Namespace, Name: xdsCAObjectMeta.Name}
	s.Require().NoError(s.TestInstallation.ClusterContext.Client.Get(s.Ctx, routeKey, route), "can get the HTTPRoute")
	updated := route.DeepCopy()
	updated.Spec.Hostnames = []gwv1.Hostname{"xds-ca-after-restart.example.com"}
	s.Require().NoError(s.TestInstallation.ClusterContext.Client.Patch(s.Ctx, updated, client.MergeFrom(route)), "can patch the HTTPRoute")
	gw.SendWithRetry(s.Ctx, s.T(), &matchers.HttpResponse{StatusCode: http.StatusOK},
		[]retry.Option{retry.Timeout(2 * time.Minute), retry.Delay(time.Second)},
		request("xds-ca-after-restart.example.com")...)
}

// eventuallyBootstrapApplied waits for the kgateway.dev/BootstrapApplied condition of
// the xds-ca Gateway to have status and reason.
func (s *testingSuite) eventuallyBootstrapApplied(status metav1.ConditionStatus, reason string) {
	s.TestInstallation.AssertionsT(s.T()).EventuallyGatewayStatus(s.Ctx, xdsCAObjectMeta.Name, xdsCAObjectMeta.Namespace,
		gwv1.GatewayStatus{Conditions: []metav1.Condition{{
			Type:   conditions.KgatewayConditionBootstrapApplied,
			Status: status,
			Reason: reason,
		}}},
		statusTimeout, pollInterval)
}

// eventuallyProxyCA waits until the xDS CA that the xds-ca proxy has loaded is caPEM,
// read through the proxy's admin API.
func (s *testingSuite) eventuallyProxyCA(caPEM []byte) {
	// Find the serial number of caPEM.
	block, _ := pem.Decode(caPEM)
	s.Require().NotNil(block, "the CA should be PEM")
	ca, err := x509.ParseCertificate(block.Bytes)
	s.Require().NoError(err, "can parse the CA")
	want := ca.SerialNumber.Text(16)

	// Wait for the proxy to report only that serial number.
	s.TestInstallation.AssertionsT(s.T()).AssertEnvoyAdminApi(s.Ctx, xdsCAObjectMeta,
		func(ctx context.Context, adminClient *admincli.Client) {
			s.TestInstallation.AssertionsT(s.T()).Gomega.Eventually(func(g gomega.Gomega) {
				certs, err := adminClient.GetCertificates(ctx)
				g.Expect(err).NotTo(gomega.HaveOccurred(), "can get the proxy's certificates")
				serials := proxyCASerials(certs)
				g.Expect(serials).NotTo(gomega.BeEmpty(), "the proxy should have loaded the xDS CA")
				g.Expect(serials).To(gomega.HaveEach(want), "the proxy should use the CA with serial number %s", want)
			}).WithContext(ctx).WithTimeout(caPropagationTimeout).WithPolling(pollInterval).Should(gomega.Succeed())
		})
}

// proxyCASerials returns the serial numbers, in lowercase hex without leading zeros, of
// the CAs in certs. The xds-ca proxy's only TLS context with a CA is its xDS cluster's,
// so each one is the xDS CA. Envoy reports the path of a CA it loads through file-based
// SDS as "<inline>", so the CAs are not matched by path.
func proxyCASerials(certs *adminv3.Certificates) []string {
	var serials []string
	for _, c := range certs.GetCertificates() {
		for _, ca := range c.GetCaCert() {
			// Envoy may print leading zeros or uppercase digits.
			serial, ok := new(big.Int).SetString(ca.GetSerialNumber(), 16)
			if !ok {
				serials = append(serials, ca.GetSerialNumber())
				continue
			}
			serials = append(serials, serial.Text(16))
		}
	}
	return serials
}

// patchXdsCAGatewayParameters changes the xds-ca GatewayParameters with patchFn.
func (s *testingSuite) patchXdsCAGatewayParameters(patchFn func(*kgateway.GatewayParameters)) {
	gwp := &kgateway.GatewayParameters{}
	err := s.TestInstallation.ClusterContext.Client.Get(s.Ctx, client.ObjectKey{
		Namespace: xdsCAObjectMeta.Namespace,
		Name:      xdsCAObjectMeta.Name,
	}, gwp)
	s.Require().NoError(err, "can get the GatewayParameters")

	updated := gwp.DeepCopy()
	patchFn(updated)
	err = s.TestInstallation.ClusterContext.Client.Patch(s.Ctx, updated, client.MergeFrom(gwp))
	s.Require().NoError(err, "can patch the GatewayParameters")
}

// xdsCADeployment returns the xds-ca proxy Deployment.
func (s *testingSuite) xdsCADeployment() *appsv1.Deployment {
	dep := &appsv1.Deployment{}
	err := s.TestInstallation.ClusterContext.Client.Get(s.Ctx, client.ObjectKey{
		Namespace: xdsCAObjectMeta.Namespace,
		Name:      xdsCAObjectMeta.Name,
	}, dep)
	s.Require().NoError(err, "can get the proxy Deployment")
	return dep
}

// xdsCAProxyPod returns the one pod of dep.
func (s *testingSuite) xdsCAProxyPod(dep *appsv1.Deployment) *corev1.Pod {
	pods := &corev1.PodList{}
	err := s.TestInstallation.ClusterContext.Client.List(s.Ctx, pods,
		client.InNamespace(dep.Namespace), client.MatchingLabels(dep.Spec.Selector.MatchLabels))
	s.Require().NoError(err, "can list the proxy pods")
	s.Require().Len(pods.Items, 1, "the proxy should have one pod")
	return &pods.Items[0]
}

// restartCount returns the sum of the restart counts of pod's containers.
func restartCount(pod *corev1.Pod) int32 {
	var n int32
	for _, cs := range pod.Status.ContainerStatuses {
		n += cs.RestartCount
	}
	return n
}
