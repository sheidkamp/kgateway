package utils

import (
	envoymatcherv3 "github.com/envoyproxy/go-control-plane/envoy/type/matcher/v3"

	"github.com/kgateway-dev/kgateway/v2/api/v1alpha1/shared"
)

// ToEnvoyStringMatcher converts m to Envoy's StringMatcher. Each value is used as
// written. It returns nil when m sets no match type, which the CRD does not allow.
func ToEnvoyStringMatcher(m shared.StringMatcher) *envoymatcherv3.StringMatcher {
	matcher := &envoymatcherv3.StringMatcher{}
	if m.IgnoreCase != nil {
		matcher.IgnoreCase = *m.IgnoreCase
	}

	switch {
	case m.Exact != nil:
		matcher.MatchPattern = &envoymatcherv3.StringMatcher_Exact{Exact: *m.Exact}
	case m.Prefix != nil:
		matcher.MatchPattern = &envoymatcherv3.StringMatcher_Prefix{Prefix: *m.Prefix}
	case m.Suffix != nil:
		matcher.MatchPattern = &envoymatcherv3.StringMatcher_Suffix{Suffix: *m.Suffix}
	case m.Contains != nil:
		matcher.MatchPattern = &envoymatcherv3.StringMatcher_Contains{Contains: *m.Contains}
	case m.SafeRegex != nil:
		matcher.MatchPattern = &envoymatcherv3.StringMatcher_SafeRegex{
			SafeRegex: &envoymatcherv3.RegexMatcher{Regex: *m.SafeRegex},
		}
	default:
		return nil
	}
	return matcher
}
