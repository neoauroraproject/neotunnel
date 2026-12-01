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
