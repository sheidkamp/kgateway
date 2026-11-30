package deployer

import (
	"errors"
	"testing"

	envoybootstrapv3 "github.com/envoyproxy/go-control-plane/envoy/config/bootstrap/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/kgateway-dev/kgateway/v2/api/conditions"
	"github.com/kgateway-dev/kgateway/v2/api/v1alpha1/kgateway"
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
