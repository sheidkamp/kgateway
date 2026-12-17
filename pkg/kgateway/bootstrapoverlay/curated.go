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
	// Source is the resource that sets the field. When several resources set it, Source
	// is the resource whose value is used.
	Source Source
	// Build returns the field's partial bootstrap, or nil when the field's value adds
	// nothing to the bootstrap. base is the generated bootstrap, before any curated field
	// is merged; Build must not modify it. Wrap an error caused by the field's value with
	// InvalidValue. Any other error is reported as a controller defect.
	Build func(base *envoybootstrapv3.Bootstrap) (*envoybootstrapv3.Bootstrap, error)
}

// InvalidCuratedFieldError reports a curated field whose value cannot be applied.
type InvalidCuratedFieldError struct {
	Field string
	// Source is the resource that sets the field.
	Source Source
	Err    error
}

func (e *InvalidCuratedFieldError) Error() string {
	return fmt.Sprintf("%s in %s: %v", e.Field, e.Source, e.Err)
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
// base, the generated bootstrap. When a field's value cannot be applied, it returns an
// error that wraps one *InvalidCuratedFieldError for each such field, with their
// messages separated by "; ". It returns another error when the controller fails to
// build a field.
func ApplyCurated(base *envoybootstrapv3.Bootstrap, fields []CuratedField) (*envoybootstrapv3.Bootstrap, error) {
	// Build every field before merging any, so that the error reports every invalid
	// field.
	partials := make([]*envoybootstrapv3.Bootstrap, 0, len(fields))
	var invalid []any
	for _, f := range fields {
		partial, err := f.Build(base)
		if iv, ok := errors.AsType[*invalidValueError](err); ok {
			invalid = append(invalid, &InvalidCuratedFieldError{Field: f.Field, Source: f.Source, Err: iv.err})
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("failed to build %s: %w", f.Field, err)
		}
		if partial != nil {
			partials = append(partials, partial)
		}
	}

	// Report the invalid fields. The message goes into the condition and events, so
	// the errors are separated by "; ", not by the newline errors.Join uses.
	if len(invalid) > 0 {
		format := strings.TrimSuffix(strings.Repeat("%w; ", len(invalid)), "; ")
		return nil, fmt.Errorf(format, invalid...)
	}

	// Merge the partials in order.
	merged := proto.CloneOf(base)
	for _, p := range partials {
		mergeOverlay(merged, p)
	}
	return merged, nil
}
