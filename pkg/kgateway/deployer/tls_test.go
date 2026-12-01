package deployer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/kgateway-dev/kgateway/v2/pkg/apiclient/fake"
	"github.com/kgateway-dev/kgateway/v2/pkg/deployer"
	"github.com/kgateway-dev/kgateway/v2/pkg/kgateway/wellknown"
	"github.com/kgateway-dev/kgateway/v2/pkg/utils/kubeutils"
)

func TestShouldWriteXdsCACert(t *testing.T) {
	// The Gateway under test. configMap returns a ConfigMap with data. Its controller
	// owner has UID controller. When controller is empty, it has no controller owner.
	gw := &gwv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "default", UID: "gw-uid"}}
	configMap := func(controller types.UID, data map[string]string) *corev1.ConfigMap {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "default"}, Data: data}
		if controller != "" {
			cm.OwnerReferences = []metav1.OwnerReference{{Kind: "Gateway", Name: "gw", UID: controller, Controller: new(true)}}
		}
		return cm
	}

	// Each case says whether caCert is written to live.
	tests := []struct {
		name   string
		live   *corev1.ConfigMap
		caCert string
		want   bool
	}{
		{
			name:   "a different CA is written",
			live:   configMap("gw-uid", map[string]string{xdsCACertKey: "old", bootstrapConfigKey: "bootstrap"}),
			caCert: "new",
			want:   true,
		},
		{
			name:   "the same CA is not written again",
			live:   configMap("gw-uid", map[string]string{xdsCACertKey: "new", bootstrapConfigKey: "bootstrap"}),
			caCert: "new",
		},
		{
			name:   "a ConfigMap without ca.crt is not written, because its proxy does not use xDS TLS",
			live:   configMap("gw-uid", map[string]string{bootstrapConfigKey: "bootstrap"}),
			caCert: "new",
		},
		{
			name:   "a ConfigMap without envoy.yaml is not written",
			live:   configMap("gw-uid", map[string]string{xdsCACertKey: "not the proxy's"}),
			caCert: "new",
		},
		{
			name:   "a ConfigMap another Gateway controls is not written",
			live:   configMap("other-uid", map[string]string{xdsCACertKey: "old", bootstrapConfigKey: "bootstrap"}),
			caCert: "new",
		},
		{
			name:   "a ConfigMap no Gateway controls is not written",
			live:   configMap("", map[string]string{xdsCACertKey: "old", bootstrapConfigKey: "bootstrap"}),
			caCert: "new",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, shouldWriteXdsCACert(tc.live, gw, tc.caCert))
		})
	}
}

// fileXdsCAOverride is an override HelmValuesGenerator that sets the xDS CA to the CA
// file's bytes, unchanged. It stands in for an override that reads the file itself.
type fileXdsCAOverride struct {
	deployer.HelmValuesGenerator
	caPath string
}

func (o *fileXdsCAOverride) GetValues(ctx context.Context, obj client.Object) (map[string]any, error) {
	// Get kgateway's values.
	vals, err := o.HelmValuesGenerator.GetValues(ctx, obj)
	if err != nil {
		return nil, err
	}

	// Replace the CA with the file's bytes.
	caCert, err := os.ReadFile(o.caPath)
	if err != nil {
		return nil, err
	}
	if err := unstructured.SetNestedField(vals, string(caCert), "gateway", "xds", "tls", "caCert"); err != nil {
		return nil, err
	}
	return vals, nil
}

// TestWriteXdsCACertLeavesDeployedCA tests that WriteXdsCACert makes no API call for a
// ConfigMap deployed from the same CA file, whatever line endings the file has.
func TestWriteXdsCACertLeavesDeployedCA(t *testing.T) {
	// caFile returns a certificate whose lines end with eol and whose last line ends with end.
	caFile := func(eol, end string) string {
		return strings.Join([]string{"-----BEGIN CERTIFICATE-----", "MIIB", "-----END CERTIFICATE-----"}, eol) + end
	}

	// Each case is the content of the CA file. chartRejects marks a file the chart fails
	// to render: it holds a CR with no LF after it. Such a file is not tested with the
	// override that passes the file's bytes unchanged.
	caFiles := []struct {
		name         string
		content      string
		chartRejects bool
	}{
		{name: "LF line endings", content: caFile("\n", "\n")},
		{name: "LF and no final line ending", content: caFile("\n", "")},
		{name: "LF and two final line endings", content: caFile("\n", "\n\n")},
		{name: "CRLF line endings", content: caFile("\r\n", "\r\n")},
		{name: "CRLF and no final line ending", content: caFile("\r\n", "")},
		{name: "CRLF and two final line endings", content: caFile("\r\n", "\r\n\r\n")},
		{name: "LF and CRLF line endings", content: "-----BEGIN CERTIFICATE-----\r\nMIIB\n-----END CERTIFICATE-----\r\n"},
		{name: "CR line endings", content: caFile("\r", "\r"), chartRejects: true},
		{name: "a blank line before the first line", content: "\n" + caFile("\n", "\n")},
	}

	// Each generator puts the CA file into the Helm values the ConfigMap is rendered from.
	generators := []struct {
		name          string
		passesTheFile bool
	}{
		{name: "kgateway's values"},
		{name: "an override that passes the file's bytes", passesTheFile: true},
	}

	for _, file := range caFiles {
		for _, generator := range generators {
			if file.chartRejects && generator.passesTheFile {
				continue
			}
			t.Run(file.name+", "+generator.name, func(t *testing.T) {
				// Write the CA file.
				caPath := filepath.Join(t.TempDir(), "ca.crt")
				require.NoError(t, os.WriteFile(caPath, []byte(file.content), 0o600))

				// Render the Gateway's ConfigMap from it.
				tc := bootstrapTestCase{xdsCACertPath: caPath}
				if generator.passesTheFile {
					tc.override = func(kgatewayValues deployer.HelmValuesGenerator) deployer.HelmValuesGenerator {
						return &fileXdsCAOverride{HelmValuesGenerator: kgatewayValues, caPath: caPath}
					}
				}
				objs, _, err := tc.render(t)
				require.NoError(t, err)
				deployed := findBootstrapConfigMap(objs)
				require.NotNil(t, deployed, "the bootstrap ConfigMap should be rendered")

				// Give it the namespace and the owner a deploy sets.
				gw := xdsCAGateway()
				deployed.Namespace = gw.Namespace
				deployed.OwnerReferences = []metav1.OwnerReference{{APIVersion: gwv1.GroupVersion.String(), Kind: "Gateway", Name: gw.Name, UID: gw.UID, Controller: new(true)}}

				// With the CA file unchanged, the ConfigMap is not read from the API server or written.
				gp, calls := newXdsCAWriter(t, deployed, deployed, nil, nil)
				gp.inputs.ControlPlane.XdsTlsCaPath = caPath
				require.NoError(t, gp.WriteXdsCACert(t.Context(), gw, wellknown.DefaultGatewayControllerName))
				assert.Zero(t, calls.reads, "reads from the API server with the CA file unchanged")
				assert.Empty(t, calls.applied, "applies to the API server with the CA file unchanged")

				// With another CA in the file, the same ConfigMap is written. This shows the check
				// above passed because the CAs match, not because WriteXdsCACert skips this ConfigMap.
				require.NoError(t, os.WriteFile(caPath, []byte("another-ca\n"), 0o600))
				require.NoError(t, gp.WriteXdsCACert(t.Context(), gw, wellknown.DefaultGatewayControllerName))
				assert.Len(t, calls.applied, 1, "applies to the API server with another CA in the file")
			})
		}
	}
}

// xdsCACalls records the API calls WriteXdsCACert makes.
type xdsCACalls struct {
	reads   int
	applied []*corev1ac.ConfigMapApplyConfiguration
	manager string
}

func xdsCAGateway() *gwv1.Gateway {
	return &gwv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: defaultNamespace, UID: "gw-uid"}}
}

// xdsCAConfigMap returns xdsCAGateway's bootstrap ConfigMap holding ca, with the
// managedFields the API server returns. The controller owns ca.crt, envoy.yaml and the
// app label. Another manager added a label and a key.
func xdsCAConfigMap(ca string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "gw",
			Namespace:       defaultNamespace,
			ResourceVersion: "7",
			Labels:          map[string]string{"app": "proxy", "added-by": "another-manager"},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: gwv1.GroupVersion.String(), Kind: "Gateway", Name: "gw", UID: "gw-uid", Controller: new(true)}},
			ManagedFields: []metav1.ManagedFieldsEntry{{
				Manager:    wellknown.DefaultGatewayControllerName,
				Operation:  metav1.ManagedFieldsOperationApply,
				APIVersion: "v1",
				FieldsType: "FieldsV1",
				FieldsV1:   metav1.NewFieldsV1(`{"f:data":{"f:ca.crt":{},"f:envoy.yaml":{}},"f:metadata":{"f:labels":{"f:app":{}}}}`),
			}},
		},
		Data: map[string]string{xdsCACertKey: ca, bootstrapConfigKey: "bootstrap", "added-by": "another-manager"},
	}
}

// newXdsCAWriter returns GatewayParameters with xDS TLS on and a CA file holding
// "new-ca". cached is the informer's ConfigMap, or nil for none. Its managedFields are
// dropped, as an informer does. API reads return live and readErr, and applies return
// applyErr. The returned xdsCACalls records the reads and the applies.
func newXdsCAWriter(t *testing.T, cached, live *corev1.ConfigMap, readErr, applyErr error) (*GatewayParameters, *xdsCACalls) {
	t.Helper()

	// Write the CA file.
	caPath := filepath.Join(t.TempDir(), "ca.crt")
	require.NoError(t, os.WriteFile(caPath, []byte("new-ca\n"), 0o600))

	// Build the GatewayParameters on an informer that holds cached.
	var objs []client.Object
	if cached != nil {
		cached = cached.DeepCopy()
		cached.ManagedFields = nil
		objs = append(objs, cached)
	}
	cli := fake.NewClient(t, objs...)
	inputs := defaultInputs(t)
	inputs.ControlPlane.XdsTLS = true
	inputs.ControlPlane.XdsTlsCaPath = caPath
	gp := NewGatewayParameters(cli, inputs)
	cli.RunAndWait(t.Context().Done())

	// Record the API calls instead of making them.
	calls := &xdsCACalls{}
	gp.kgwParameters.getConfigMap = func(context.Context, string, string) (*corev1.ConfigMap, error) {
		calls.reads++
		return live, readErr
	}
	gp.kgwParameters.applyConfigMap = func(_ context.Context, _ string, cfg *corev1ac.ConfigMapApplyConfiguration, fieldManager string) error {
		calls.applied = append(calls.applied, cfg)
		calls.manager = fieldManager
		return applyErr
	}
	return gp, calls
}

func TestWriteXdsCACert(t *testing.T) {
	configMaps := schema.GroupResource{Resource: "configmaps"}

	// Each case gives the informer and API server state, and the calls and error expected.
	tests := []struct {
		name              string
		xdsTLSOff         bool
		caFileMissing     bool
		cached            *corev1.ConfigMap
		live              *corev1.ConfigMap
		readErr, applyErr error
		wantReads         int
		wantApplies       int
		wantErr           string
	}{
		{
			name:        "a replaced CA is written",
			cached:      xdsCAConfigMap("old-ca\n"),
			live:        xdsCAConfigMap("old-ca\n"),
			wantReads:   1,
			wantApplies: 1,
		},
		{
			name:      "nothing is read or written without xDS TLS",
			xdsTLSOff: true,
			cached:    xdsCAConfigMap("old-ca\n"),
		},
		{
			name:   "the API server is not read when the informer copy holds the CA",
			cached: xdsCAConfigMap("new-ca\n"),
		},
		{
			name: "the API server is not read for a Gateway without a ConfigMap",
		},
		{
			name:          "a missing CA file fails before the ConfigMap is read",
			caFileMissing: true,
			cached:        xdsCAConfigMap("old-ca\n"),
			wantErr:       "CA certificate file not found",
		},
		{
			name:      "nothing is written when the ConfigMap is deleted after the informer saw it",
			cached:    xdsCAConfigMap("old-ca\n"),
			readErr:   apierrors.NewNotFound(configMaps, "gw"),
			wantReads: 1,
		},
		{
			name:      "nothing is written when the API server's copy already holds the CA",
			cached:    xdsCAConfigMap("old-ca\n"),
			live:      xdsCAConfigMap("new-ca\n"),
			wantReads: 1,
		},
		{
			name:      "a failed read is returned",
			cached:    xdsCAConfigMap("old-ca\n"),
			readErr:   errors.New("the API server is down"),
			wantReads: 1,
			wantErr:   "failed to read ConfigMap default/gw: the API server is down",
		},
		{
			name:        "a ConfigMap changed since the read fails the write",
			cached:      xdsCAConfigMap("old-ca\n"),
			live:        xdsCAConfigMap("old-ca\n"),
			applyErr:    apierrors.NewConflict(configMaps, "gw", errors.New("the object has been modified")),
			wantReads:   1,
			wantApplies: 1,
			wantErr:     "failed to apply ConfigMap default/gw",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Write the CA.
			gp, calls := newXdsCAWriter(t, tc.cached, tc.live, tc.readErr, tc.applyErr)
			gp.inputs.ControlPlane.XdsTLS = !tc.xdsTLSOff
			if tc.caFileMissing {
				gp.inputs.ControlPlane.XdsTlsCaPath = filepath.Join(t.TempDir(), "missing.crt")
			}
			err := gp.WriteXdsCACert(t.Context(), xdsCAGateway(), wellknown.DefaultGatewayControllerName)

			// Check the error and the API calls.
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
			assert.Equal(t, tc.wantReads, calls.reads, "reads from the API server")
			assert.Len(t, calls.applied, tc.wantApplies, "applies to the API server")
		})
	}
}

// TestWriteXdsCACertAppliesOwnedFields tests that the apply keeps every field the
// controller owns and sends the resourceVersion it read.
func TestWriteXdsCACertAppliesOwnedFields(t *testing.T) {
	// Write the CA over the old one.
	gp, calls := newXdsCAWriter(t, xdsCAConfigMap("old-ca\n"), xdsCAConfigMap("old-ca\n"), nil, nil)
	require.NoError(t, gp.WriteXdsCACert(t.Context(), xdsCAGateway(), wellknown.DefaultGatewayControllerName))
	require.Len(t, calls.applied, 1)
	cfg := calls.applied[0]

	// The apply is made as the given field manager.
	assert.Equal(t, wellknown.DefaultGatewayControllerName, calls.manager)

	// It includes the new CA and the controller's other fields, not the other manager's.
	assert.Equal(t, map[string]string{xdsCACertKey: "new-ca\n", bootstrapConfigKey: "bootstrap"}, cfg.Data)
	assert.Equal(t, map[string]string{"app": "proxy"}, cfg.Labels)

	// It sends the resourceVersion that was read.
	require.NotNil(t, cfg.ResourceVersion)
	assert.Equal(t, "7", *cfg.ResourceVersion)
}

// TestWriteXdsCACertLongGatewayName tests that the CA is written to the ConfigMap the
// chart names for a Gateway whose name is longer than 63 characters.
func TestWriteXdsCACertLongGatewayName(t *testing.T) {
	// Name the Gateway and its ConfigMap as the chart does.
	gw := xdsCAGateway()
	gw.Name = strings.Repeat("a", 70)
	cm := xdsCAConfigMap("old-ca\n")
	cm.Name = kubeutils.SafeGatewayLabelValue(gw.Name)
	require.NotEqual(t, gw.Name, cm.Name, "the ConfigMap name should be shortened")

	// Write the CA.
	gp, calls := newXdsCAWriter(t, cm, cm, nil, nil)
	require.NoError(t, gp.WriteXdsCACert(t.Context(), gw, wellknown.DefaultGatewayControllerName))
	require.Len(t, calls.applied, 1, "applies to the API server")
	require.NotNil(t, calls.applied[0].Name)
	assert.Equal(t, cm.Name, *calls.applied[0].Name, "the name of the applied ConfigMap")
}
