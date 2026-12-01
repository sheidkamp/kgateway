package deployer

import (
	envoybootstrapv3 "github.com/envoyproxy/go-control-plane/envoy/config/bootstrap/v3"
	envoycorev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	envoycaresv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/network/dns_resolver/cares/v3"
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
