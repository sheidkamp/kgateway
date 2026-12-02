package deployer

import (
	"fmt"

	envoybootstrapv3 "github.com/envoyproxy/go-control-plane/envoy/config/bootstrap/v3"

	"github.com/kgateway-dev/kgateway/v2/api/v1alpha1/kgateway"
	"github.com/kgateway-dev/kgateway/v2/pkg/kgateway/bootstrapoverlay"
)

// CuratedParameters are the parameters a Gateway's curated fields are built from. Each
// curated field is a field of KubernetesProxyConfig that the controller builds as a
// partial bootstrap and merges into the generated bootstrap before the overlays.
type CuratedParameters struct {
	// Sources are the parameters the Gateway's GatewayClass and the Gateway reference,
	// GatewayClass first. A curated field is applied only when one of them sets it. An
	// error about a field's value names the last source that sets it.
	Sources []CuratedParametersSource
	// Merged is the configuration the Helm values come from: the defaults merged with
	// every source. Curated fields are built from it. Each curated field must hold the
	// value of the last source that sets it, not a merge of the sources' values.
	Merged *kgateway.KubernetesProxyConfig
}

// CuratedParametersSource is one resource's parameters.
type CuratedParametersSource struct {
	// Source names the resource. An empty Kind means GatewayParameters.
	Source bootstrapoverlay.Source
	// ProxyConfig is the resource's proxy configuration, in the form of
	// GatewayParameters spec.kube. It is nil when the resource sets none.
	ProxyConfig *kgateway.KubernetesProxyConfig
}

// curatedField is a KubernetesProxyConfig field that the controller builds as a partial
// bootstrap.
type curatedField struct {
	// path is the field's path in the GatewayParameters.
	path string
	// isSet reports whether proxyConfig sets the field to a value that changes the
	// bootstrap. A value that adds nothing, such as false for a field that enables a
	// filter, does not count, so it does not put the Gateway through validation.
	// proxyConfig is the spec.kube of one parameters resource that the Gateway or its
	// GatewayClass references. It is not the merged configuration, so it holds no
	// defaults. It is never nil.
	isSet func(proxyConfig *kgateway.KubernetesProxyConfig) bool
	// build returns the field's partial bootstrap from merged, which is never nil. See
	// bootstrapoverlay.CuratedField.Build for base, a nil result and errors.
	build func(merged *kgateway.KubernetesProxyConfig, base *envoybootstrapv3.Bootstrap) (*envoybootstrapv3.Bootstrap, error)
}

// curatedFieldRegistry lists the curated fields, in the order they are merged.
var curatedFieldRegistry = []curatedField{
	dnsResolverField,
	maxDownstreamConnectionsField,
	readinessProbeProxyProtocolField,
	statsMatcherField,
	logFormatField,
}

// curatedFields returns the fields of registry that sources set, in registry order,
// each built from the result of merged(). merged is called once, and only when a field
// is set.
func curatedFields(
	registry []curatedField,
	sources []CuratedParametersSource,
	merged func() (*kgateway.KubernetesProxyConfig, error),
) ([]bootstrapoverlay.CuratedField, error) {
	// Find the fields the sources set, and the source whose value each one uses.
	var out []bootstrapoverlay.CuratedField
	var fieldDefs []curatedField
	for _, f := range registry {
		var lastSetBy *bootstrapoverlay.Source
		for _, s := range sources {
			if s.ProxyConfig != nil && f.isSet(s.ProxyConfig) {
				lastSetBy = &s.Source
			}
		}
		if lastSetBy == nil {
			continue
		}
		out = append(out, bootstrapoverlay.CuratedField{Field: f.path, Source: *lastSetBy})
		fieldDefs = append(fieldDefs, f)
	}
	if len(out) == 0 {
		return nil, nil
	}

	// Build each field from the merged configuration.
	m, err := merged()
	if err != nil {
		return nil, err
	}
	if m == nil {
		return nil, fmt.Errorf("no merged parameters to build %s from", out[0].Field)
	}
	for i, f := range fieldDefs {
		out[i].Build = func(base *envoybootstrapv3.Bootstrap) (*envoybootstrapv3.Bootstrap, error) {
			return f.build(m, base)
		}
	}
	return out, nil
}

// curatedParametersSources returns the spec.kube of the resolved GatewayParameters,
// GatewayClass first.
func (r *resolvedKgatewayParameters) curatedParametersSources() []CuratedParametersSource {
	var out []CuratedParametersSource
	for _, gwp := range []*kgateway.GatewayParameters{r.gatewayClassGWP, r.gatewayGWP} {
		if gwp == nil {
			continue
		}
		out = append(out, CuratedParametersSource{
			Source:      bootstrapoverlay.Source{Namespace: gwp.Namespace, Name: gwp.Name},
			ProxyConfig: gwp.Spec.Kube,
		})
	}
	return out
}

// bootstrapInputs records what the controller merges into a Gateway's generated
// bootstrap, so status messages and events can name it. Overlays alone are named "the
// bootstrap overlay". When any curated field is set, the inputs are named "the bootstrap
// settings in the Gateway's parameters", without listing them; an error about one field
// names it.
type bootstrapInputs struct {
	// overlay is set when the Gateway has bootstrap overlays.
	overlay bool
	// curated is set when the Gateway has curated fields.
	curated bool
}

// newBootstrapInputs returns the inputs for the given overlays and curated fields.
func newBootstrapInputs(overlays []bootstrapoverlay.Overlay, curated []bootstrapoverlay.CuratedField) bootstrapInputs {
	return bootstrapInputs{overlay: len(overlays) > 0, curated: len(curated) > 0}
}

// controllerDefect wraps err in a message that calls it a kgateway defect.
func (in bootstrapInputs) controllerDefect(err error) error {
	if in.curated {
		return fmt.Errorf("the controller failed to apply the bootstrap settings in the Gateway's parameters; this is a kgateway defect, not a problem with the Gateway's parameters: %w", err)
	}
	return fmt.Errorf("the controller failed to apply the bootstrap overlay; this is a kgateway defect, not a problem with the overlay: %w", err)
}

// hasOverlay reports whether the inputs include bootstrap overlays.
func (in bootstrapInputs) hasOverlay() bool {
	return in.overlay
}
