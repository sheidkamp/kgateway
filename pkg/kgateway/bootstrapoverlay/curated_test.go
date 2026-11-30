package bootstrapoverlay

import (
	"errors"
	"testing"

	envoybootstrapv3 "github.com/envoyproxy/go-control-plane/envoy/config/bootstrap/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// curatedField returns a field whose partial is the given YAML, set by sources.
func curatedField(t *testing.T, field, partialYAML string, sources ...Source) CuratedField {
	t.Helper()
	partial := parseYAMLBootstrap(t, partialYAML)
	return CuratedField{
		Field:   field,
		Sources: sources,
		Build: func(*envoybootstrapv3.Bootstrap) (*envoybootstrapv3.Bootstrap, error) {
			return proto.CloneOf(partial), nil
		},
	}
}

// failingField returns a field whose Build fails with err.
func failingField(field string, err error, sources ...Source) CuratedField {
	return CuratedField{
		Field:   field,
		Sources: sources,
		Build: func(*envoybootstrapv3.Bootstrap) (*envoybootstrapv3.Bootstrap, error) {
			return nil, err
		},
	}
}

func TestApplyCuratedMerges(t *testing.T) {
	// Merge two fields onto the generated base.
	base := parseBase(t)
	baseBefore := proto.CloneOf(base)
	merged, err := ApplyCurated(base, []CuratedField{
		curatedField(t, "first", `{stats_flush_interval: 10s, stats_config: {use_all_default_tags: true}}`, gwParams),
		curatedField(t, "second", `{stats_flush_interval: 20s}`, gwParams),
	})
	require.NoError(t, err)

	// A later field wins a conflict, and the merge keeps what the fields leave unset.
	assert.Equal(t, int64(20), merged.GetStatsFlushInterval().GetSeconds(), "the later field should win")
	assert.True(t, merged.GetStatsConfig().GetUseAllDefaultTags().GetValue(), "the earlier field's other values should be kept")
	assert.Equal(t, []string{"cluster."}, prefixes(merged.GetStatsConfig().GetStatsMatcher().GetInclusionList().GetPatterns()),
		"the base's stats matcher should be kept")

	// The base is not modified.
	assert.True(t, proto.Equal(baseBefore, base), "ApplyCurated should not modify the base")
}

func TestApplyCuratedBuildsFromBase(t *testing.T) {
	// Record the base each field's Build is given.
	base := parseBase(t)
	var seen []*envoybootstrapv3.Bootstrap
	record := func(field, partialYAML string) CuratedField {
		f := curatedField(t, field, partialYAML)
		build := f.Build
		f.Build = func(b *envoybootstrapv3.Bootstrap) (*envoybootstrapv3.Bootstrap, error) {
			seen = append(seen, proto.CloneOf(b))
			return build(b)
		}
		return f
	}
	_, err := ApplyCurated(base, []CuratedField{
		record("first", `{stats_flush_interval: 10s}`),
		record("second", `{stats_flush_interval: 20s}`),
	})
	require.NoError(t, err)

	// Each field gets the generated base, not the result of the fields before it.
	require.Len(t, seen, 2)
	for i, b := range seen {
		assert.True(t, proto.Equal(base, b), "field %d should be built from the generated base", i)
	}
}

func TestApplyCuratedNilPartial(t *testing.T) {
	// A field whose value adds nothing returns no partial.
	base := parseBase(t)
	merged, err := ApplyCurated(base, []CuratedField{{
		Field: "nothing",
		Build: func(*envoybootstrapv3.Bootstrap) (*envoybootstrapv3.Bootstrap, error) { return nil, nil },
	}})
	require.NoError(t, err)
	assert.True(t, proto.Equal(base, merged), "a field with no partial should leave the base as it is")
}

func TestApplyCuratedInvalidValue(t *testing.T) {
	// Apply two fields whose values are invalid and one that is valid.
	_, err := ApplyCurated(parseBase(t), []CuratedField{
		failingField("first", InvalidValue(errors.New("must be an object")), gcParams, gwParams),
		curatedField(t, "valid", `{stats_flush_interval: 10s}`, gwParams),
		failingField("second", InvalidValue(errors.New("is too long")), gwParams),
	})

	// The error reports each invalid field, naming it and the GatewayParameters that set it.
	joined, ok := err.(interface{ Unwrap() []error })
	require.True(t, ok, "expected joined errors, got %v", err)
	var fieldErrs []*InvalidCuratedFieldError
	for _, e := range joined.Unwrap() {
		fieldErr, ok := errors.AsType[*InvalidCuratedFieldError](e)
		require.True(t, ok, "expected an *InvalidCuratedFieldError, got %v", e)
		fieldErrs = append(fieldErrs, fieldErr)
	}
	require.Len(t, fieldErrs, 2)
	assert.EqualError(t, fieldErrs[0],
		"first in GatewayParameters kgateway-system/class-params and GatewayParameters default/gw-params: must be an object")
	assert.EqualError(t, fieldErrs[1], "second in GatewayParameters default/gw-params: is too long")
}

func TestApplyCuratedControllerError(t *testing.T) {
	// A Build error that is not marked as the value's is a controller defect.
	_, err := ApplyCurated(parseBase(t), []CuratedField{
		failingField("broken", errors.New("the generated bootstrap has no readiness_listener"), gwParams),
	})
	require.EqualError(t, err, "failed to build broken: the generated bootstrap has no readiness_listener")
	_, isFieldErr := errors.AsType[*InvalidCuratedFieldError](err)
	assert.False(t, isFieldErr, "a controller defect should not be reported as an invalid field")
}

func TestApplyCuratedTemplates(t *testing.T) {
	allowed := []string{"PodName", "PodNamespace"}
	tests := []struct {
		name    string
		partial string
		allowed []string
		wantErr string
	}{
		{
			name:    "a field with no template fields rejects any template",
			partial: `{node: {metadata: {pod: "{{.PodName}}"}}}`,
			wantErr: `field in GatewayParameters default/gw-params: contains "{{", which the proxy treats as the start of a template when it starts; remove it`,
		},
		{
			name:    "references to the template fields pass, in values and in keys",
			partial: `{node: {metadata: {"{{.PodNamespace}}": "pod {{ .PodName }} in {{.PodNamespace}}"}}}`,
			allowed: allowed,
		},
		{
			name:    "any other template is rejected",
			partial: `{node: {metadata: {pod: "{{.PodName}} {{.NodeName}}"}}}`,
			allowed: allowed,
			wantErr: `field in GatewayParameters default/gw-params: contains "{{" other than {{.PodName}} or {{.PodNamespace}}, which the proxy treats as the start of a template when it starts; remove it`,
		},
		{
			name:    "a template hidden by a JSON escape is rejected",
			partial: `{"node": {"metadata": {"pod": "\u007b\u007b.NodeName}}"}}}`,
			allowed: allowed,
			wantErr: `contains "{{" other than`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Apply the field.
			f := curatedField(t, "field", tc.partial, gwParams)
			f.TemplateFields = tc.allowed
			merged, err := ApplyCurated(parseBase(t), []CuratedField{f})

			// Check the outcome.
			if tc.wantErr == "" {
				require.NoError(t, err)
				assert.NotNil(t, merged)
				return
			}
			_, isFieldErr := errors.AsType[*InvalidCuratedFieldError](err)
			assert.True(t, isFieldErr, "expected an *InvalidCuratedFieldError, got %v", err)
			assert.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestTemplatesAllowed(t *testing.T) {
	allowed := []string{"PodName", "PodNamespace"}
	tests := []struct {
		s    string
		want bool
	}{
		{s: "", want: true},
		{s: "no template", want: true},
		{s: "{ single brace } and }}", want: true},
		{s: "{{.PodName}}", want: true},
		{s: "a {{.PodName}}/{{.PodNamespace}} b", want: true},
		{s: "{{.PodName}}{{.PodName}}", want: true},
		{s: "{a{{.PodName}}", want: true},
		{s: "{{.PodName}}}", want: true},
		{s: "{{.PodName}}{", want: true},
		{s: "{{ .PodName }}", want: true},
		{s: "{{  .PodNamespace}} and {{.PodName  }}", want: true},

		// text/template starts an action at the leftmost "{{", so a brace before a
		// reference makes the action "{.PodName", which fails to parse.
		{s: "{{{.PodName}}", want: false},
		{s: "{{.NodeName}}", want: false},
		{s: "{{. PodName}}", want: false},
		{s: "{{\\t.PodName}}", want: false},
		{s: "{{ .PodName -}}", want: false},
		{s: "{{.PodName | printf \"%s\"}}", want: false},
		{s: "{{.PodNameX}}", want: false},
		{s: "{{.PodName", want: false},
		{s: "{{.PodName}} {{", want: false},
		{s: "{{- .PodName}}", want: false},
		{s: `{{index .PodAnnotations "a"}}`, want: false},
	}
	for _, tc := range tests {
		assert.Equal(t, tc.want, templatesAllowed(tc.s, allowed), "templatesAllowed(%q)", tc.s)
	}

	// With nothing allowed, any "{{" is rejected.
	assert.False(t, templatesAllowed("{{.PodName}}", nil))
	assert.True(t, templatesAllowed("{ }", nil))
}
