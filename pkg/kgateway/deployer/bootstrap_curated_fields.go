package deployer

import (
	"errors"
	"fmt"

	envoybootstrapv3 "github.com/envoyproxy/go-control-plane/envoy/config/bootstrap/v3"
	envoycorev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	envoylistenerv3 "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	envoymetricsv3 "github.com/envoyproxy/go-control-plane/envoy/config/metrics/v3"
	envoyoverloadv3 "github.com/envoyproxy/go-control-plane/envoy/config/overload/v3"
	envoyproxyprotocolv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/listener/proxy_protocol/v3"
	envoycaresv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/network/dns_resolver/cares/v3"
	envoydownstreamconnsv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/resource_monitors/downstream_connections/v3"
	envoymatcherv3 "github.com/envoyproxy/go-control-plane/envoy/type/matcher/v3"
	"github.com/envoyproxy/go-control-plane/pkg/wellknown"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/wrapperspb"
	"k8s.io/utils/ptr"

	"github.com/kgateway-dev/kgateway/v2/api/v1alpha1/kgateway"
	"github.com/kgateway-dev/kgateway/v2/api/v1alpha1/shared"
	"github.com/kgateway-dev/kgateway/v2/pkg/kgateway/bootstrapoverlay"
	"github.com/kgateway-dev/kgateway/v2/pkg/kgateway/utils"
)

// caresDnsResolverName is the name of Envoy's c-ares DNS resolver extension.
const caresDnsResolverName = "envoy.network.dns_resolver.cares"

// dnsResolverField builds bootstrap.dnsResolver.udpMaxQueries as the bootstrap's
// typed_dns_resolver_config. The Helm template renders c-ares with udp_max_queries 100;
// this partial replaces it whole. A dnsResolver without udpMaxQueries keeps the
// template's resolver.
var dnsResolverField = curatedField{
	path: "spec.kube.envoyContainer.bootstrap.dnsResolver",
	isSet: func(kube *kgateway.KubernetesProxyConfig) bool {
		return kube.GetEnvoyContainer().GetBootstrap().GetDnsResolver().GetUdpMaxQueries() != nil
	},
	build: buildDnsResolver,
}

// buildDnsResolver returns a partial bootstrap with the c-ares DNS resolver.
// udp_max_queries is set when udpMaxQueries is above 0; 0 sets no limit. It returns
// nil when merged has no udpMaxQueries.
func buildDnsResolver(merged *kgateway.KubernetesProxyConfig, _ *envoybootstrapv3.Bootstrap) (*envoybootstrapv3.Bootstrap, error) {
	// Build the resolver config.
	q := merged.GetEnvoyContainer().GetBootstrap().GetDnsResolver().GetUdpMaxQueries()
	if q == nil {
		return nil, nil
	}
	cares := &envoycaresv3.CaresDnsResolverConfig{}
	if *q > 0 {
		cares.UdpMaxQueries = wrapperspb.UInt32(uint32(*q)) // nolint:gosec // G115: the CRD sets a minimum of 0
	}
	typed, err := utils.MessageToAny(cares)
	if err != nil {
		return nil, err
	}

	// Set it as the bootstrap's DNS resolver.
	return &envoybootstrapv3.Bootstrap{
		TypedDnsResolverConfig: &envoycorev3.TypedExtensionConfig{
			Name:        caresDnsResolverName,
			TypedConfig: typed,
		},
	}, nil
}

// downstreamConnectionsMonitorName is the name of Envoy's resource monitor for active
// downstream connections.
const downstreamConnectionsMonitorName = "envoy.resource_monitors.global_downstream_max_connections"

// maxDownstreamConnectionsField builds bootstrap.maxDownstreamConnections as an overload
// manager resource monitor.
var maxDownstreamConnectionsField = curatedField{
	path: "spec.kube.envoyContainer.bootstrap.maxDownstreamConnections",
	isSet: func(kube *kgateway.KubernetesProxyConfig) bool {
		return kube.GetEnvoyContainer().GetBootstrap().GetMaxDownstreamConnections() != nil
	},
	build: buildMaxDownstreamConnections,
}

// buildMaxDownstreamConnections returns a partial bootstrap with the downstream
// connections resource monitor, which limits active downstream connections across all
// listeners. It returns nil when merged has no limit.
func buildMaxDownstreamConnections(merged *kgateway.KubernetesProxyConfig, _ *envoybootstrapv3.Bootstrap) (*envoybootstrapv3.Bootstrap, error) {
	// Build the monitor config.
	limit := merged.GetEnvoyContainer().GetBootstrap().GetMaxDownstreamConnections()
	if limit == nil {
		return nil, nil
	}
	typed, err := utils.MessageToAny(&envoydownstreamconnsv3.DownstreamConnectionsConfig{
		MaxActiveDownstreamConnections: *limit,
	})
	if err != nil {
		return nil, err
	}

	// Add it to the overload manager.
	return &envoybootstrapv3.Bootstrap{
		OverloadManager: &envoyoverloadv3.OverloadManager{
			ResourceMonitors: []*envoyoverloadv3.ResourceMonitor{{
				Name:       downstreamConnectionsMonitorName,
				ConfigType: &envoyoverloadv3.ResourceMonitor_TypedConfig{TypedConfig: typed},
			}},
		},
	}, nil
}

// readinessListenerName is the name of the generated bootstrap's listener for the
// readiness probe.
const readinessListenerName = "readiness_listener"

// readinessProbeProxyProtocolField builds bootstrap.enableReadinessProbeProxyProtocol as
// the PROXY protocol listener filter on the readiness listener.
var readinessProbeProxyProtocolField = curatedField{
	path: "spec.kube.envoyContainer.bootstrap.enableReadinessProbeProxyProtocol",
	isSet: func(kube *kgateway.KubernetesProxyConfig) bool {
		return kube.GetEnvoyContainer().GetBootstrap().GetEnableReadinessProbeProxyProtocol() != nil
	},
	build: buildReadinessProbeProxyProtocol,
}

// buildReadinessProbeProxyProtocol returns a partial bootstrap with a copy of base's
// readiness listener, with the PROXY protocol listener filter first. The filter accepts
// connections without a PROXY protocol header. Static listeners merge by name and the
// partial's listener replaces base's whole, so the partial carries the full listener. It
// returns nil when merged does not enable the filter.
func buildReadinessProbeProxyProtocol(merged *kgateway.KubernetesProxyConfig, base *envoybootstrapv3.Bootstrap) (*envoybootstrapv3.Bootstrap, error) {
	// Check that the filter is enabled.
	if !ptr.Deref(merged.GetEnvoyContainer().GetBootstrap().GetEnableReadinessProbeProxyProtocol(), false) {
		return nil, nil
	}

	// Find the readiness listener in base. The Helm template always renders it.
	var readiness *envoylistenerv3.Listener
	for _, l := range base.GetStaticResources().GetListeners() {
		if l.GetName() == readinessListenerName {
			readiness = l
			break
		}
	}
	if readiness == nil {
		return nil, errors.New("the generated bootstrap has no " + readinessListenerName)
	}

	// Build the filter.
	typed, err := utils.MessageToAny(&envoyproxyprotocolv3.ProxyProtocol{
		AllowRequestsWithoutProxyProtocol: true,
	})
	if err != nil {
		return nil, err
	}
	filter := &envoylistenerv3.ListenerFilter{
		Name:       wellknown.ProxyProtocol,
		ConfigType: &envoylistenerv3.ListenerFilter_TypedConfig{TypedConfig: typed},
	}

	// Put it first on a copy of the listener.
	listener := proto.CloneOf(readiness)
	listener.ListenerFilters = append([]*envoylistenerv3.ListenerFilter{filter}, listener.GetListenerFilters()...)
	return &envoybootstrapv3.Bootstrap{
		StaticResources: &envoybootstrapv3.Bootstrap_StaticResources{
			Listeners: []*envoylistenerv3.Listener{listener},
		},
	}, nil
}

// statsMatcherField builds stats.matcher as the bootstrap's stats_config.stats_matcher.
var statsMatcherField = curatedField{
	path: "spec.kube.stats.matcher",
	isSet: func(kube *kgateway.KubernetesProxyConfig) bool {
		return kube.GetStats().GetMatcher() != nil
	},
	build: buildStatsMatcher,
}

// buildStatsMatcher returns a partial bootstrap with the stats matcher: an inclusion
// list when inclusionList has patterns, or else an exclusion list when exclusionList
// has patterns. Each pattern is used as written. It returns nil when neither list has
// patterns.
func buildStatsMatcher(merged *kgateway.KubernetesProxyConfig, _ *envoybootstrapv3.Bootstrap) (*envoybootstrapv3.Bootstrap, error) {
	// Build the list that has patterns.
	m := merged.GetStats().GetMatcher()
	sm := &envoymetricsv3.StatsMatcher{}
	switch {
	case len(m.GetInclusionList()) > 0:
		patterns, err := statsMatcherPatterns("inclusionList", m.GetInclusionList())
		if err != nil {
			return nil, err
		}
		sm.StatsMatcher = &envoymetricsv3.StatsMatcher_InclusionList{InclusionList: &envoymatcherv3.ListStringMatcher{Patterns: patterns}}
	case len(m.GetExclusionList()) > 0:
		patterns, err := statsMatcherPatterns("exclusionList", m.GetExclusionList())
		if err != nil {
			return nil, err
		}
		sm.StatsMatcher = &envoymetricsv3.StatsMatcher_ExclusionList{ExclusionList: &envoymatcherv3.ListStringMatcher{Patterns: patterns}}
	default:
		return nil, nil
	}

	// Set it as the bootstrap's stats matcher.
	return &envoybootstrapv3.Bootstrap{
		StatsConfig: &envoymetricsv3.StatsConfig{StatsMatcher: sm},
	}, nil
}

// logFormatTemplateFields are the envoyinit template fields a logFormat value may
// reference. The proxy container sets each from the downward API, and Kubernetes limits
// their values to characters that cannot change the YAML around them.
var logFormatTemplateFields = []string{"PodName", "PodNamespace", "PodUID", "NodeName"}

// logFormatField builds bootstrap.logFormat as the bootstrap's
// application_log_config.log_format.
var logFormatField = curatedField{
	path: "spec.kube.envoyContainer.bootstrap.logFormat",
	isSet: func(kube *kgateway.KubernetesProxyConfig) bool {
		return kube.GetEnvoyContainer().GetBootstrap().GetLogFormat() != nil
	},
	build:          buildLogFormat,
	templateFields: logFormatTemplateFields,
}

// buildLogFormat returns a partial bootstrap with the application log format: json as
// json_format, or else text as text_format. It returns nil when merged sets neither.
func buildLogFormat(merged *kgateway.KubernetesProxyConfig, _ *envoybootstrapv3.Bootstrap) (*envoybootstrapv3.Bootstrap, error) {
	// Build the format that is set.
	lf := merged.GetEnvoyContainer().GetBootstrap().GetLogFormat()
	format := &envoybootstrapv3.Bootstrap_ApplicationLogConfig_LogFormat{}
	switch {
	case lf == nil:
		return nil, nil
	case lf.JSON != nil:
		s := &structpb.Struct{}
		if err := protojson.Unmarshal(lf.JSON.Raw, s); err != nil {
			return nil, bootstrapoverlay.InvalidValue(fmt.Errorf("json is not a JSON object: %w", err))
		}
		format.LogFormat = &envoybootstrapv3.Bootstrap_ApplicationLogConfig_LogFormat_JsonFormat{JsonFormat: s}
	case lf.Text != nil:
		format.LogFormat = &envoybootstrapv3.Bootstrap_ApplicationLogConfig_LogFormat_TextFormat{TextFormat: *lf.Text}
	default:
		return nil, nil
	}

	// Set it as the bootstrap's application log format.
	return &envoybootstrapv3.Bootstrap{
		ApplicationLogConfig: &envoybootstrapv3.Bootstrap_ApplicationLogConfig{LogFormat: format},
	}, nil
}

// statsMatcherPatterns converts the patterns of the list named list to Envoy's string
// matchers.
func statsMatcherPatterns(list string, matchers []shared.StringMatcher) ([]*envoymatcherv3.StringMatcher, error) {
	patterns := make([]*envoymatcherv3.StringMatcher, 0, len(matchers))
	for i, m := range matchers {
		p := utils.ToEnvoyStringMatcher(m)
		if p == nil {
			return nil, bootstrapoverlay.InvalidValue(fmt.Errorf("%s[%d] sets no match type; set one of exact, prefix, suffix, contains or safeRegex", list, i))
		}
		patterns = append(patterns, p)
	}
	return patterns, nil
}
