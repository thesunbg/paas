package server

import (
	"errors"
	"net"
	"strings"

	"github.com/thesunbg/paas/internal/build"
	"github.com/thesunbg/paas/internal/network"
	rt "github.com/thesunbg/paas/internal/runtime"
	"github.com/thesunbg/paas/internal/store"
)

// localRegistry prefixes the images built on the platform: they exist only in the nodes'
// image stores (and in the internal registry, under its cluster address).
const localRegistry = "paas.local"

// platformImage reports whether a reference names an image built on the platform. Only
// imageFor produces such references: nodes keep the images of every team in one store,
// where a reference is all it takes to run one.
func (s *Server) platformImage(ref string) bool {
	host := strings.ToLower(strings.SplitN(rt.NormalizeRef(strings.TrimSpace(ref)), "/", 2)[0])
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(host, ".")
	// The internal registry may move, so its former addresses count too: any address of the cluster.
	return host == localRegistry || network.InCluster(s.clusterBase, net.ParseIP(host))
}

// checkSourceImage refuses an image source that names an image built on the platform.
func (s *Server) checkSourceImage(ref string) error {
	if strings.ContainsAny(strings.TrimSpace(ref), " \t\r\n") {
		return errors.New("invalid image reference")
	}
	if s.platformImage(ref) {
		return errors.New("images of the internal registry cannot be used as a source; deploy from the repository or push the image to a registry")
	}
	return nil
}

// checkOwnImage refuses to run a platform-built image that was not built for d's service.
func (s *Server) checkOwnImage(d *store.Deployment) error {
	if s.platformImage(d.Image) && !strings.HasPrefix(d.Image, build.ImageName(d.ServiceID, "")) {
		return errors.New("this image was not built for this service")
	}
	return nil
}
