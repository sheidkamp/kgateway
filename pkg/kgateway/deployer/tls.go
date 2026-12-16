package deployer

import (
	"context"
	"fmt"
	"os"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/kgateway-dev/kgateway/v2/pkg/deployer"
	"github.com/kgateway-dev/kgateway/v2/pkg/utils/kubeutils"
)

// xdsCACertKey is the key of the xDS CA in the generated bootstrap ConfigMap.
const xdsCACertKey = "ca.crt"

// injectXdsCACertificate reads the CA certificate from the control plane's mounted TLS Secret
// and injects it into the Helm values so it can be used by the proxy templates.
func injectXdsCACertificate(caCertPath string, vals *deployer.HelmConfig) error {
	caCert, err := readXdsCACertificate(caCertPath)
	if err != nil {
		return err
	}
	if vals.Gateway != nil && vals.Gateway.Xds != nil && vals.Gateway.Xds.Tls != nil {
		vals.Gateway.Xds.Tls.CaCert = &caCert
	}
	return nil
}

// readXdsCACertificate reads the CA certificate from the control plane's mounted TLS
// Secret and returns it as the proxy chart renders it into ca.crt. The Helm values and
// WriteXdsCACert both use the result, so WriteXdsCACert finds no difference in a
// ConfigMap deployed from the same CA file.
func readXdsCACertificate(caCertPath string) (string, error) {
	if _, err := os.Stat(caCertPath); os.IsNotExist(err) {
		return "", fmt.Errorf("xDS TLS is enabled but CA certificate file not found at %s. "+
			"Ensure the xDS TLS secret is properly mounted and contains ca.crt", caCertPath,
		)
	}
	caCert, err := os.ReadFile(caCertPath)
	if err != nil {
		return "", fmt.Errorf("failed to read CA certificate from %s: %w", caCertPath, err)
	}
	if len(caCert) == 0 {
		return "", fmt.Errorf("CA certificate at %s is empty", caCertPath)
	}
	return renderedXdsCACert(string(caCert)), nil
}

// renderedXdsCACert returns caCert as the proxy chart renders it into ca.crt. The chart
// writes the CA as a YAML block scalar. When the rendered YAML is parsed, the block
// scalar:
//   - turns each CRLF line ending into LF;
//   - leaves exactly one trailing newline.
//
// The chart fails to render a CA that holds a CR with no LF after it, so each such CR
// is replaced with LF. The chart renders the result unchanged.
func renderedXdsCACert(caCert string) string {
	caCert = strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(caCert)
	return strings.TrimRight(caCert, "\n") + "\n"
}

// shouldWriteXdsCACert reports whether caCert should be written to live. All of these
// must hold:
//   - gw is live's controller owner;
//   - live has the envoy.yaml key, so it is the bootstrap ConfigMap, and the ca.crt key;
//   - ca.crt differs from caCert.
//
// A ConfigMap without ca.crt belongs to a proxy that does not use xDS TLS, so it is not
// written.
func shouldWriteXdsCACert(live *corev1.ConfigMap, gw *gwv1.Gateway, caCert string) bool {
	if owner := metav1.GetControllerOf(live); owner == nil || owner.UID != gw.UID {
		return false
	}
	if _, ok := live.Data[bootstrapConfigKey]; !ok {
		return false
	}
	current, ok := live.Data[xdsCACertKey]
	return ok && current != caCert
}

// WriteXdsCACert writes the controller's xDS CA to gw's generated bootstrap ConfigMap
// when the ConfigMap holds a different CA. It is called when gw's objects were not
// deployed, so the running proxy can still verify the controller. Only ca.crt changes,
// and the proxy reloads the file, so no pod restarts. fieldManager must be the
// Deployer's field manager.
//
// The CA is read from the control plane's CA file, not from rendered objects, because
// rendering may have failed. For the same reason the ConfigMap's name is not read from
// rendered objects. It is the name the chart gives it: the Gateway's name, shortened
// and hashed by SafeGatewayLabelValue when it is longer than 63 characters.
func (gp *GatewayParameters) WriteXdsCACert(ctx context.Context, gw *gwv1.Gateway, fieldManager string) error {
	// Without xDS TLS there is no CA to write. Otherwise read the CA as the chart renders it.
	if !gp.inputs.ControlPlane.XdsTLS {
		return nil
	}
	caCert, err := readXdsCACertificate(gp.inputs.ControlPlane.XdsTlsCaPath)
	if err != nil {
		return err
	}

	// Check the informer copy first, so a reconcile with no CA change makes no API call.
	cmName := kubeutils.SafeGatewayLabelValue(gw.Name)
	cached := gp.kgwParameters.configMapClient.Get(cmName, gw.Namespace)
	if cached == nil || !shouldWriteXdsCACert(cached, gw, caCert) {
		return nil
	}
	return gp.applyXdsCACert(ctx, gw, cmName, caCert, fieldManager)
}

// applyXdsCACert sets ca.crt to caCert in ConfigMap cmName with server-side apply.
//
// An apply removes each field its manager owns but leaves out. So the apply, made as
// fieldManager, includes every other field fieldManager owns at its live value. It
// sends the resourceVersion that was read, so a change made after the read fails it
// with a Conflict.
func (gp *GatewayParameters) applyXdsCACert(ctx context.Context, gw *gwv1.Gateway, cmName, caCert, fieldManager string) error {
	// Read the ConfigMap with its managedFields, which the informer drops, and check it again.
	live, err := gp.kgwParameters.getConfigMap(ctx, gw.Namespace, cmName)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to read ConfigMap %s/%s: %w", gw.Namespace, cmName, err)
	}
	if !shouldWriteXdsCACert(live, gw, caCert) {
		return nil
	}

	// Build the apply from the fields the field manager owns, with the new CA.
	cfg, err := corev1ac.ExtractConfigMap(live, fieldManager)
	if err != nil {
		return fmt.Errorf("failed to read the fields %s owns in ConfigMap %s/%s: %w", fieldManager, gw.Namespace, cmName, err)
	}
	cfg.WithData(map[string]string{xdsCACertKey: caCert}).WithResourceVersion(live.ResourceVersion)

	// Apply it.
	if err := gp.kgwParameters.applyConfigMap(ctx, gw.Namespace, cfg, fieldManager); err != nil {
		return fmt.Errorf("failed to apply ConfigMap %s/%s: %w", gw.Namespace, cmName, err)
	}
	logger.Info("wrote the new xDS CA to the Gateway's ConfigMap without deploying its other objects",
		"gateway", gw.Namespace+"/"+gw.Name, "configmap", cmName)
	return nil
}
