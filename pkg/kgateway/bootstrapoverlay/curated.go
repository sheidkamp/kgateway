package bootstrapoverlay

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	envoybootstrapv3 "github.com/envoyproxy/go-control-plane/envoy/config/bootstrap/v3"
	"google.golang.org/protobuf/encoding/protojson"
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
	// TemplateFields are the envoyinit template fields the field's partial may reference,
	// such as PodName. envoyinit replaces each reference with a value from the proxy pod
	// when the proxy starts. A reference is "{{", optional spaces, ".", the field name,
	// optional spaces and "}}". Any other "{{" is rejected.
	TemplateFields []string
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
	// Build and check every field before merging any, so that the error reports every
	// invalid field.
	partials := make([]*envoybootstrapv3.Bootstrap, 0, len(fields))
	var invalid []error
	for _, f := range fields {
		// Build the field's partial bootstrap.
		partial, err := f.Build(base)
		if iv, ok := errors.AsType[*invalidValueError](err); ok {
			invalid = append(invalid, &InvalidCuratedFieldError{Field: f.Field, Sources: f.Sources, Err: iv.err})
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("failed to build %s: %w", f.Field, err)
		}
		if partial == nil {
			continue
		}

		// Reject "{{" other than references to the field's template fields.
		if err := checkTemplates(partial, f.TemplateFields); err != nil {
			invalid = append(invalid, &InvalidCuratedFieldError{Field: f.Field, Sources: f.Sources, Err: err})
			continue
		}
		partials = append(partials, partial)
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

// checkTemplates rejects a "{{" in partial that does not start a reference to one of
// fields. It reads the partial as JSON, so that it sees every string, including map
// keys.
func checkTemplates(partial *envoybootstrapv3.Bootstrap, fields []string) error {
	// Marshal the partial.
	normalized, err := protojson.Marshal(partial)
	if err != nil {
		return fmt.Errorf("does not marshal as an Envoy Bootstrap: %w", err)
	}

	// Check each "{{".
	if templatesAllowed(string(normalized), fields) {
		return nil
	}
	if len(fields) == 0 {
		return errTemplateDelim
	}
	refs := make([]string, 0, len(fields))
	for _, f := range fields {
		refs = append(refs, "{{."+f+"}}")
	}
	return fmt.Errorf(`contains "{{" other than %s, which the proxy treats as the start of a template when it starts; remove it`,
		joinOr(refs))
}

// templatesAllowed reports whether every "{{" in s starts a reference to one of fields,
// such as "{{.PodName}}" or "{{ .PodName }}". It finds each "{{" as envoyinit's
// text/template does: the leftmost one, then the next one after the end of that
// reference. So "{{{.PodName}}" is rejected, because text/template reads its first
// "{{" as the start of an action "{.PodName", which fails to parse.
func templatesAllowed(s string, fields []string) bool {
	// Match a reference at the start of the rest of s. Only spaces are allowed around
	// the field: s is JSON, where a tab or a newline is escaped.
	var ref *regexp.Regexp
	if len(fields) > 0 {
		quoted := make([]string, 0, len(fields))
		for _, f := range fields {
			quoted = append(quoted, regexp.QuoteMeta(f))
		}
		ref = regexp.MustCompile(`^\{\{ *\.(?:` + strings.Join(quoted, "|") + `) *\}\}`)
	}

	for {
		// Find the next "{{".
		i := strings.Index(s, templateDelim)
		if i < 0 {
			return true
		}
		s = s[i:]

		// Skip past the reference it starts, or reject it.
		if ref == nil {
			return false
		}
		m := ref.FindString(s)
		if m == "" {
			return false
		}
		s = s[len(m):]
	}
}

// joinOr returns items as "a", "a or b", or "a, b or c".
func joinOr(items []string) string {
	if len(items) <= 1 {
		return strings.Join(items, "")
	}
	return strings.Join(items[:len(items)-1], ", ") + " or " + items[len(items)-1]
}
