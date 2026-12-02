package deployer

import (
	"fmt"
	"slices"
	"strings"

	envoybootstrapv3 "github.com/envoyproxy/go-control-plane/envoy/config/bootstrap/v3"

	"github.com/kgateway-dev/kgateway/v2/api/v1alpha1/kgateway"
	"github.com/kgateway-dev/kgateway/v2/pkg/kgateway/bootstrapoverlay"
)

// CuratedParameters are the parameters a Gateway's curated fields are built from. Each
// curated field is a field of KubernetesProxyConfig that the controller builds as a
// partial bootstrap and merges into the generated bootstrap before the overlays.
type CuratedParameters struct {
	// Sources are the parameters the Gateway's GatewayClass and the Gateway reference,
	// GatewayClass first. A curated field is applied only when one of them sets it.
	Sources []CuratedParametersSource
	// Merged is the configuration the Helm values come from: the defaults and every
	// source, merged. Each curated field that a source sets is built from it.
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
	// isSet reports whether proxyConfig sets the field. proxyConfig is the spec.kube
	// of one parameters resource that the Gateway or its GatewayClass references. It
	// is not the merged configuration, so it holds no defaults. It is never nil.
	isSet func(proxyConfig *kgateway.KubernetesProxyConfig) bool
	// build returns the field's partial bootstrap from merged, which is never nil. See
	// bootstrapoverlay.CuratedField.Build for base, a nil result and errors.
	build func(merged *kgateway.KubernetesProxyConfig, base *envoybootstrapv3.Bootstrap) (*envoybootstrapv3.Bootstrap, error)
	// templateFields are the envoyinit template fields the field's value may reference;
	// see bootstrapoverlay.CuratedField.TemplateFields.
	templateFields []string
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
// each built from the configuration merged returns. merged is called once, and only
// when a field is set.
func curatedFields(
	registry []curatedField,
	sources []CuratedParametersSource,
	merged func() (*kgateway.KubernetesProxyConfig, error),
) ([]bootstrapoverlay.CuratedField, error) {
	// Find the fields the sources set, and the sources that set each. A resource
	// referenced by both the GatewayClass and the Gateway is named once.
	var out []bootstrapoverlay.CuratedField
	var fieldDefs []curatedField
	for _, f := range registry {
		var setBy []bootstrapoverlay.Source
		for _, s := range sources {
			if s.ProxyConfig == nil || !f.isSet(s.ProxyConfig) || slices.Contains(setBy, s.Source) {
				continue
			}
			setBy = append(setBy, s.Source)
		}
		if len(setBy) == 0 {
			continue
		}
		out = append(out, bootstrapoverlay.CuratedField{Field: f.path, Sources: setBy, TemplateFields: f.templateFields})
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

// bootstrapInputs names what the controller merges into a Gateway's generated bootstrap,
// for status messages and events. Overlays alone are named "the bootstrap overlay". When
// any curated field is set, the inputs are named "the bootstrap settings in the Gateway's
// parameters", without listing them; an error about one field names it. The zero value
// names the bootstrap overlays.
type bootstrapInputs struct {
	// overlay is set when the Gateway has bootstrap overlays. When curated is false, the
	// inputs are the overlays even if overlay is false.
	overlay bool
	// curated is set when the Gateway has curated fields.
	curated bool
}

// newBootstrapInputs returns the inputs for the given overlays and curated fields.
func newBootstrapInputs(overlays []bootstrapoverlay.Overlay, curated []bootstrapoverlay.CuratedField) bootstrapInputs {
	return bootstrapInputs{overlay: len(overlays) > 0, curated: len(curated) > 0}
}

// String names the inputs, starting with "the".
func (in bootstrapInputs) String() string {
	if in.curated {
		return "the bootstrap settings in the Gateway's parameters"
	}
	return "the bootstrap overlay"
}

// title is String with its first letter in upper case, to start a sentence.
func (in bootstrapInputs) title() string {
	s := in.String()
	return strings.ToUpper(s[:1]) + s[1:]
}

// again names the inputs in a sentence that has already named them.
func (in bootstrapInputs) again() string {
	if in.curated {
		return "those settings"
	}
	return "the overlay"
}

// controllerDefect returns err as a failure of the controller's own processing, which
// no change to the inputs fixes.
func (in bootstrapInputs) controllerDefect(err error) error {
	notAt := "the overlay"
	if in.curated {
		notAt = "the Gateway's parameters"
	}
	return fmt.Errorf("the controller failed to apply %s; this is a kgateway defect, not a problem with %s: %w", in, notAt, err)
}

// overlaysOnly reports whether the inputs are only bootstrap overlays.
func (in bootstrapInputs) overlaysOnly() bool {
	return !in.curated
}

// hasOverlay reports whether the inputs include bootstrap overlays.
func (in bootstrapInputs) hasOverlay() bool {
	return in.overlay || !in.curated
}

// verb returns singular for the overlays alone, and plural for the settings.
func (in bootstrapInputs) verb(singular, plural string) string {
	if in.curated {
		return plural
	}
	return singular
}
