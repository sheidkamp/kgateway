package deployer

import (
	envoybootstrapv3 "github.com/envoyproxy/go-control-plane/envoy/config/bootstrap/v3"
	envoycorev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	envoyoverloadv3 "github.com/envoyproxy/go-control-plane/envoy/config/overload/v3"
	envoycaresv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/network/dns_resolver/cares/v3"
	envoydownstreamconnsv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/resource_monitors/downstream_connections/v3"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/kgateway-dev/kgateway/v2/api/v1alpha1/kgateway"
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
