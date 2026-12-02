package deployer

import (
	"encoding/json"
	"errors"
	"os"
	"testing"

	envoybootstrapv3 "github.com/envoyproxy/go-control-plane/envoy/config/bootstrap/v3"
	envoylistenerv3 "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	envoymetricsv3 "github.com/envoyproxy/go-control-plane/envoy/config/metrics/v3"
	envoycaresv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/network/dns_resolver/cares/v3"
	envoydownstreamconnsv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/resource_monitors/downstream_connections/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/kgateway-dev/kgateway/v2/api/conditions"
	apisettings "github.com/kgateway-dev/kgateway/v2/api/settings"
	"github.com/kgateway-dev/kgateway/v2/api/v1alpha1/kgateway"
	"github.com/kgateway-dev/kgateway/v2/api/v1alpha1/shared"
	"github.com/kgateway-dev/kgateway/v2/pkg/deployer"
	"github.com/kgateway-dev/kgateway/v2/pkg/kgateway/bootstrapoverlay"
	"github.com/kgateway-dev/kgateway/v2/pkg/kgateway/wellknown"
)

// testCuratedPath is the path of testCuratedField.
const testCuratedPath = "spec.kube.envoyContainer.bootstrap.logLevel"

// testCuratedField is a curated field for tests: it is set by bootstrap.logLevel, which
// the in-memory defaults also set, and builds header_prefix from the merged value.
// build replaces the builder when it is not nil.
func testCuratedField(build func(merged *kgateway.KubernetesProxyConfig, base *envoybootstrapv3.Bootstrap) (*envoybootstrapv3.Bootstrap, error)) curatedField {
	if build == nil {
		build = func(merged *kgateway.KubernetesProxyConfig, _ *envoybootstrapv3.Bootstrap) (*envoybootstrapv3.Bootstrap, error) {
			return &envoybootstrapv3.Bootstrap{HeaderPrefix: "x-" + *merged.EnvoyContainer.Bootstrap.LogLevel}, nil
		}
	}
	return curatedField{
		path: testCuratedPath,
		isSet: func(proxyConfig *kgateway.KubernetesProxyConfig) bool {
			bootstrap := proxyConfig.GetEnvoyContainer().GetBootstrap()
			return bootstrap != nil && bootstrap.LogLevel != nil
		},
		build: build,
	}
}

// settingsApplied is the condition message when the Gateway's curated fields are applied.
const settingsApplied = "The bootstrap settings in the Gateway's parameters are applied."

// logLevelProxyConfig returns a spec.kube that sets bootstrap.logLevel to level.
func logLevelProxyConfig(level string) *kgateway.KubernetesProxyConfig {
	return withLogLevel(&kgateway.GatewayParameters{}, level).Spec.Kube
}

// withLogLevel returns gwp with bootstrap.logLevel set to level, keeping any overlay.
func withLogLevel(gwp *kgateway.GatewayParameters, level string) *kgateway.GatewayParameters {
	if gwp.Spec.Kube == nil {
		gwp.Spec.Kube = &kgateway.KubernetesProxyConfig{}
	}
	if gwp.Spec.Kube.EnvoyContainer == nil {
		gwp.Spec.Kube.EnvoyContainer = &kgateway.EnvoyContainer{}
	}
	if gwp.Spec.Kube.EnvoyContainer.Bootstrap == nil {
		gwp.Spec.Kube.EnvoyContainer.Bootstrap = &kgateway.EnvoyBootstrap{}
	}
	gwp.Spec.Kube.EnvoyContainer.Bootstrap.LogLevel = new(level)
	return gwp
}

func TestCuratedFieldNotSet(t *testing.T) {
	// Render a Gateway whose GatewayParameters leave the field to the in-memory default.
	objs, report, err := bootstrapTestCase{
		gatewayParams: gatewayParams(),
		curated:       []curatedField{testCuratedField(nil)},
	}.render(t)
	require.NoError(t, err)

	// The controller does not build a field that only an in-memory default sets. The
	// bootstrap is exactly what Helm rendered, and no condition is reported.
	envoyYaml, bs := renderedBootstrap(t, objs)
	assert.Empty(t, bs.GetHeaderPrefix(), "the field should not be built")
	assert.Contains(t, envoyYaml, "port_value: 19000\n", "the bootstrap should keep the Helm template's formatting")
	assert.NotContains(t, podTemplateAnnotations(t, objs), bootstrapoverlay.ValidationAnnotation)
	require.NotNil(t, report)
	assert.Empty(t, report.Conditions)
}

func TestCuratedFieldApplied(t *testing.T) {
	tests := []struct {
		name          string
		classParams   *kgateway.GatewayParameters
		gatewayParams *kgateway.GatewayParameters
		wantPrefix    string
	}{
		{
			name:          "set by the Gateway's GatewayParameters",
			gatewayParams: withLogLevel(gatewayParams(), "debug"),
			wantPrefix:    "x-debug",
		},
		{
			name:        "set by the GatewayClass's GatewayParameters",
			classParams: withLogLevel(emptyGatewayParameters(), "warn"),
			wantPrefix:  "x-warn",
		},
		{
			name:          "set by both: built from the merged value, where the Gateway's wins",
			classParams:   withLogLevel(emptyGatewayParameters(), "warn"),
			gatewayParams: withLogLevel(gatewayParams(), "debug"),
			wantPrefix:    "x-debug",
		},
		{
			name:          "with an overlay, which is merged after the field and wins",
			gatewayParams: withLogLevel(withOverlay(t, gatewayParams(), `{header_prefix: x-overlay}`), "debug"),
			wantPrefix:    "x-overlay",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Render the Gateway.
			objs, report, err := bootstrapTestCase{
				classParams:   tc.classParams,
				gatewayParams: tc.gatewayParams,
				curated:       []curatedField{testCuratedField(nil)},
			}.render(t)
			require.NoError(t, err)

			// The field is in the bootstrap, which goes through the pipeline.
			_, bs := renderedBootstrap(t, objs)
			assert.Equal(t, tc.wantPrefix, bs.GetHeaderPrefix())
			assert.Contains(t, podTemplateAnnotations(t, objs), bootstrapoverlay.ValidationAnnotation,
				"the pipeline should write the validation inputs")

			// The condition says the settings are applied.
			cond := bootstrapCondition(t, report)
			assert.Equal(t, metav1.ConditionTrue, cond.Status)
			assert.Equal(t, conditions.KgatewayReasonBootstrapApplied, cond.Reason)
			assert.Equal(t, settingsApplied, cond.Message)
			assert.Empty(t, report.Events)
		})
	}
}

func TestCuratedFieldOverride(t *testing.T) {
	// Render a Gateway that sets the field, through an override that post-processes
	// objects without providing bootstrap overlays.
	override := &postProcessingOverride{}
	objs, report, err := bootstrapTestCase{
		gatewayParams: withLogLevel(gatewayParams(), "debug"),
		curated:       []curatedField{testCuratedField(nil)},
		override: func(kgatewayValues deployer.HelmValuesGenerator) deployer.HelmValuesGenerator {
			override.HelmValuesGenerator = kgatewayValues
			return override
		},
	}.render(t)
	require.NoError(t, err)

	// The controller builds nothing, and reports no condition.
	_, bs := renderedBootstrap(t, objs)
	assert.Empty(t, bs.GetHeaderPrefix(), "the field should not be built for an override")
	assert.Empty(t, report.Conditions)
}

func TestCuratedFieldProvider(t *testing.T) {
	// enterpriseSource is a provider's own parameters resource.
	enterpriseSource := bootstrapoverlay.Source{Kind: "EnterpriseKgatewayParameters", Namespace: "default", Name: "ent"}

	// render renders a Gateway whose GatewayParameters set the field to "debug", through
	// an override that provides overlays and returns curated for the curated parameters.
	render := func(t *testing.T, field curatedField, curated func() (*CuratedParameters, error)) ([]client.Object, *deployer.PostProcessReport, error) {
		t.Helper()
		override := &overlayProvidingOverride{
			overlays: func(from []bootstrapoverlay.Overlay) ([]bootstrapoverlay.Overlay, error) { return from, nil },
			curated:  curated,
		}
		return bootstrapTestCase{
			gatewayParams: withLogLevel(gatewayParams(), "debug"),
			curated:       []curatedField{field},
			override: func(kgatewayValues deployer.HelmValuesGenerator) deployer.HelmValuesGenerator {
				override.HelmValuesGenerator = kgatewayValues
				return override
			},
		}.render(t)
	}

	t.Run("built from the provider's parameters, not the GatewayParameters", func(t *testing.T) {
		// Render with a provider whose own resource sets the field to "trace".
		objs, report, err := render(t, testCuratedField(nil), func() (*CuratedParameters, error) {
			return &CuratedParameters{
				Sources: []CuratedParametersSource{{Source: enterpriseSource, ProxyConfig: logLevelProxyConfig("trace")}},
				Merged:  logLevelProxyConfig("trace"),
			}, nil
		})
		require.NoError(t, err)

		// The field is built from the provider's merged parameters.
		_, bs := renderedBootstrap(t, objs)
		assert.Equal(t, "x-trace", bs.GetHeaderPrefix())
		cond := bootstrapCondition(t, report)
		assert.Equal(t, settingsApplied, cond.Message)
	})

	t.Run("no curated parameters", func(t *testing.T) {
		// Render with a provider that returns no curated parameters.
		objs, report, err := render(t, testCuratedField(nil), nil)
		require.NoError(t, err)

		// Nothing is built, although the GatewayParameters set the field.
		_, bs := renderedBootstrap(t, objs)
		assert.Empty(t, bs.GetHeaderPrefix(), "the field should not be built without curated parameters")
		assert.Empty(t, report.Conditions)
	})

	t.Run("the error names the provider's resource", func(t *testing.T) {
		// Render with a provider whose value the builder rejects.
		invalid := testCuratedField(func(*kgateway.KubernetesProxyConfig, *envoybootstrapv3.Bootstrap) (*envoybootstrapv3.Bootstrap, error) {
			return nil, bootstrapoverlay.InvalidValue(errors.New("must be an object"))
		})
		_, _, err := render(t, invalid, func() (*CuratedParameters, error) {
			return &CuratedParameters{
				Sources: []CuratedParametersSource{{Source: enterpriseSource, ProxyConfig: logLevelProxyConfig("trace")}},
				Merged:  logLevelProxyConfig("trace"),
			}, nil
		})

		// The error names the field and the provider's resource.
		overlayErr, ok := errors.AsType[*BootstrapOverlayError](err)
		require.True(t, ok, "expected a *BootstrapOverlayError, got %v", err)
		assert.Equal(t, conditions.KgatewayReasonBootstrapValidationFailed, overlayErr.Reason)
		assert.EqualError(t, overlayErr, testCuratedPath+" in EnterpriseKgatewayParameters default/ent: must be an object")
	})

	t.Run("a set field without merged parameters", func(t *testing.T) {
		// Render with a provider whose source sets the field but that returns no merged
		// parameters.
		_, _, err := render(t, testCuratedField(nil), func() (*CuratedParameters, error) {
			return &CuratedParameters{
				Sources: []CuratedParametersSource{{Source: enterpriseSource, ProxyConfig: logLevelProxyConfig("trace")}},
			}, nil
		})

		// The render fails, naming the field.
		assert.ErrorContains(t, err, "failed to resolve the curated parameters for Gateway default/gw: no merged parameters to build "+testCuratedPath+" from")
	})

	t.Run("the provider fails", func(t *testing.T) {
		// Render with a provider that returns an error.
		_, _, err := render(t, testCuratedField(nil), func() (*CuratedParameters, error) {
			return nil, errors.New("no EnterpriseKgatewayParameters")
		})

		// The render fails with the provider's error.
		assert.ErrorContains(t, err, "failed to get the curated parameters for Gateway default/gw: no EnterpriseKgatewayParameters")
	})
}

func TestCuratedFieldInvalid(t *testing.T) {
	// Render a Gateway whose field value the builder rejects.
	invalid := testCuratedField(func(*kgateway.KubernetesProxyConfig, *envoybootstrapv3.Bootstrap) (*envoybootstrapv3.Bootstrap, error) {
		return nil, bootstrapoverlay.InvalidValue(errors.New("must be an object"))
	})
	objs, _, err := bootstrapTestCase{
		classParams:   withLogLevel(emptyGatewayParameters(), "warn"),
		gatewayParams: withLogLevel(gatewayParams(), "debug"),
		curated:       []curatedField{invalid},
	}.render(t)

	// Nothing is deployed, and the error names the field and both GatewayParameters.
	assert.Nil(t, objs)
	overlayErr, ok := errors.AsType[*BootstrapOverlayError](err)
	require.True(t, ok, "expected a *BootstrapOverlayError, got %v", err)
	assert.Equal(t, conditions.KgatewayReasonBootstrapValidationFailed, overlayErr.Reason)
	wantErr := testCuratedPath + " in GatewayParameters default/" + wellknown.DefaultGatewayParametersName + " and GatewayParameters default/gw-params: must be an object"
	assert.EqualError(t, overlayErr, wantErr)

	// The event and the status say the settings were not applied.
	assert.Equal(t, []deployer.ReportEvent{bootstrapOverlayEvent(conditions.KgatewayReasonBootstrapValidationFailed,
		"Did not apply the bootstrap settings in the Gateway's parameters: "+wantErr)}, overlayErr.Events())
	assert.Equal(t, "the bootstrap settings in the Gateway's parameters apply", overlayErr.UntilApplied())
}

func TestCuratedFieldControllerError(t *testing.T) {
	// Render a Gateway whose builder fails on its own.
	broken := testCuratedField(func(*kgateway.KubernetesProxyConfig, *envoybootstrapv3.Bootstrap) (*envoybootstrapv3.Bootstrap, error) {
		return nil, errors.New("the generated bootstrap has no readiness_listener")
	})
	_, _, err := bootstrapTestCase{
		gatewayParams: withLogLevel(gatewayParams(), "debug"),
		curated:       []curatedField{broken},
	}.render(t)

	// The error is the controller's, and says so.
	overlayErr, ok := errors.AsType[*BootstrapOverlayError](err)
	require.True(t, ok, "expected a *BootstrapOverlayError, got %v", err)
	assert.Equal(t, conditions.KgatewayReasonBootstrapValidationFailed, overlayErr.Reason)
	assert.EqualError(t, overlayErr, "the controller failed to apply the bootstrap settings in the Gateway's parameters"+
		"; this is a kgateway defect, not a problem with the Gateway's parameters: failed to build "+testCuratedPath+
		": the generated bootstrap has no readiness_listener")
}

func TestBootstrapInputsWording(t *testing.T) {
	tests := []struct {
		name       string
		in         bootstrapInputs
		wantString string
		wantAgain  string
		wantVerb   string
		wantDefect string
	}{
		{
			name:       "the zero value names the overlays",
			wantString: "the bootstrap overlay",
			wantAgain:  "the overlay",
			wantVerb:   "is",
			wantDefect: "the controller failed to apply the bootstrap overlay; this is a kgateway defect, not a problem with the overlay: boom",
		},
		{
			name:       "overlays",
			in:         newBootstrapInputs([]bootstrapoverlay.Overlay{{}}, nil),
			wantString: "the bootstrap overlay",
			wantAgain:  "the overlay",
			wantVerb:   "is",
			wantDefect: "the controller failed to apply the bootstrap overlay; this is a kgateway defect, not a problem with the overlay: boom",
		},
		{
			name:       "curated fields, which are not listed",
			in:         newBootstrapInputs(nil, []bootstrapoverlay.CuratedField{{Field: "a"}, {Field: "b"}}),
			wantString: "the bootstrap settings in the Gateway's parameters",
			wantAgain:  "those settings",
			wantVerb:   "are",
			wantDefect: "the controller failed to apply the bootstrap settings in the Gateway's parameters; this is a kgateway defect, not a problem with the Gateway's parameters: boom",
		},
		{
			name:       "overlays and a curated field, named as the settings",
			in:         newBootstrapInputs([]bootstrapoverlay.Overlay{{}}, []bootstrapoverlay.CuratedField{{Field: "a"}}),
			wantString: "the bootstrap settings in the Gateway's parameters",
			wantAgain:  "those settings",
			wantVerb:   "are",
			wantDefect: "the controller failed to apply the bootstrap settings in the Gateway's parameters; this is a kgateway defect, not a problem with the Gateway's parameters: boom",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.wantString, tc.in.String())
			assert.Equal(t, tc.wantAgain, tc.in.again())
			assert.Equal(t, tc.wantVerb, tc.in.verb("is", "are"))
			assert.EqualError(t, tc.in.controllerDefect(errors.New("boom")), tc.wantDefect)
		})
	}
}

func TestCuratedFieldConditionWording(t *testing.T) {
	in := bootstrapInputs{curated: true}
	gw := &gwv1.Gateway{ObjectMeta: metav1.ObjectMeta{Generation: 1}}

	// The note on a failure names the settings.
	overlayErr := &BootstrapOverlayError{MountProblem: "a deploymentOverlay removes the mount", inputs: in}
	assert.Equal(t, "The proxy does not read the generated bootstrap (a deploymentOverlay removes the mount), so the bootstrap settings "+
		"in the Gateway's parameters have no effect on it; remove those settings, or fix them before removing that change, "+
		"to deploy the Gateway's other changes.", overlayErr.MountNote())

	// So does the condition on applied settings that are not mounted.
	cond := bootstrapAppliedCondition(gw, &BootstrapOverlayOutcome{inputs: in}, "a deploymentOverlay removes the mount")
	assert.Equal(t, "The bootstrap settings in the Gateway's parameters are not in effect: a deploymentOverlay removes the mount. "+
		"Routes are validated against Envoy's defaults, not those settings.", cond.Message)

	// With an overlay that sets a managed path, the condition says the overlay set it.
	cond = bootstrapAppliedCondition(gw, &BootstrapOverlayOutcome{
		inputs:       bootstrapInputs{overlay: true, curated: true},
		ManagedPaths: []bootstrapoverlay.ManagedPath{{Path: "node", Source: gatewayParamsSource()}},
	}, "")
	assert.Equal(t, settingsApplied+" "+
		"The overlay sets paths kgateway manages, which can disconnect the proxy from the controller or break its probes: node (GatewayParameters default/gw-params).",
		cond.Message)
}

// dnsResolverProxyConfig returns a spec.kube that sets bootstrap.dnsResolver with the
// given udpMaxQueries, which may be nil.
func dnsResolverProxyConfig(udpMaxQueries *int32) *kgateway.KubernetesProxyConfig {
	return &kgateway.KubernetesProxyConfig{EnvoyContainer: &kgateway.EnvoyContainer{Bootstrap: &kgateway.EnvoyBootstrap{
		DnsResolver: &kgateway.DnsResolver{UdpMaxQueries: udpMaxQueries},
	}}}
}

// withDnsResolver returns gwp with bootstrap.dnsResolver set with the given udpMaxQueries.
func withDnsResolver(gwp *kgateway.GatewayParameters, udpMaxQueries *int32) *kgateway.GatewayParameters {
	gwp.Spec.Kube = dnsResolverProxyConfig(udpMaxQueries)
	return gwp
}

// caresUdpMaxQueries returns the c-ares udp_max_queries of bs, and whether it is set.
func caresUdpMaxQueries(t *testing.T, bs *envoybootstrapv3.Bootstrap) (uint32, bool) {
	t.Helper()
	resolver := bs.GetTypedDnsResolverConfig()
	require.NotNil(t, resolver, "the bootstrap should have a DNS resolver")
	require.Equal(t, caresDnsResolverName, resolver.GetName())
	cares := &envoycaresv3.CaresDnsResolverConfig{}
	require.NoError(t, resolver.GetTypedConfig().UnmarshalTo(cares))
	return cares.GetUdpMaxQueries().GetValue(), cares.GetUdpMaxQueries() != nil
}

func TestBuildDnsResolver(t *testing.T) {
	tests := []struct {
		name          string
		udpMaxQueries *int32
		wantSet       bool
		want          uint32
	}{
		{name: "0 sets no limit", udpMaxQueries: new(int32(0))},
		{name: "a positive value is the limit", udpMaxQueries: new(int32(50)), wantSet: true, want: 50},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Build the partial.
			partial, err := buildDnsResolver(dnsResolverProxyConfig(tc.udpMaxQueries), &envoybootstrapv3.Bootstrap{})
			require.NoError(t, err)

			// It sets only the c-ares resolver, with the limit.
			got, set := caresUdpMaxQueries(t, partial)
			assert.Equal(t, tc.wantSet, set, "udp_max_queries set")
			assert.Equal(t, tc.want, got)
			partial.TypedDnsResolverConfig = nil
			assert.True(t, proto.Equal(&envoybootstrapv3.Bootstrap{}, partial), "the partial should set only the DNS resolver")
		})
	}

	// Without udpMaxQueries, it builds nothing.
	partial, err := buildDnsResolver(dnsResolverProxyConfig(nil), &envoybootstrapv3.Bootstrap{})
	require.NoError(t, err)
	assert.Nil(t, partial)
}

// The built resolver for udpMaxQueries 100 is the resolver the Helm template renders.
func TestDnsResolverMatchesTemplate(t *testing.T) {
	// Render the template and build the partial for the template's limit.
	rendered := renderBootstrap(t, nil)
	partial, err := buildDnsResolver(dnsResolverProxyConfig(new(int32(100))), rendered)
	require.NoError(t, err)

	// The resolvers are equal.
	require.NotNil(t, rendered.GetTypedDnsResolverConfig(), "the template should render a DNS resolver")
	assert.True(t, proto.Equal(rendered.GetTypedDnsResolverConfig(), partial.GetTypedDnsResolverConfig()),
		"built %v, rendered %v", partial.GetTypedDnsResolverConfig(), rendered.GetTypedDnsResolverConfig())
}

func TestDnsResolverField(t *testing.T) {
	tests := []struct {
		name          string
		classParams   *kgateway.GatewayParameters
		gatewayParams *kgateway.GatewayParameters
		wantSet       bool
		want          uint32
	}{
		{
			name:          "set by the Gateway's GatewayParameters",
			gatewayParams: withDnsResolver(gatewayParams(), new(int32(50))),
			wantSet:       true,
			want:          50,
		},
		{
			name:        "set by the GatewayClass's GatewayParameters",
			classParams: withDnsResolver(emptyGatewayParameters(), new(int32(50))),
			wantSet:     true,
			want:        50,
		},
		{
			name:          "set to 0, which removes the default limit",
			gatewayParams: withDnsResolver(gatewayParams(), new(int32(0))),
		},
		{
			name:          "set without udpMaxQueries by the Gateway: the GatewayClass's value is used",
			classParams:   withDnsResolver(emptyGatewayParameters(), new(int32(50))),
			gatewayParams: withDnsResolver(gatewayParams(), nil),
			wantSet:       true,
			want:          50,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Render the Gateway with kgateway's curated fields.
			objs, report, err := bootstrapTestCase{
				classParams:   tc.classParams,
				gatewayParams: tc.gatewayParams,
			}.render(t)
			require.NoError(t, err)

			// The bootstrap has the built resolver.
			_, bs := renderedBootstrap(t, objs)
			got, set := caresUdpMaxQueries(t, bs)
			assert.Equal(t, tc.wantSet, set, "udp_max_queries set")
			assert.Equal(t, tc.want, got)

			// The condition says the settings are applied.
			cond := bootstrapCondition(t, report)
			assert.Equal(t, metav1.ConditionTrue, cond.Status)
			assert.Equal(t, conditions.KgatewayReasonBootstrapApplied, cond.Reason)
			assert.Equal(t, settingsApplied, cond.Message)
		})
	}
}

func TestDnsResolverDefault(t *testing.T) {
	tests := []struct {
		name          string
		gatewayParams *kgateway.GatewayParameters
	}{
		{name: "dnsResolver not set", gatewayParams: gatewayParams()},
		{name: "dnsResolver set without udpMaxQueries", gatewayParams: withDnsResolver(gatewayParams(), nil)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Render the Gateway.
			objs, report, err := bootstrapTestCase{gatewayParams: tc.gatewayParams}.render(t)
			require.NoError(t, err)

			// Helm renders the default, and the bootstrap does not go through the pipeline.
			envoyYaml, bs := renderedBootstrap(t, objs)
			got, set := caresUdpMaxQueries(t, bs)
			assert.True(t, set, "udp_max_queries set")
			assert.Equal(t, uint32(100), got)
			assert.Contains(t, envoyYaml, "udp_max_queries: 100\n", "the bootstrap should keep the Helm template's formatting")
			assert.NotContains(t, podTemplateAnnotations(t, objs), bootstrapoverlay.ValidationAnnotation)
			require.NotNil(t, report)
			assert.Empty(t, report.Conditions)
		})
	}
}

// maxDownstreamConnectionsProxyConfig returns a spec.kube that sets
// bootstrap.maxDownstreamConnections to limit.
func maxDownstreamConnectionsProxyConfig(limit int64) *kgateway.KubernetesProxyConfig {
	return &kgateway.KubernetesProxyConfig{EnvoyContainer: &kgateway.EnvoyContainer{Bootstrap: &kgateway.EnvoyBootstrap{
		MaxDownstreamConnections: new(limit),
	}}}
}

// withMaxDownstreamConnections returns gwp with bootstrap.maxDownstreamConnections set to
// limit, keeping any overlay.
func withMaxDownstreamConnections(gwp *kgateway.GatewayParameters, limit int64) *kgateway.GatewayParameters {
	if gwp.Spec.Kube == nil {
		gwp.Spec.Kube = &kgateway.KubernetesProxyConfig{}
	}
	if gwp.Spec.Kube.EnvoyContainer == nil {
		gwp.Spec.Kube.EnvoyContainer = &kgateway.EnvoyContainer{}
	}
	if gwp.Spec.Kube.EnvoyContainer.Bootstrap == nil {
		gwp.Spec.Kube.EnvoyContainer.Bootstrap = &kgateway.EnvoyBootstrap{}
	}
	gwp.Spec.Kube.EnvoyContainer.Bootstrap.MaxDownstreamConnections = new(limit)
	return gwp
}

// downstreamConnectionsLimits returns the limit of each downstream connections monitor
// in bs.
func downstreamConnectionsLimits(t *testing.T, bs *envoybootstrapv3.Bootstrap) []int64 {
	t.Helper()
	var limits []int64
	for _, m := range bs.GetOverloadManager().GetResourceMonitors() {
		if m.GetName() != downstreamConnectionsMonitorName {
			continue
		}
		cfg := &envoydownstreamconnsv3.DownstreamConnectionsConfig{}
		require.NoError(t, m.GetTypedConfig().UnmarshalTo(cfg))
		limits = append(limits, cfg.GetMaxActiveDownstreamConnections())
	}
	return limits
}

func TestBuildMaxDownstreamConnections(t *testing.T) {
	// Build the partial for a limit.
	partial, err := buildMaxDownstreamConnections(maxDownstreamConnectionsProxyConfig(1000), &envoybootstrapv3.Bootstrap{})
	require.NoError(t, err)

	// It sets only the monitor, with the limit.
	assert.Equal(t, []int64{1000}, downstreamConnectionsLimits(t, partial))
	assert.Len(t, partial.GetOverloadManager().GetResourceMonitors(), 1)
	partial.OverloadManager = nil
	assert.True(t, proto.Equal(&envoybootstrapv3.Bootstrap{}, partial), "the partial should set only the overload manager")

	// Without a limit, it builds nothing.
	partial, err = buildMaxDownstreamConnections(&kgateway.KubernetesProxyConfig{}, &envoybootstrapv3.Bootstrap{})
	require.NoError(t, err)
	assert.Nil(t, partial)
}

// The built monitor is what the Helm template rendered for the same limit, saved in
// testdata before the template block was removed.
func TestMaxDownstreamConnectionsMatchesTemplate(t *testing.T) {
	// Parse what the template rendered.
	raw, err := os.ReadFile("testdata/curated/max-downstream-connections.yaml")
	require.NoError(t, err)
	rendered, err := bootstrapoverlay.ParseBootstrap(raw)
	require.NoError(t, err)

	// Build the partial for the same limit.
	partial, err := buildMaxDownstreamConnections(maxDownstreamConnectionsProxyConfig(1000000), &envoybootstrapv3.Bootstrap{})
	require.NoError(t, err)

	// They are equal.
	assert.True(t, proto.Equal(rendered, partial), "built %v, rendered %v", partial, rendered)
}

func TestMaxDownstreamConnectionsField(t *testing.T) {
	tests := []struct {
		name          string
		classParams   *kgateway.GatewayParameters
		gatewayParams *kgateway.GatewayParameters
		want          []int64
	}{
		{
			name:          "set by the Gateway's GatewayParameters",
			gatewayParams: withMaxDownstreamConnections(gatewayParams(), 1000),
			want:          []int64{1000},
		},
		{
			name:        "set by the GatewayClass's GatewayParameters",
			classParams: withMaxDownstreamConnections(emptyGatewayParameters(), 1000),
			want:        []int64{1000},
		},
		{
			name:          "set by both: the Gateway's value is used",
			classParams:   withMaxDownstreamConnections(emptyGatewayParameters(), 1000),
			gatewayParams: withMaxDownstreamConnections(gatewayParams(), 500),
			want:          []int64{500},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Render the Gateway with kgateway's curated fields.
			objs, report, err := bootstrapTestCase{
				classParams:   tc.classParams,
				gatewayParams: tc.gatewayParams,
			}.render(t)
			require.NoError(t, err)

			// The bootstrap has one monitor, with the limit.
			_, bs := renderedBootstrap(t, objs)
			assert.Equal(t, tc.want, downstreamConnectionsLimits(t, bs))

			// The condition says the settings are applied.
			cond := bootstrapCondition(t, report)
			assert.Equal(t, metav1.ConditionTrue, cond.Status)
			assert.Equal(t, conditions.KgatewayReasonBootstrapApplied, cond.Reason)
			assert.Equal(t, settingsApplied, cond.Message)
		})
	}
}

func TestMaxDownstreamConnectionsUnset(t *testing.T) {
	// Render a Gateway whose GatewayParameters do not set maxDownstreamConnections.
	objs, report, err := bootstrapTestCase{gatewayParams: gatewayParams()}.render(t)
	require.NoError(t, err)

	// The bootstrap has no overload manager, and does not go through the pipeline.
	_, bs := renderedBootstrap(t, objs)
	assert.Nil(t, bs.GetOverloadManager())
	require.NotNil(t, report)
	assert.Empty(t, report.Conditions)
}

// TestBootstrapOverlaysGeneratedEntryManaged covers an overlay that replaces the built
// monitor under WARN. Under PRUNE, the overlay's monitor is dropped and the built one
// stays.
func TestMaxDownstreamConnectionsOverlayPruned(t *testing.T) {
	// Render a Gateway that sets maxDownstreamConnections and an overlay with its own
	// downstream connections monitor, under PRUNE.
	gwp := withOverlay(t, gatewayParams(), `
overload_manager:
  resource_monitors:
  - name: envoy.resource_monitors.global_downstream_max_connections
    typed_config:
      "@type": type.googleapis.com/envoy.extensions.resource_monitors.downstream_connections.v3.DownstreamConnectionsConfig
      max_active_downstream_connections: 500`)
	objs, report, err := bootstrapTestCase{
		gatewayParams: withMaxDownstreamConnections(gwp, 100),
		managedPaths:  apisettings.BootstrapOverlayManagedPathsPrune,
	}.render(t)
	require.NoError(t, err)

	// The built monitor stays.
	_, bs := renderedBootstrap(t, objs)
	assert.Equal(t, []int64{100}, downstreamConnectionsLimits(t, bs))

	// The condition names the dropped path.
	cond := bootstrapCondition(t, report)
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.Equal(t, conditions.KgatewayReasonBootstrapPathsIgnored, cond.Reason)
	assert.Contains(t, cond.Message,
		"overload_manager.resource_monitors[name=envoy.resource_monitors.global_downstream_max_connections] (GatewayParameters default/gw-params)")
}

// readinessProbeProxyProtocolProxyConfig returns a spec.kube that sets
// bootstrap.enableReadinessProbeProxyProtocol to enabled.
func readinessProbeProxyProtocolProxyConfig(enabled bool) *kgateway.KubernetesProxyConfig {
	return &kgateway.KubernetesProxyConfig{EnvoyContainer: &kgateway.EnvoyContainer{Bootstrap: &kgateway.EnvoyBootstrap{
		EnableReadinessProbeProxyProtocol: new(enabled),
	}}}
}

// withReadinessProbeProxyProtocol returns gwp with
// bootstrap.enableReadinessProbeProxyProtocol set to enabled, keeping any overlay.
func withReadinessProbeProxyProtocol(gwp *kgateway.GatewayParameters, enabled bool) *kgateway.GatewayParameters {
	if gwp.Spec.Kube == nil {
		gwp.Spec.Kube = &kgateway.KubernetesProxyConfig{}
	}
	if gwp.Spec.Kube.EnvoyContainer == nil {
		gwp.Spec.Kube.EnvoyContainer = &kgateway.EnvoyContainer{}
	}
	if gwp.Spec.Kube.EnvoyContainer.Bootstrap == nil {
		gwp.Spec.Kube.EnvoyContainer.Bootstrap = &kgateway.EnvoyBootstrap{}
	}
	gwp.Spec.Kube.EnvoyContainer.Bootstrap.EnableReadinessProbeProxyProtocol = new(enabled)
	return gwp
}

// readinessListener returns bs's readiness listener, failing the test when it has none.
func readinessListener(t *testing.T, bs *envoybootstrapv3.Bootstrap) *envoylistenerv3.Listener {
	t.Helper()
	for _, l := range bs.GetStaticResources().GetListeners() {
		if l.GetName() == readinessListenerName {
			return l
		}
	}
	require.FailNow(t, "the bootstrap has no readiness listener")
	return nil
}

// readinessListenerFilters returns the names of the listener filters on bs's readiness
// listener.
func readinessListenerFilters(t *testing.T, bs *envoybootstrapv3.Bootstrap) []string {
	t.Helper()
	var names []string
	for _, f := range readinessListener(t, bs).GetListenerFilters() {
		names = append(names, f.GetName())
	}
	return names
}

func TestBuildReadinessProbeProxyProtocol(t *testing.T) {
	// Build the partial from the generated bootstrap.
	base := renderBootstrap(t, nil)
	original := proto.CloneOf(base)
	partial, err := buildReadinessProbeProxyProtocol(readinessProbeProxyProtocolProxyConfig(true), base)
	require.NoError(t, err)

	// It sets only the readiness listener: base's listener with the filter added.
	listeners := partial.GetStaticResources().GetListeners()
	require.Len(t, listeners, 1)
	assert.Equal(t, []string{"envoy.filters.listener.proxy_protocol"}, readinessListenerFilters(t, partial))
	withoutFilter := proto.CloneOf(listeners[0])
	withoutFilter.ListenerFilters = nil
	assert.True(t, proto.Equal(readinessListener(t, base), withoutFilter), "the rest of the listener should be base's")
	partial.StaticResources = nil
	assert.True(t, proto.Equal(&envoybootstrapv3.Bootstrap{}, partial), "the partial should set only the listener")

	// base is not modified.
	assert.True(t, proto.Equal(original, base), "the builder should not modify base")

	// When the field is false or not set, it builds nothing.
	for _, cfg := range []*kgateway.KubernetesProxyConfig{readinessProbeProxyProtocolProxyConfig(false), {}} {
		partial, err = buildReadinessProbeProxyProtocol(cfg, base)
		require.NoError(t, err)
		assert.Nil(t, partial)
	}

	// Without a readiness listener in base, it fails.
	_, err = buildReadinessProbeProxyProtocol(readinessProbeProxyProtocolProxyConfig(true), &envoybootstrapv3.Bootstrap{})
	require.EqualError(t, err, "the generated bootstrap has no readiness_listener")
}

// The built listener is what the Helm template rendered for the same values, saved in
// testdata before the template block was removed.
func TestReadinessProbeProxyProtocolMatchesTemplate(t *testing.T) {
	// Parse what the template rendered.
	raw, err := os.ReadFile("testdata/curated/readiness-probe-proxy-protocol.yaml")
	require.NoError(t, err)
	rendered, err := bootstrapoverlay.ParseBootstrap(raw)
	require.NoError(t, err)

	// Build the partial from the bootstrap the template renders now.
	partial, err := buildReadinessProbeProxyProtocol(readinessProbeProxyProtocolProxyConfig(true), renderBootstrap(t, nil))
	require.NoError(t, err)

	// They are equal.
	assert.True(t, proto.Equal(rendered, partial), "built %v, rendered %v", partial, rendered)
}

func TestReadinessProbeProxyProtocolField(t *testing.T) {
	tests := []struct {
		name          string
		classParams   *kgateway.GatewayParameters
		gatewayParams *kgateway.GatewayParameters
		want          []string
	}{
		{
			name:          "enabled by the Gateway's GatewayParameters",
			gatewayParams: withReadinessProbeProxyProtocol(gatewayParams(), true),
			want:          []string{"envoy.filters.listener.proxy_protocol"},
		},
		{
			name:        "enabled by the GatewayClass's GatewayParameters",
			classParams: withReadinessProbeProxyProtocol(emptyGatewayParameters(), true),
			want:        []string{"envoy.filters.listener.proxy_protocol"},
		},
		{
			name:          "enabled by the GatewayClass's and disabled by the Gateway's",
			classParams:   withReadinessProbeProxyProtocol(emptyGatewayParameters(), true),
			gatewayParams: withReadinessProbeProxyProtocol(gatewayParams(), false),
		},
		{
			name:          "disabled by the Gateway's GatewayParameters",
			gatewayParams: withReadinessProbeProxyProtocol(gatewayParams(), false),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Render the Gateway with kgateway's curated fields.
			objs, report, err := bootstrapTestCase{
				classParams:   tc.classParams,
				gatewayParams: tc.gatewayParams,
			}.render(t)
			require.NoError(t, err)

			// The readiness listener has the filter only when the merged value enables it.
			_, bs := renderedBootstrap(t, objs)
			assert.Equal(t, tc.want, readinessListenerFilters(t, bs))

			// The field is set, so the Gateway goes through the pipeline even when the
			// value adds nothing, and the condition says the settings are applied.
			cond := bootstrapCondition(t, report)
			assert.Equal(t, metav1.ConditionTrue, cond.Status)
			assert.Equal(t, conditions.KgatewayReasonBootstrapApplied, cond.Reason)
			assert.Equal(t, settingsApplied, cond.Message)
		})
	}
}

func TestReadinessProbeProxyProtocolUnset(t *testing.T) {
	// Render a Gateway whose GatewayParameters do not set the field.
	objs, report, err := bootstrapTestCase{gatewayParams: gatewayParams()}.render(t)
	require.NoError(t, err)

	// The readiness listener has no listener filters, and the Gateway does not go
	// through the pipeline.
	_, bs := renderedBootstrap(t, objs)
	assert.Empty(t, readinessListenerFilters(t, bs))
	require.NotNil(t, report)
	assert.Empty(t, report.Conditions)
}

func TestReadinessProbeProxyProtocolOverlay(t *testing.T) {
	// The overlay replaces the readiness listener with one on port 8083 and no listener
	// filters.
	const overlay = `
static_resources:
  listeners:
  - name: readiness_listener
    address: {socket_address: {address: 0.0.0.0, port_value: 8083}}`
	const path = "static_resources.listeners[name=readiness_listener] (GatewayParameters default/gw-params)"
	tests := []struct {
		name         string
		managedPaths apisettings.BootstrapOverlayManagedPathsMode
		wantPort     uint32
		wantFilters  []string
		wantReason   string
	}{
		{
			name:         "WARN: the overlay's listener replaces the built one, filter included",
			managedPaths: apisettings.BootstrapOverlayManagedPathsWarn,
			wantPort:     8083,
			wantReason:   conditions.KgatewayReasonBootstrapManagedPathsOverridden,
		},
		{
			name:         "PRUNE: the overlay's listener is dropped and the built one stays",
			managedPaths: apisettings.BootstrapOverlayManagedPathsPrune,
			wantPort:     8082,
			wantFilters:  []string{"envoy.filters.listener.proxy_protocol"},
			wantReason:   conditions.KgatewayReasonBootstrapPathsIgnored,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Render a Gateway that enables the filter and has the overlay.
			objs, report, err := bootstrapTestCase{
				gatewayParams: withReadinessProbeProxyProtocol(withOverlay(t, gatewayParams(), overlay), true),
				managedPaths:  tc.managedPaths,
			}.render(t)
			require.NoError(t, err)

			// The readiness listener is the one the mode keeps.
			_, bs := renderedBootstrap(t, objs)
			assert.Equal(t, tc.wantPort, readinessListener(t, bs).GetAddress().GetSocketAddress().GetPortValue())
			assert.Equal(t, tc.wantFilters, readinessListenerFilters(t, bs))

			// The condition names the listener as a managed path.
			cond := bootstrapCondition(t, report)
			assert.Equal(t, metav1.ConditionTrue, cond.Status)
			assert.Equal(t, tc.wantReason, cond.Reason)
			assert.Contains(t, cond.Message, path)
		})
	}
}

// statsMatcherProxyConfig returns a spec.kube that sets stats.matcher to m.
func statsMatcherProxyConfig(m *kgateway.StatsMatcher) *kgateway.KubernetesProxyConfig {
	return &kgateway.KubernetesProxyConfig{Stats: &kgateway.StatsConfig{Matcher: m}}
}

// withStatsMatcher returns gwp with stats.matcher set to m, keeping any overlay.
func withStatsMatcher(gwp *kgateway.GatewayParameters, m *kgateway.StatsMatcher) *kgateway.GatewayParameters {
	if gwp.Spec.Kube == nil {
		gwp.Spec.Kube = &kgateway.KubernetesProxyConfig{}
	}
	gwp.Spec.Kube.Stats = &kgateway.StatsConfig{Matcher: m}
	return gwp
}

// inclusionPrefixes returns a stats matcher whose inclusion list has a prefix pattern
// for each of prefixes.
func inclusionPrefixes(prefixes ...string) *kgateway.StatsMatcher {
	m := &kgateway.StatsMatcher{}
	for _, p := range prefixes {
		m.InclusionList = append(m.InclusionList, shared.StringMatcher{Prefix: new(p)})
	}
	return m
}

// statsPatterns returns the list bs's stats matcher sets, "inclusion" or "exclusion",
// and its patterns, each written as kind=value with "/i" when it ignores case.
func statsPatterns(bs *envoybootstrapv3.Bootstrap) (string, []string) {
	sm := bs.GetStatsConfig().GetStatsMatcher()
	list, patterns := "", sm.GetInclusionList().GetPatterns()
	switch {
	case sm.GetInclusionList() != nil:
		list = "inclusion"
	case sm.GetExclusionList() != nil:
		list, patterns = "exclusion", sm.GetExclusionList().GetPatterns()
	}
	var out []string
	for _, p := range patterns {
		var s string
		switch {
		case p.GetExact() != "":
			s = "exact=" + p.GetExact()
		case p.GetPrefix() != "":
			s = "prefix=" + p.GetPrefix()
		case p.GetSuffix() != "":
			s = "suffix=" + p.GetSuffix()
		case p.GetContains() != "":
			s = "contains=" + p.GetContains()
		case p.GetSafeRegex() != nil:
			s = "safeRegex=" + p.GetSafeRegex().GetRegex()
		}
		if p.GetIgnoreCase() {
			s += "/i"
		}
		out = append(out, s)
	}
	return list, out
}

func TestBuildStatsMatcher(t *testing.T) {
	tests := []struct {
		name         string
		matcher      *kgateway.StatsMatcher
		wantList     string
		wantPatterns []string
	}{
		{
			name: "inclusion list, every match type",
			matcher: &kgateway.StatsMatcher{InclusionList: []shared.StringMatcher{
				{Exact: new("cluster.a.upstream_cx_total")},
				{Prefix: new("http.")},
				{Suffix: new(".pending")},
				{Contains: new("CLUSTER"), IgnoreCase: new(true)},
				{SafeRegex: new(`cluster\..*`)},
			}},
			wantList:     "inclusion",
			wantPatterns: []string{"exact=cluster.a.upstream_cx_total", "prefix=http.", "suffix=.pending", "contains=CLUSTER/i", `safeRegex=cluster\..*`},
		},
		{
			name:         "exclusion list",
			matcher:      &kgateway.StatsMatcher{ExclusionList: []shared.StringMatcher{{Prefix: new("listener.")}}},
			wantList:     "exclusion",
			wantPatterns: []string{"prefix=listener."},
		},
		{
			// The Helm template wrote patterns unquoted, so YAML read these as a bool, a
			// number, a map and a string cut at the comment.
			name: "values YAML would read as other types are used as written",
			matcher: &kgateway.StatsMatcher{InclusionList: []shared.StringMatcher{
				{Exact: new("true")},
				{Exact: new("123")},
				{Prefix: new("a: b")},
				{Contains: new("foo # x")},
			}},
			wantList:     "inclusion",
			wantPatterns: []string{"exact=true", "exact=123", "prefix=a: b", "contains=foo # x"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Build the partial.
			partial, err := buildStatsMatcher(statsMatcherProxyConfig(tc.matcher), &envoybootstrapv3.Bootstrap{})
			require.NoError(t, err)

			// It sets only the stats matcher, with the patterns in order.
			list, patterns := statsPatterns(partial)
			assert.Equal(t, tc.wantList, list)
			assert.Equal(t, tc.wantPatterns, patterns)
			partial.StatsConfig.StatsMatcher = nil
			assert.True(t, proto.Equal(&envoybootstrapv3.Bootstrap{StatsConfig: &envoymetricsv3.StatsConfig{}}, partial),
				"the partial should set only stats_config.stats_matcher")
		})
	}

	// Without patterns, it builds nothing.
	for _, m := range []*kgateway.StatsMatcher{nil, {}, {InclusionList: []shared.StringMatcher{}}} {
		partial, err := buildStatsMatcher(statsMatcherProxyConfig(m), &envoybootstrapv3.Bootstrap{})
		require.NoError(t, err)
		assert.Nil(t, partial)
	}
}

// The built matcher is what the Helm template rendered for the same values, saved in
// testdata before the template block was removed.
func TestStatsMatcherMatchesTemplate(t *testing.T) {
	tests := []struct {
		fixture string
		matcher *kgateway.StatsMatcher
	}{
		{
			fixture: "stats-matcher-inclusion.yaml",
			matcher: &kgateway.StatsMatcher{InclusionList: []shared.StringMatcher{
				{Exact: new("cluster.my_service.upstream_cx_total")},
				{Prefix: new("http.")},
				{Suffix: new(".pending")},
				{Contains: new("CLUSTER"), IgnoreCase: new(true)},
				{SafeRegex: new(`cluster\..*\.upstream_cx.*`)},
			}},
		},
		{
			fixture: "stats-matcher-exclusion.yaml",
			matcher: &kgateway.StatsMatcher{ExclusionList: []shared.StringMatcher{
				{Prefix: new("http."), IgnoreCase: new(true)},
				{SafeRegex: new(`^listener\..*`)},
			}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.fixture, func(t *testing.T) {
			// Parse what the template rendered.
			raw, err := os.ReadFile("testdata/curated/" + tc.fixture)
			require.NoError(t, err)
			rendered, err := bootstrapoverlay.ParseBootstrap(raw)
			require.NoError(t, err)

			// Build the partial for the same values.
			partial, err := buildStatsMatcher(statsMatcherProxyConfig(tc.matcher), &envoybootstrapv3.Bootstrap{})
			require.NoError(t, err)

			// They are equal.
			assert.True(t, proto.Equal(rendered, partial), "built %v, rendered %v", partial, rendered)
		})
	}
}

func TestStatsMatcherField(t *testing.T) {
	tests := []struct {
		name          string
		classParams   *kgateway.GatewayParameters
		gatewayParams *kgateway.GatewayParameters
		want          []string
	}{
		{
			name:          "set by the Gateway's GatewayParameters",
			gatewayParams: withStatsMatcher(gatewayParams(), inclusionPrefixes("gateway.")),
			want:          []string{"prefix=gateway."},
		},
		{
			name:        "set by the GatewayClass's GatewayParameters",
			classParams: withStatsMatcher(emptyGatewayParameters(), inclusionPrefixes("class.")),
			want:        []string{"prefix=class."},
		},
		{
			name:          "set by both: the Gateway's matcher replaces the GatewayClass's",
			classParams:   withStatsMatcher(emptyGatewayParameters(), inclusionPrefixes("class.")),
			gatewayParams: withStatsMatcher(gatewayParams(), inclusionPrefixes("gateway.")),
			want:          []string{"prefix=gateway."},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Render the Gateway with kgateway's curated fields.
			objs, report, err := bootstrapTestCase{
				classParams:   tc.classParams,
				gatewayParams: tc.gatewayParams,
			}.render(t)
			require.NoError(t, err)

			// The bootstrap has the matcher's patterns.
			_, bs := renderedBootstrap(t, objs)
			list, patterns := statsPatterns(bs)
			assert.Equal(t, "inclusion", list)
			assert.Equal(t, tc.want, patterns)

			// The condition says the settings are applied.
			cond := bootstrapCondition(t, report)
			assert.Equal(t, metav1.ConditionTrue, cond.Status)
			assert.Equal(t, conditions.KgatewayReasonBootstrapApplied, cond.Reason)
			assert.Equal(t, settingsApplied, cond.Message)
		})
	}
}

func TestStatsMatcherUnset(t *testing.T) {
	// Render a Gateway whose GatewayParameters do not set stats.matcher.
	objs, report, err := bootstrapTestCase{gatewayParams: gatewayParams()}.render(t)
	require.NoError(t, err)

	// The bootstrap has no stats_config, and does not go through the pipeline.
	_, bs := renderedBootstrap(t, objs)
	assert.Nil(t, bs.GetStatsConfig())
	require.NotNil(t, report)
	assert.Empty(t, report.Conditions)
}

func TestStatsMatcherNoMatchType(t *testing.T) {
	// Render a Gateway whose stats.matcher has a pattern with no match type. The CRD
	// does not allow it.
	_, _, err := bootstrapTestCase{
		gatewayParams: withStatsMatcher(gatewayParams(), &kgateway.StatsMatcher{
			ExclusionList: []shared.StringMatcher{{Prefix: new("http.")}, {IgnoreCase: new(true)}},
		}),
	}.render(t)

	// The value is reported as invalid, and the error names the field and the pattern.
	overlayErr, ok := errors.AsType[*BootstrapOverlayError](err)
	require.True(t, ok, "expected a *BootstrapOverlayError, got %v", err)
	assert.Equal(t, conditions.KgatewayReasonBootstrapValidationFailed, overlayErr.Reason)
	assert.EqualError(t, overlayErr, "spec.kube.stats.matcher in GatewayParameters default/gw-params: "+
		"exclusionList[1] sets no match type; set one of exact, prefix, suffix, contains or safeRegex")
}

func TestStatsMatcherOverlay(t *testing.T) {
	// Render a Gateway that sets stats.matcher and an overlay with its own inclusion
	// patterns.
	gwp := withOverlay(t, gatewayParams(), `{stats_config: {stats_matcher: {inclusion_list: {patterns: [{prefix: overlay.}]}}}}`)
	objs, report, err := bootstrapTestCase{
		gatewayParams: withStatsMatcher(gwp, inclusionPrefixes("curated.")),
	}.render(t)
	require.NoError(t, err)

	// The overlay's patterns come before the built ones.
	_, bs := renderedBootstrap(t, objs)
	list, patterns := statsPatterns(bs)
	assert.Equal(t, "inclusion", list)
	assert.Equal(t, []string{"prefix=overlay.", "prefix=curated."}, patterns)

	// The stats matcher has no named entries, so no managed path is reported.
	cond := bootstrapCondition(t, report)
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.Equal(t, conditions.KgatewayReasonBootstrapApplied, cond.Reason)
}

// textLogFormat returns a logFormat with text set to text.
func textLogFormat(text string) *kgateway.LogFormat {
	return &kgateway.LogFormat{Text: new(text)}
}

// jsonLogFormat returns a logFormat with json set to raw.
func jsonLogFormat(raw string) *kgateway.LogFormat {
	return &kgateway.LogFormat{JSON: &runtime.RawExtension{Raw: []byte(raw)}}
}

// logFormatProxyConfig returns a spec.kube that sets bootstrap.logFormat to lf.
func logFormatProxyConfig(lf *kgateway.LogFormat) *kgateway.KubernetesProxyConfig {
	return &kgateway.KubernetesProxyConfig{EnvoyContainer: &kgateway.EnvoyContainer{
		Bootstrap: &kgateway.EnvoyBootstrap{LogFormat: lf},
	}}
}

// withLogFormat returns gwp with bootstrap.logFormat set to lf, keeping any overlay.
func withLogFormat(gwp *kgateway.GatewayParameters, lf *kgateway.LogFormat) *kgateway.GatewayParameters {
	if gwp.Spec.Kube == nil {
		gwp.Spec.Kube = &kgateway.KubernetesProxyConfig{}
	}
	if gwp.Spec.Kube.EnvoyContainer == nil {
		gwp.Spec.Kube.EnvoyContainer = &kgateway.EnvoyContainer{}
	}
	if gwp.Spec.Kube.EnvoyContainer.Bootstrap == nil {
		gwp.Spec.Kube.EnvoyContainer.Bootstrap = &kgateway.EnvoyBootstrap{}
	}
	gwp.Spec.Kube.EnvoyContainer.Bootstrap.LogFormat = lf
	return gwp
}

// logFormatOf returns bs's application log format as "text=" and the text format, or
// "json=" and the JSON format with its keys sorted. It returns "" when bs sets neither.
func logFormatOf(t *testing.T, bs *envoybootstrapv3.Bootstrap) string {
	t.Helper()
	lf := bs.GetApplicationLogConfig().GetLogFormat()
	switch {
	case lf.GetJsonFormat() != nil:
		j, err := json.Marshal(lf.GetJsonFormat().AsMap())
		require.NoError(t, err)
		return "json=" + string(j)
	case lf.GetLogFormat() != nil:
		return "text=" + lf.GetTextFormat()
	}
	return ""
}

func TestBuildLogFormat(t *testing.T) {
	tests := []struct {
		name string
		lf   *kgateway.LogFormat
		want string
	}{
		{
			name: "text",
			lf:   textLogFormat("[%l] %v"),
			want: "text=[%l] %v",
		},
		{
			name: "empty text",
			lf:   textLogFormat(""),
			want: "text=",
		},
		{
			name: "json, nested",
			lf:   jsonLogFormat(`{"level":"%l","nested":{"message":"%j"}}`),
			want: `json={"level":"%l","nested":{"message":"%j"}}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Build the partial.
			partial, err := buildLogFormat(logFormatProxyConfig(tc.lf), &envoybootstrapv3.Bootstrap{})
			require.NoError(t, err)

			// It sets only the application log format.
			assert.Equal(t, tc.want, logFormatOf(t, partial))
			partial.ApplicationLogConfig.LogFormat = nil
			assert.True(t, proto.Equal(&envoybootstrapv3.Bootstrap{ApplicationLogConfig: &envoybootstrapv3.Bootstrap_ApplicationLogConfig{}}, partial),
				"the partial should set only application_log_config.log_format")
		})
	}

	// Without a format, it builds nothing.
	for _, lf := range []*kgateway.LogFormat{nil, {}} {
		partial, err := buildLogFormat(logFormatProxyConfig(lf), &envoybootstrapv3.Bootstrap{})
		require.NoError(t, err)
		assert.Nil(t, partial)
	}
}

func TestBuildLogFormatJSONNotObject(t *testing.T) {
	for _, raw := range []string{`["%l"]`, `"%l"`, `null`} {
		t.Run(raw, func(t *testing.T) {
			// Build the partial from a json that is not an object.
			_, err := buildLogFormat(logFormatProxyConfig(jsonLogFormat(raw)), &envoybootstrapv3.Bootstrap{})

			// The value is reported as invalid.
			require.ErrorContains(t, err, "json is not a JSON object")
			_, err = bootstrapoverlay.ApplyCurated(&envoybootstrapv3.Bootstrap{}, []bootstrapoverlay.CuratedField{{
				Field: logFormatField.path,
				Build: func(base *envoybootstrapv3.Bootstrap) (*envoybootstrapv3.Bootstrap, error) {
					return buildLogFormat(logFormatProxyConfig(jsonLogFormat(raw)), base)
				},
			}})
			_, ok := errors.AsType[*bootstrapoverlay.InvalidCuratedFieldError](err)
			assert.True(t, ok, "expected an *InvalidCuratedFieldError, got %v", err)
		})
	}
}

// The built log format is what the Helm template rendered for the same values, saved in
// testdata before the template block was removed.
func TestLogFormatMatchesTemplate(t *testing.T) {
	tests := []struct {
		fixture string
		lf      *kgateway.LogFormat
	}{
		{
			fixture: "log-format-text.yaml",
			lf:      textLogFormat(`[%Y-%m-%d %T.%e][%l][%n] "%v" \ 'x' # y: z`),
		},
		{
			fixture: "log-format-json.yaml",
			lf:      jsonLogFormat(`{"level":"%l","true":"true","num":"123","nested":{"message":"%j","fixed":"a: b # c"},"quoted":"\"q\" \\ x"}`),
		},
	}
	for _, tc := range tests {
		t.Run(tc.fixture, func(t *testing.T) {
			// Parse what the template rendered.
			raw, err := os.ReadFile("testdata/curated/" + tc.fixture)
			require.NoError(t, err)
			rendered, err := bootstrapoverlay.ParseBootstrap(raw)
			require.NoError(t, err)

			// Build the partial for the same values.
			partial, err := buildLogFormat(logFormatProxyConfig(tc.lf), &envoybootstrapv3.Bootstrap{})
			require.NoError(t, err)

			// They are equal.
			assert.True(t, proto.Equal(rendered, partial), "built %v, rendered %v", partial, rendered)
		})
	}
}

func TestLogFormatField(t *testing.T) {
	tests := []struct {
		name          string
		classParams   *kgateway.GatewayParameters
		gatewayParams *kgateway.GatewayParameters
		want          string
	}{
		{
			name:          "set by the Gateway's GatewayParameters",
			gatewayParams: withLogFormat(gatewayParams(), textLogFormat("gateway %v")),
			want:          "text=gateway %v",
		},
		{
			name:        "set by the GatewayClass's GatewayParameters",
			classParams: withLogFormat(emptyGatewayParameters(), textLogFormat("class %v")),
			want:        "text=class %v",
		},
		{
			name:          "set by both: the Gateway's json replaces the GatewayClass's whole",
			classParams:   withLogFormat(emptyGatewayParameters(), jsonLogFormat(`{"class":"%l","both":"class"}`)),
			gatewayParams: withLogFormat(gatewayParams(), jsonLogFormat(`{"both":"gateway"}`)),
			want:          `json={"both":"gateway"}`,
		},
		{
			name:          "set by both: the Gateway's text replaces the GatewayClass's json",
			classParams:   withLogFormat(emptyGatewayParameters(), jsonLogFormat(`{"class":"%l"}`)),
			gatewayParams: withLogFormat(gatewayParams(), textLogFormat("gateway %v")),
			want:          "text=gateway %v",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Render the Gateway with kgateway's curated fields.
			objs, report, err := bootstrapTestCase{
				classParams:   tc.classParams,
				gatewayParams: tc.gatewayParams,
			}.render(t)
			require.NoError(t, err)

			// The bootstrap has the log format.
			_, bs := renderedBootstrap(t, objs)
			assert.Equal(t, tc.want, logFormatOf(t, bs))

			// The condition says the settings are applied.
			cond := bootstrapCondition(t, report)
			assert.Equal(t, metav1.ConditionTrue, cond.Status)
			assert.Equal(t, conditions.KgatewayReasonBootstrapApplied, cond.Reason)
			assert.Equal(t, settingsApplied, cond.Message)
		})
	}
}

func TestLogFormatUnset(t *testing.T) {
	// Render a Gateway whose GatewayParameters do not set logFormat.
	objs, report, err := bootstrapTestCase{gatewayParams: gatewayParams()}.render(t)
	require.NoError(t, err)

	// The bootstrap has no application_log_config, and does not go through the pipeline.
	_, bs := renderedBootstrap(t, objs)
	assert.Nil(t, bs.GetApplicationLogConfig())
	require.NotNil(t, report)
	assert.Empty(t, report.Conditions)
}

func TestLogFormatJSONNotObject(t *testing.T) {
	// Render a Gateway whose logFormat json is a list. The CRD does not allow it.
	_, _, err := bootstrapTestCase{
		gatewayParams: withLogFormat(gatewayParams(), jsonLogFormat(`["%l"]`)),
	}.render(t)

	// The value is reported as invalid, and the error names the field.
	overlayErr, ok := errors.AsType[*BootstrapOverlayError](err)
	require.True(t, ok, "expected a *BootstrapOverlayError, got %v", err)
	assert.Equal(t, conditions.KgatewayReasonBootstrapValidationFailed, overlayErr.Reason)
	assert.ErrorContains(t, overlayErr, "spec.kube.envoyContainer.bootstrap.logFormat in GatewayParameters default/gw-params: json is not a JSON object")
}

func TestLogFormatOverlay(t *testing.T) {
	// Render a Gateway that sets logFormat json and an overlay with a text format.
	gwp := withOverlay(t, gatewayParams(), `{application_log_config: {log_format: {text_format: "overlay %v"}}}`)
	objs, report, err := bootstrapTestCase{
		gatewayParams: withLogFormat(gwp, jsonLogFormat(`{"curated":"%v"}`)),
	}.render(t)
	require.NoError(t, err)

	// The overlay's format replaces the built one.
	_, bs := renderedBootstrap(t, objs)
	assert.Equal(t, "text=overlay %v", logFormatOf(t, bs))

	// The log format has no named entries, so no managed path is reported.
	cond := bootstrapCondition(t, report)
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.Equal(t, conditions.KgatewayReasonBootstrapApplied, cond.Reason)
}
