//go:build e2e

package tls

import (
	"path/filepath"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kgateway-dev/kgateway/v2/pkg/utils/fsutils"
)

var (
	routeManifest        = filepath.Join(fsutils.MustGetThisDir(), "testdata", "route.yaml")
	xdsCAGatewayManifest = filepath.Join(fsutils.MustGetThisDir(), "testdata", "xds-ca-gateway.yaml")

	// TestXdsCAReplacedWhileOverlayRejected applies these partway through. Each replaces an
	// object from xdsCAGatewayManifest.
	xdsCAOverlayRejectedManifest   = filepath.Join(fsutils.MustGetThisDir(), "testdata", "xds-ca-overlay-rejected.yaml")
	xdsCARouteAfterRestartManifest = filepath.Join(fsutils.MustGetThisDir(), "testdata", "xds-ca-route-after-restart.yaml")

	// xdsCAObjectMeta names the Gateway that TestXdsCAReplacedWhileOverlayRejected uses.
	// Its GatewayParameters, HTTPRoute, proxy Deployment and ConfigMap have the same name.
	xdsCAObjectMeta = metav1.ObjectMeta{
		Name:      "xds-ca",
		Namespace: "default",
	}
)
