package bootstrapoverlay

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"

	envoybootstrapv3 "github.com/envoyproxy/go-control-plane/envoy/config/bootstrap/v3"
	"google.golang.org/protobuf/encoding/protojson"
)

const (
	// ValidationKey is the key in a Gateway's generated bootstrap ConfigMap that holds
	// the translator's validation inputs for the Gateway's xDS: the validation runtime of
	// its current bootstrap and the ports that bootstrap listens on. Envoy does not read it.
	ValidationKey = "xds_validation.json"
	// ValidationAnnotation is the pod-template annotation that holds the validation
	// inputs of the bootstrap the pod starts with: its validation runtime and the ports
	// it listens on, encoded as ValidationInputs. When the proxy connects, its first xDS
	// snapshot is held until the Gateway's configuration was validated with those ports
	// reserved and, under strict validation, with that validation runtime.
	ValidationAnnotation = "kgateway.dev/xds-validation-bootstrap"
	// ChecksumAnnotation is the pod-template annotation that holds the hex SHA-256 of
	// the bootstrap the pod starts with, so that a bootstrap change rolls the pods. For
	// a Gateway with bootstrap overlays it also names the ConfigMap key the pod reads,
	// envoy-<checksum>.yaml.
	ChecksumAnnotation = "kgateway.dev/checksum-config"
	// MaxValidationRuntimeSize is the largest encoded validation runtime the deployer
	// writes. It keeps the pod annotation well under the 256 KiB limit on all of a
	// pod's annotations.
	MaxValidationRuntimeSize = 64 * 1024
	// EmptyValidationRuntime is the encoded validation runtime of a bootstrap without
	// static runtime layers. Validating with it is the same as validating with Envoy's defaults.
	EmptyValidationRuntime = "{}"
)

// ValidationInputs is the content of the ValidationKey and of the ValidationAnnotation.
type ValidationInputs struct {
	// Runtime is the validation runtime, as EncodeValidationRuntime writes it.
	Runtime json.RawMessage `json:"runtime"`
	// ReservedPorts are the ports the bootstrap listens on, sorted. They are reserved
	// for the Gateway in addition to the static reserved ports.
	ReservedPorts []uint32 `json:"reservedPorts"`
}

// ValidationRuntime returns the fields of bs that change which xDS configuration Envoy
// accepts and that Envoy can load in the controller: the static runtime layers, which
// set limits such as re2.max_program_size.error_level. The admin layer is left out: it
// starts empty and holds only values set on a running proxy with /runtime_modify.
// Overlays can add only static layers. default_regex_engine is left
// out because its only engine, GoogleRE2, has no settings, so it accepts what Envoy's
// default engine accepts; TestGoogleRE2HasNoFields fails when GoogleRE2 gains a
// field. Add a field here only with a test that shows it changes
// what Envoy accepts, as TestGatewayValidatorWithEnvoy in
// pkg/kgateway/translator/irtranslator does for runtime layers.
func ValidationRuntime(bs *envoybootstrapv3.Bootstrap) *envoybootstrapv3.Bootstrap {
	// Keep each static layer, in order, since a later layer overrides an earlier one.
	out := &envoybootstrapv3.Bootstrap{}
	for _, l := range bs.GetLayeredRuntime().GetLayers() {
		if l.GetStaticLayer() == nil {
			continue
		}
		if out.LayeredRuntime == nil {
			out.LayeredRuntime = &envoybootstrapv3.LayeredRuntime{}
		}
		out.LayeredRuntime.Layers = append(out.LayeredRuntime.Layers, l)
	}
	return out
}

// EncodeValidationRuntime encodes runtime, as ValidationRuntime returns it, as compact
// proto JSON with snake_case field names and sorted keys. Equal validation runtimes
// always encode to the same string, so the translator can compare them as strings.
func EncodeValidationRuntime(runtime *envoybootstrapv3.Bootstrap) (string, error) {
	// protojson varies its whitespace between builds on purpose, so decode its output
	// and encode it again with encoding/json, which sorts keys and writes no
	// whitespace. UseNumber keeps each number as protojson wrote it.
	jsn, err := outputMarshaler.Marshal(runtime)
	if err != nil {
		return "", err
	}
	dec := json.NewDecoder(bytes.NewReader(jsn))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return "", err
	}
	out, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// ParseValidationRuntime parses a validation runtime that EncodeValidationRuntime wrote.
func ParseValidationRuntime(s string) (*envoybootstrapv3.Bootstrap, error) {
	bs := &envoybootstrapv3.Bootstrap{}
	if err := protojson.Unmarshal([]byte(s), bs); err != nil {
		return nil, err
	}
	return bs, nil
}

// EncodeValidationInputs encodes the content of the ValidationKey and of the
// ValidationAnnotation: runtime, as EncodeValidationRuntime wrote it, and the reserved
// ports.
func EncodeValidationInputs(runtime string, reservedPorts []uint32) (string, error) {
	ports := slices.Sorted(slices.Values(reservedPorts))
	out, err := json.Marshal(ValidationInputs{
		Runtime:       json.RawMessage(runtime),
		ReservedPorts: slices.Compact(ports),
	})
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// DecodeValidationInputs decodes the content of the ValidationKey or the
// ValidationAnnotation.
func DecodeValidationInputs(s string) (ValidationInputs, error) {
	var out ValidationInputs
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return ValidationInputs{}, fmt.Errorf("the bootstrap validation inputs do not decode: %w", err)
	}
	return out, nil
}
