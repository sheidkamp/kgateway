package krtcollections

import (
	"cmp"
	"fmt"
	"slices"

	envoycorev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	"istio.io/istio/pkg/kube/krt"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/kgateway-dev/kgateway/v2/pkg/kgateway/bootstrapoverlay"
	"github.com/kgateway-dev/kgateway/v2/pkg/kgateway/validate"
	"github.com/kgateway-dev/kgateway/v2/pkg/kgateway/wellknown"
	"github.com/kgateway-dev/kgateway/v2/pkg/pluginsdk/ir"
	"github.com/kgateway-dev/kgateway/v2/pkg/pluginsdk/krtutil"
	krtpkg "github.com/kgateway-dev/kgateway/v2/pkg/utils/krtutil"
)

// GatewayValidation holds the inputs that the translator validates a Gateway's
// configuration with. They are read from the ValidationKey of the Gateway's
// generated bootstrap ConfigMap. They describe the bootstrap that new proxy pods
// start with.
type GatewayValidation struct {
	Gateway types.NamespacedName
	// Inputs is nil when the Gateway's bootstrap uses Envoy's defaults and listens
	// only on the default reserved ports.
	Inputs *ir.GatewayValidationInputs
}

func (g GatewayValidation) ResourceName() string {
	return g.Gateway.String()
}

// Equals compares the validation inputs, not the ConfigMap they are read from. A
// change to another key of the ConfigMap then does not update the collections that
// depend on this one.
func (g GatewayValidation) Equals(in GatewayValidation) bool {
	return g.Gateway == in.Gateway && g.Inputs.Equals(in.Inputs)
}

// newGatewayValidation builds each Gateway's validation inputs from
// the ValidationKey of the generated bootstrap ConfigMap the Gateway owns.
func newGatewayValidation(
	gateways krt.Collection[gatewaySpec],
	configMaps krt.Collection[*corev1.ConfigMap],
	krtOpts krtutil.KrtOptions,
) krt.Collection[GatewayValidation] {
	// Index the ConfigMaps that hold validation inputs by the Gateway that owns them.
	configMapsByGateway := krtpkg.UnnamedIndex(configMaps, func(cm *corev1.ConfigMap) []types.NamespacedName {
		if _, ok := cm.Data[bootstrapoverlay.ValidationKey]; !ok {
			return nil
		}
		var out []types.NamespacedName
		for _, ref := range cm.OwnerReferences {
			gv, err := schema.ParseGroupVersion(ref.APIVersion)
			if err == nil && gv.Group == wellknown.GatewayGroup && ref.Kind == wellknown.GatewayKind {
				out = append(out, types.NamespacedName{Namespace: cm.Namespace, Name: ref.Name})
			}
		}
		return out
	})

	return krt.NewCollection(gateways, func(kctx krt.HandlerContext, spec gatewaySpec) *GatewayValidation {
		gw := types.NamespacedName{Namespace: spec.gw.Namespace, Name: spec.gw.Name}
		configMaps := krt.Fetch(kctx, configMaps, krt.FilterIndex(configMapsByGateway, gw))
		return &GatewayValidation{Gateway: gw, Inputs: currentValidationInputs(gw, configMaps)}
	}, krtOpts.ToOptions("GatewayValidation")...)
}

// currentValidationInputs returns the validation inputs in the ValidationKey of the
// Gateway's generated bootstrap ConfigMap. It returns nil when no ConfigMap has the
// key, when the key does not decode, or when the inputs set nothing. Envoy's
// defaults and the default reserved ports then apply.
func currentValidationInputs(gw types.NamespacedName, configMaps []*corev1.ConfigMap) *ir.GatewayValidationInputs {
	if len(configMaps) == 0 {
		return nil
	}

	// The deployer writes one generated ConfigMap per Gateway. If another ConfigMap
	// that the Gateway owns also has the key, use the first one by name.
	cm := slices.MinFunc(configMaps, func(a, b *corev1.ConfigMap) int { return cmp.Compare(a.Name, b.Name) })
	inputs, err := bootstrapoverlay.DecodeValidationInputs(cm.Data[bootstrapoverlay.ValidationKey])
	if err != nil {
		logger.Error("ignoring the bootstrap validation inputs; validating the Gateway's routes with Envoy's defaults",
			"gateway", gw, "configmap", cm.Name, "error", err)
		return nil
	}

	// Runtime layers that do not parse are replaced with Envoy's defaults. The
	// ports still apply.
	runtime, err := parseRuntimeLayers(string(inputs.RuntimeLayers))
	if err != nil {
		logger.Error("ignoring bootstrap runtime layers that do not parse; validating with Envoy's defaults in its place",
			"gateway", gw, "configmap", cm.Name, "error", err)
	}
	if runtime.Encoded == "" && len(inputs.ReservedPorts) == 0 {
		return nil
	}
	return &ir.GatewayValidationInputs{RuntimeLayers: runtime, ReservedPorts: inputs.ReservedPorts}
}

// podValidationInputsFromNode returns the validation inputs that a proxy reports in
// its node metadata (see bootstrapoverlay.NodeValidationKey):
//   - A proxy that reports none, such as one without bootstrap overlays, has Envoy's
//     defaults and listens on the default reserved ports.
//   - A summary that does not decode is treated the same way.
func podValidationInputsFromNode(node *envoycorev3.Node) *ir.PodValidationInputs {
	nv, ok, err := bootstrapoverlay.GetNodeValidation(node)
	if err != nil {
		logger.Error("ignoring a proxy's bootstrap validation summary; comparing the proxy as Envoy's defaults", "node", node.GetId(), "error", err)
		return defaultPodValidationInputs()
	}
	if !ok {
		return defaultPodValidationInputs()
	}
	return &ir.PodValidationInputs{RuntimeLayersDigest: nv.RuntimeLayersDigest, Ports: nv.ReservedPorts}
}

// defaultPodValidationInputs returns the validation inputs of a proxy that reports
// none. Such a proxy uses Envoy's defaults and listens on the default reserved ports.
func defaultPodValidationInputs() *ir.PodValidationInputs {
	return &ir.PodValidationInputs{Ports: validate.DefaultReservedPorts()}
}

// parseRuntimeLayers normalizes and parses encoded runtime layers. If they do
// not parse, parseRuntimeLayers returns empty runtime layers, which mean Envoy's
// defaults, and the parse error.
func parseRuntimeLayers(runtime string) (ir.RuntimeLayers, error) {
	// Runtime layers that set nothing need no parsing.
	runtime = bootstrapoverlay.NormalizeRuntimeLayers(runtime)
	if runtime == "" {
		return ir.RuntimeLayers{}, nil
	}

	// Parse it.
	bs, err := bootstrapoverlay.ParseRuntimeLayers(runtime)
	if err != nil {
		return ir.RuntimeLayers{}, fmt.Errorf("parsing the runtime layers: %w", err)
	}
	return ir.RuntimeLayers{Encoded: runtime, Bootstrap: bs}, nil
}
