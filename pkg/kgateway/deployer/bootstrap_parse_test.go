package deployer

import (
	"maps"
	"testing"

	envoybootstrapv3 "github.com/envoyproxy/go-control-plane/envoy/config/bootstrap/v3"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/kgateway-dev/kgateway/v2/api/v1alpha1/kgateway"
	"github.com/kgateway-dev/kgateway/v2/api/v1alpha1/shared"
	pkgdeployer "github.com/kgateway-dev/kgateway/v2/pkg/deployer"
	"github.com/kgateway-dev/kgateway/v2/pkg/kgateway/bootstrapoverlay"
	"github.com/kgateway-dev/kgateway/v2/pkg/kgateway/helm"
	"github.com/kgateway-dev/kgateway/v2/pkg/schemes"
	"github.com/kgateway-dev/kgateway/v2/pkg/validator"
)

// TestGeneratedBootstrapParses checks that the controller can parse the generated
// bootstrap. To parse the bootstrap and overlays, the controller must link in every
// `@type` they use. bootstrapoverlay links every go-control-plane type and the cncf/xds
// TypedStruct wrappers.
func TestGeneratedBootstrapParses(t *testing.T) {
	// Check that these types are linked:
	//   - a contrib type
	//   - an extension the generated bootstrap does not use
	//   - both TypedStruct wrappers
	for _, name := range []protoreflect.FullName{
		"envoy.extensions.filters.network.kafka_broker.v3.KafkaBroker",
		"envoy.extensions.stat_sinks.open_telemetry.v3.SinkConfig",
		"udpa.type.v1.TypedStruct",
		"xds.type.v3.TypedStruct",
	} {
		_, err := protoregistry.GlobalTypes.FindMessageByName(name)
		require.NoError(t, err, "%s should be linked through pkg/utils/filter_types", name)
	}

	// Parse the bootstrap rendered with every option.
	bs := renderFullBootstrap(t)

	// Check that the options took effect, so the test covers their `@type`s.
	require.NotNil(t, bs.GetTypedDnsResolverConfig(), "dnsResolver should render")
	require.NotEmpty(t, bs.GetOverloadManager().GetResourceMonitors(), "maxDownstreamConnections should be merged")
	require.NotEmpty(t, readinessListener(t, bs).GetListenerFilters(), "enableReadinessProbeProxyProtocol should be merged")
	require.NotNil(t, bs.GetStatsConfig().GetStatsMatcher(), "stats.matcher should be merged")
	require.NotNil(t, bs.GetApplicationLogConfig().GetLogFormat().GetJsonFormat(), "logFormat should be merged")
	require.Len(t, bs.GetStaticResources().GetListeners(), 2, "stats should render prometheus_listener")
}

// TestGeneratedBootstrapValidates checks that Envoy accepts the generated bootstrap
// rendered with every option. This includes xDS TLS with its file-based SDS and a JSON
// log format. The controller validates a bootstrap with Envoy after it prepares the
// bootstrap as the proxy pod runs it.
func TestGeneratedBootstrapValidates(t *testing.T) {
	// Validate the bootstrap rendered with every option with the bundled Envoy.
	bs := renderFullBootstrap(t)
	require.NoError(t, validator.NewDocker().(validator.BootstrapValidator).ValidateBootstrap(t.Context(), bs))
}

// renderFullBootstrap renders the envoy chart with every option that adds a `@type`
// or a file reference to the bootstrap, merges in every curated field, and returns the
// bootstrap.
func renderFullBootstrap(t *testing.T) *envoybootstrapv3.Bootstrap {
	t.Helper()

	// Render the chart with every Helm option.
	bs := renderBootstrap(t, map[string]any{
		"xds":            map[string]any{"host": "kgateway.kgateway-system.svc", "port": 9977, "tls": map[string]any{"enabled": true, "caCert": "ca"}},
		"istio":          map[string]any{"enabled": true},
		"readinessProbe": map[string]any{"httpGet": map[string]any{"path": "/envoy-hc", "port": 8082}},
		"stats":          map[string]any{"enabled": true, "enableStatsRoute": true},
	})

	// Merge in the curated fields, built as the controller builds them.
	cfg := &kgateway.KubernetesProxyConfig{EnvoyContainer: &kgateway.EnvoyContainer{Bootstrap: &kgateway.EnvoyBootstrap{
		DnsResolver:                       &kgateway.DnsResolver{UdpMaxQueries: new(int32(50))},
		MaxDownstreamConnections:          new(int64(1000)),
		EnableReadinessProbeProxyProtocol: new(true),
		LogFormat:                         &kgateway.LogFormat{JSON: &runtime.RawExtension{Raw: []byte(`{"message":"%LOCAL_REPLY_BODY%"}`)}},
	}}, Stats: &kgateway.StatsConfig{Matcher: &kgateway.StatsMatcher{
		InclusionList: []shared.StringMatcher{{Prefix: new("cluster.")}},
	}}}
	curated, err := curatedFields(curatedFieldRegistry, []CuratedParametersSource{{ProxyConfig: cfg}}, func() (*kgateway.KubernetesProxyConfig, error) {
		return cfg, nil
	})
	require.NoError(t, err)
	require.Len(t, curated, len(curatedFieldRegistry), "the config should set every curated field")
	bs, err = bootstrapoverlay.ApplyCurated(bs, curated)
	require.NoError(t, err)
	return bs
}

// renderBootstrap renders the envoy chart with the given gateway values, added to the
// values every render needs, and parses the bootstrap.
func renderBootstrap(t *testing.T, gatewayValues map[string]any) *envoybootstrapv3.Bootstrap {
	t.Helper()

	// Add the values every render needs.
	values := map[string]any{
		"name":             "gw",
		"fullnameOverride": "gw",
		"gatewayName":      "gw",
		"image":            map[string]any{"registry": "cr.kgateway.dev", "repository": "envoy-wrapper", "tag": "test"},
		"xds":              map[string]any{"host": "kgateway.kgateway-system.svc", "port": 9977},
	}
	maps.Copy(values, gatewayValues)

	// Render the chart.
	chart, err := loadChart(helm.EnvoyHelmChart)
	require.NoError(t, err)
	d := pkgdeployer.NewDeployer("test-controller", schemes.GatewayScheme(), nil, chart, nil, nil)
	objs, err := d.RenderChartToObjects("default", "gw", map[string]any{"gateway": values})
	require.NoError(t, err)

	// Parse the bootstrap from the ConfigMap.
	var envoyYaml string
	for _, obj := range objs {
		if cm, ok := obj.(*corev1.ConfigMap); ok {
			envoyYaml = cm.Data["envoy.yaml"]
		}
	}
	require.NotEmpty(t, envoyYaml, "no ConfigMap with envoy.yaml rendered")
	bs, err := bootstrapoverlay.ParseBootstrap([]byte(envoyYaml))
	require.NoError(t, err, "the generated bootstrap must parse in the controller")
	return bs
}
