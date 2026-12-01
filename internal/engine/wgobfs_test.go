package engine

import (
	"net/netip"
	"testing"

	"neotunnel/internal/config"
)

// WireGuard inside NeoObfs: the WireGuard link runs between the NeoObfs
// layer's inner addresses, on its own port, sized inside the layer.
func TestWireGuardOverObfsRenders(t *testing.T) {
	sides := [2]config.Side{{Node: "a", Endpoint: "192.0.2.1"}, {Node: "b", Endpoint: "198.51.100.2"}}
	obfs := config.Tunnel{Name: "w-o", Kind: config.KindObfs, Port: 30443, Sides: sides, Net4: "10.77.0.0/30", Secret: "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="}
	wg := config.Tunnel{Name: "w", Kind: config.KindWireGuard, Over: "w-o", Port: 51821, Net4: "10.77.0.4/30", Secret: obfs.Secret,
		Sides: [2]config.Side{{Node: "a"}, {Node: "b"}}}
	resolve := func(netip.Addr) (netip.Addr, error) { return netip.MustParseAddr("192.0.2.1"), nil }
	specs, errs := RenderTunnels(func(n string) bool { return n == "a" }, []config.Tunnel{obfs, wg}, resolve)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	var o, w LinkSpec
	for _, s := range specs {
		switch s.Tunnel {
		case "w-o":
			o = s
		case "w":
			w = s
		}
	}
	if w.Local != netip.MustParseAddr("10.77.0.1") || w.Remote != netip.MustParseAddr("10.77.0.2") || w.Port != 51821 {
		t.Errorf("WireGuard layer: local %s remote %s port %d", w.Local, w.Remote, w.Port)
	}
	if w.MTU >= o.MTU || w.Router {
		t.Errorf("WireGuard MTU %d inside NeoObfs %d (router %v)", w.MTU, o.MTU, w.Router)
	}
}
