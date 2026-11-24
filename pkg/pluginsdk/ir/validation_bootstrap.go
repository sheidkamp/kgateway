package ir

import (
	"slices"

	envoybootstrapv3 "github.com/envoyproxy/go-control-plane/envoy/config/bootstrap/v3"
)

// GatewayValidationInputs holds the parts of a Gateway's current proxy bootstrap, the
// one new pods start with, that change which xDS configuration Envoy accepts. A nil
// *GatewayValidationInputs means the proxy runs with Envoy's defaults and listens
// only on the static reserved ports.
type GatewayValidationInputs struct {
	// Runtime is the validation runtime of the current bootstrap.
	Runtime ValidationRuntime
	// ReservedPorts are the ports the current bootstrap listens on. They are reserved
	// in addition to the static reserved ports.
	ReservedPorts []uint32
}

// ValidationRuntime is the validation runtime of one bootstrap: its static runtime
// layers, which the translator adds to each bootstrap it validates with.
type ValidationRuntime struct {
	// Encoded is the encoded validation runtime; empty when it sets nothing, so Envoy's
	// defaults apply.
	Encoded string
	// Bootstrap is Encoded, parsed.
	// +noKrtEquals derived from Encoded
	Bootstrap *envoybootstrapv3.Bootstrap `json:"-"`
}

// PodValidationInputs is what a proxy pod's validation annotation says about the
// bootstrap the pod started with: the parts that decide which xDS configuration it
// accepts.
type PodValidationInputs struct {
	// Runtime is the encoded validation runtime, compared with ValidationRuntime.Encoded;
	// empty when it sets nothing, so Envoy's defaults apply.
	Runtime string
	// Ports are the ports the bootstrap listens on.
	Ports []uint32
}

// Equals compares the validation runtime and the ports.
func (b *PodValidationInputs) Equals(in *PodValidationInputs) bool {
	if b == nil || in == nil {
		return b == in
	}
	return b.Runtime == in.Runtime && slices.Equal(b.Ports, in.Ports)
}

// GetReservedPorts returns ReservedPorts, or nil when g is nil.
func (g *GatewayValidationInputs) GetReservedPorts() []uint32 {
	if g == nil {
		return nil
	}
	return g.ReservedPorts
}

// GetRuntime returns Runtime, or the zero value, Envoy's defaults, when g is nil.
func (g *GatewayValidationInputs) GetRuntime() ValidationRuntime {
	if g == nil {
		return ValidationRuntime{}
	}
	return g.Runtime
}

// Equals compares the encoded validation runtime and the reserved ports.
func (g *GatewayValidationInputs) Equals(in *GatewayValidationInputs) bool {
	if g == nil || in == nil {
		return g == in
	}
	return g.Runtime.Encoded == in.Runtime.Encoded && slices.Equal(g.ReservedPorts, in.ReservedPorts)
}
