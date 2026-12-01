package manage

import (
	"testing"

	"neotunnel/internal/config"
)

// WireGuard to a router needs no key from it: the router takes the one
// derived from the tunnel's secret (see mikrotik.Commands).
func TestWireGuardToRouterWithoutPeerKey(t *testing.T) {
	listen(t)
	st := testState()
	if _, _, err := PlanTunnel(st, TunnelRequest{Remote: "192.0.2.7", Mode: "wireguard"}); err != nil {
		t.Fatal(err)
	}
}

// Defaults made for NeoTunnel servers are refused toward a router by the
// server too, not only kept out by the panel.
func TestRouterRefusesWhatOnlyNeoTunnelDoes(t *testing.T) {
	listen(t)
	st := testState()
	for _, req := range []TunnelRequest{
		{Remote: "192.0.2.7", Mode: "gre", Settings: Settings{Encrypt: "aes-gcm-128"}},
		{Remote: "192.0.2.7", Mode: "gre", Obfs: true},
		{Remote: "192.0.2.7", Mode: "gre", ForwardMode: config.ForwardTransparent},
	} {
		if _, _, err := PlanTunnel(st, req); err == nil {
			t.Errorf("planned %+v to a router", req)
		}
	}
}

// WireGuard may run inside NeoObfs: NeoObfs at the bottom on the outer
// port, WireGuard over it on a port of its own (not the default 51820 on
// every address, which X-UI or another tunnel may hold).
func TestWireGuardOverObfs(t *testing.T) {
	listen(t, "udp/51820")
	st := testState()
	name, defs, err := PlanTunnel(st, TunnelRequest{Peer: "edge", Mode: "wireguard", Obfs: true, Port: 8443})
	if err != nil {
		t.Fatal(err)
	}
	if len(defs) != 2 || defs[0].Kind != config.KindObfs || defs[1].Kind != config.KindWireGuard || defs[1].Name != name {
		t.Fatalf("stack: %+v", defs)
	}
	if defs[0].Port != 8443 || defs[1].Over != defs[0].Name {
		t.Errorf("NeoObfs on %d, WireGuard over %q", defs[0].Port, defs[1].Over)
	}
	if p := defs[1].Port; p == 0 || p == 51820 || p == 8443 {
		t.Errorf("WireGuard layer port %d", p)
	}
	// Other encrypted kinds still take no second layer.
	if _, defs, err := PlanTunnel(st, TunnelRequest{Peer: "edge", Mode: "obfs", Obfs: true}); err != nil || len(defs) != 1 {
		t.Errorf("NeoObfs over NeoObfs: %v %d", err, len(defs))
	}
}
