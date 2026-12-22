package manage

import (
	"strings"
	"testing"

	"neotunnel/internal/config"
)

// listen makes config.Listening report ports for the test.
func listen(t *testing.T, keys ...string) {
	old := config.Listening
	config.Listening = func() []string { return keys }
	t.Cleanup(func() { config.Listening = old })
}

// X-UI's WireGuard inbound on 51820 here, and the first ports after it
// forwarded: a new WireGuard tunnel takes the first port clear of both.
func TestFreePortSkipsProgramsAndForwards(t *testing.T) {
	listen(t, "udp/51820", "tcp/51823")
	st := testState()
	st.Tunnels = []config.Tunnel{{Name: "t1", Kind: config.KindGRE, Sides: [2]config.Side{{Node: "hub"}, {Node: "edge"}}}}
	st.Forwards = []config.Forward{{Node: "hub", Tunnel: "t1", Proto: "udp", Ports: "51821"}, {Node: "hub", Tunnel: "t1", Proto: "both", Ports: "1000", To: 51822}}
	if p := FreePort(st, config.KindWireGuard, "edge"); p != 51823 {
		t.Errorf("got port %d, want 51823 (51820 X-UI, 51821 forwarded here, 51822 a forward's target on edge; tcp/51823 doesn't matter)", p)
	}
	// What a forward delivers to on edge only matters for tunnels to edge.
	if p := FreePort(st, config.KindWireGuard, ""); p != 51822 {
		t.Errorf("toward a router got port %d, want 51822", p)
	}
}

// The peer reports what its programs listen on in BusyPorts.
func TestFreePortSkipsPeerPrograms(t *testing.T) {
	listen(t)
	st := testState()
	st.Peers[0].PublicKey = "k"
	st.Peers[0].BusyPorts = []string{"udp/51820"}
	if p := FreePort(st, config.KindWireGuard, "edge"); p != 51821 {
		t.Errorf("got port %d", p)
	}
}

func TestChosenPortTakenByProgram(t *testing.T) {
	listen(t, "udp/2053")
	st := testState()
	_, err := NewTunnel(st, "w1", TunnelOpts{Kind: string(config.KindWireGuard), Peer: "edge", Port: 2053})
	if err == nil || !strings.Contains(err.Error(), "another program") {
		t.Errorf("WireGuard on X-UI's port: %v", err)
	}
	if _, err := NewTunnel(st, "w1", TunnelOpts{Kind: string(config.KindWireGuard), Peer: "edge", Port: 2054}); err != nil {
		t.Errorf("free port: %v", err)
	}
}

// A tunnel's own port is never another program's, whichever process looks.
func TestOwnTunnelPortIsNotAProgram(t *testing.T) {
	listen(t, "udp/30443", "udp/2053")
	st := testState()
	st.Tunnels = []config.Tunnel{{Name: "o", Kind: config.KindObfs, Port: 30443, Sides: [2]config.Side{{Node: "hub"}, {Node: "edge"}}}}
	got := st.OtherListeners()
	if len(got) != 1 || got[0] != "udp/2053" {
		t.Errorf("other listeners: %v", got)
	}
	if portMoves(st, st.Tunnels[0], "edge", takenPorts(st, "edge")) {
		t.Error("the tunnel would move off its own port")
	}
}

// A forward onto a tunnel's port moves the tunnel (unless every port is
// taken, when it stays); one onto a router's tunnel is refused.
func TestForwardOverTunnelPort(t *testing.T) {
	listen(t)
	st := testState()
	wg := config.Tunnel{Name: "w", Kind: config.KindWireGuard, Port: 51820, Sides: [2]config.Side{{Node: "hub"}, {Node: "edge"}}}
	st.Tunnels = []config.Tunnel{wg}
	st.Forwards = []config.Forward{{Node: "hub", Tunnel: "w", Proto: "udp", Ports: "50000-52000"}}
	if !portMoves(st, wg, "edge", takenPorts(st, "edge")) {
		t.Error("a tunnel under a forward stays")
	}
	st.Forwards[0].Ports = "1-65535"
	if portMoves(st, wg, "edge", takenPorts(st, "edge")) {
		t.Error("with every port forwarded the tunnel would move on every check")
	}

	st.Tunnels = append(st.Tunnels, config.Tunnel{Name: "r", Kind: config.KindWireGuard, Port: 13231, Sides: [2]config.Side{{Node: "hub"}, {Endpoint: "192.0.2.7"}}})
	if err := routerPortHit(st, "udp", "13000-14000"); err == nil {
		t.Error("a forward took a router tunnel's port")
	}
	if err := routerPortHit(st, "tcp", "13231"); err != nil {
		t.Errorf("TCP on a WireGuard port: %v", err)
	}
}

// A relay forward listens on this server itself: a program already on the
// port here is named, whatever the far server runs there. A nat forward
// has no listener and goes on; the forward's own port (an edit) is
// NeoTunnel's listener, not another program's.
func TestRelayForwardOnProgramPort(t *testing.T) {
	listen(t, "tcp/7070")
	st := testState()
	tun := config.Tunnel{Name: "t1", Kind: config.KindGRE, Sides: [2]config.Side{{Node: "hub"}, {Node: "edge"}}}
	st.Tunnels = []config.Tunnel{tun}
	relay := ForwardRequest{Tunnel: "t1", Ports: "7070", Proto: "tcp", Mode: config.ForwardRelay}
	err := checkListeners(st, relay, tun)
	if err == nil || !strings.Contains(err.Error(), "port 7070 on this server is already used") {
		t.Errorf("relay on a busy port: %v", err)
	}
	if err := checkListeners(st, ForwardRequest{Tunnel: "t1", Ports: "7070", Proto: "tcp", Mode: config.ForwardNAT}, tun); err != nil {
		t.Errorf("nat needs no listener: %v", err)
	}
	if err := checkListeners(st, ForwardRequest{Tunnel: "t1", Ports: "7071", Proto: "tcp", Mode: config.ForwardRelay}, tun); err != nil {
		t.Errorf("free port: %v", err)
	}
	st.Forwards = []config.Forward{{Node: "hub", Tunnel: "t1", Proto: "tcp", Ports: "7070", Mode: config.ForwardRelay}}
	if err := checkListeners(st, relay, tun); err != nil {
		t.Errorf("the forward's own listener: %v", err)
	}
}
