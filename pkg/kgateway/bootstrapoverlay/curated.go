package bootstrapoverlay

import (
	"errors"
	"fmt"
	"strings"

	envoybootstrapv3 "github.com/envoyproxy/go-control-plane/envoy/config/bootstrap/v3"
	"google.golang.org/protobuf/proto"
)

// CuratedField is a GatewayParameters field that the controller builds as a partial
// bootstrap and merges into the generated bootstrap before the overlays.
type CuratedField struct {
	// Field is the field's path in the GatewayParameters, such as
	// spec.kube.envoyContainer.bootstrap.logFormat.
	Field string
	// Sources are the resources that set the field, GatewayClass first.
	Sources []Source
	// Build returns the field's partial bootstrap, or nil when the field's value adds
	// nothing to the bootstrap. base is the generated bootstrap, before any curated field
	// is merged; Build must not modify it. Wrap an error caused by the field's value with
	// InvalidValue. Any other error is reported as a controller defect.
	Build func(base *envoybootstrapv3.Bootstrap) (*envoybootstrapv3.Bootstrap, error)
}

// InvalidCuratedFieldError reports a curated field whose value cannot be applied.
type InvalidCuratedFieldError struct {
	Field   string
	Sources []Source
	Err     error
}

func (e *InvalidCuratedFieldError) Error() string {
	sources := make([]string, 0, len(e.Sources))
	for _, s := range e.Sources {
		sources = append(sources, s.String())
	}
	return fmt.Sprintf("%s in %s: %v", e.Field, strings.Join(sources, " and "), e.Err)
}

func (e *InvalidCuratedFieldError) Unwrap() error {
	return e.Err
}

// invalidValueError marks an error from CuratedField.Build that the field's value causes.
type invalidValueError struct {
	err error
}

func (e *invalidValueError) Error() string {
	return e.err.Error()
}

func (e *invalidValueError) Unwrap() error {
	return e.err
}

// InvalidValue marks err, returned by CuratedField.Build, as caused by the field's
// value, so ApplyCurated reports it as an *InvalidCuratedFieldError.
func InvalidValue(err error) error {
	return &invalidValueError{err: err}
}

// ApplyCurated merges the partial bootstrap of each field, in order, onto a copy of
// base, the generated bootstrap. It returns an errors.Join of one
// *InvalidCuratedFieldError for each field whose value cannot be applied, or another
// error when the controller fails to build a field.
func ApplyCurated(base *envoybootstrapv3.Bootstrap, fields []CuratedField) (*envoybootstrapv3.Bootstrap, error) {
	// Build every field before merging any, so that the error reports every invalid
	// field.
	partials := make([]*envoybootstrapv3.Bootstrap, 0, len(fields))
	var invalid []error
	for _, f := range fields {
		partial, err := f.Build(base)
		if iv, ok := errors.AsType[*invalidValueError](err); ok {
			invalid = append(invalid, &InvalidCuratedFieldError{Field: f.Field, Sources: f.Sources, Err: iv.err})
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("failed to build %s: %w", f.Field, err)
		}
		if partial != nil {
			partials = append(partials, partial)
		}
	}
	if len(invalid) > 0 {
		return nil, errors.Join(invalid...)
	}

	// Merge the partials in order.
	merged := proto.CloneOf(base)
	for _, p := range partials {
		mergeOverlay(merged, p)
	}
	return merged, nil
}
