package manage

import (
	"fmt"
	"log"

	"neotunnel/internal/config"
)

// A tunnel's own port, where the two servers' tunnel packets arrive, must
// stay clear of the ports used for other things on either server: those a
// program listens on (X-UI's inbounds above all), and those forwards bring
// clients to. A forward's DNAT would take the tunnel's packets, and a
// program holding the port leaves the tunnel without it. Forwards and
// programs come first: the tunnel moves to a free port, at both ends.

// tunnelPortKey is the port t runs on, as config.PortKey gives it ("" =
// none of its own).
func tunnelPortKey(t config.Tunnel) string {
	if t.Port == 0 {
		return ""
	}
	return config.PortKey(t.PortProto(), t.Port)
}

// portMoves reports whether t has to leave its port for something in
// taken, and there is a free one to go to: with every port forwarded it
// stays where it is rather than move again on every check.
func portMoves(s *config.State, t config.Tunnel, peer string, taken map[string]bool) bool {
	return config.Taken(taken, t, tunnelPortKey(t)) && FreePort(s, t.Kind, peer) != t.Port
}

// takenPorts are the ports a tunnel between this node and peer ("" = a
// router or a device without NeoTunnel) can't run on: those other programs
// listen on here, and those forwards use here or there. What programs
// listen on at the peer comes in its BusyPorts (see config.PeerTakes).
func takenPorts(s *config.State, peer string) map[string]bool {
	out := s.ForwardPorts(s.Self)
	for _, k := range s.OtherListeners() {
		out[k] = true
	}
	if peer != "" {
		for k := range s.ForwardPorts(peer) {
			out[k] = true
		}
	}
	return out
}

// portTaken explains why proto/port can't be a tunnel's port toward peer
// (nil = it can).
func portTaken(s *config.State, proto string, port uint16, peer string, dns bool) error {
	k := config.PortKey(proto, port)
	t := config.Tunnel{Sides: [2]config.Side{{Node: peer}}}
	if p, ok := s.Peer(peer); ok {
		t.Sides[0].Endpoint = p.Address
	}
	if dns {
		t.Carrier = config.CarrierDNS
	}
	if s.ForwardPorts(s.Self)[k] || (peer != "" && s.ForwardPorts(peer)[k]) {
		return fmt.Errorf("%s port %d is used by a forward (its clients come in on it); choose another port for the tunnel", proto, port)
	}
	here := map[string]bool{}
	for _, l := range s.OtherListeners() {
		here[l] = true
	}
	self := config.Tunnel{Sides: [2]config.Side{{Node: s.Self, Endpoint: s.Address}}}
	if dns {
		self.Carrier = config.CarrierDNS
	}
	if config.Taken(here, self, k) {
		return fmt.Errorf("another program on this server (X-UI, a web server...) listens on %s port %d; choose another port for the tunnel", proto, port)
	}
	if peer != "" && s.PeerTakes(t, port, proto == "tcp") {
		return fmt.Errorf("%s port %d is taken on %s; choose another port for the tunnel", proto, port, peer)
	}
	return nil
}

// routerPortHit keeps forward ports off the port of a tunnel to a device
// without NeoTunnel: that tunnel can't move by itself, since the device is
// set up by hand.
func routerPortHit(s *config.State, proto, ports string) error {
	want := map[string]bool{}
	for _, k := range config.ForwardKeys(proto, ports) {
		want[k] = true
	}
	for _, t := range s.Tunnels {
		me, ok := t.SideOf(s.Self)
		if !ok || t.Sides[1-me].Node != "" {
			continue
		}
		if k := tunnelPortKey(t); k != "" && want[k] {
			return fmt.Errorf("port %d is where tunnel %s to %s listens; the device at its far end is set up by hand, so change that tunnel's port first", t.Port, t.Name, t.Sides[1-me].Endpoint)
		}
	}
	return nil
}

// MovePortClashes moves this server's tunnels off ports that forwards or
// other programs take, on every paired server they go to (see FixClashes).
func MovePortClashes() ([]string, Change, error) {
	st, err := Node()
	if err != nil {
		return nil, Change{}, err
	}
	var moved []string
	var all Change
	for _, p := range st.Peers {
		if !p.Paired() {
			continue
		}
		m, ch, err := FixClashes(p.Name)
		if err != nil {
			return moved, all, err
		}
		moved = append(moved, m...)
		all.Errors = append(all.Errors, ch.Errors...)
		all.Peers = append(all.Peers, ch.Peers...)
	}
	return moved, all, nil
}

// afterForward moves tunnels off the ports a forward just took, and adds
// what that did to the forward's change.
func afterForward(ch *Change) {
	moved, more, err := MovePortClashes()
	if err != nil {
		ch.Errors = append(ch.Errors, err.Error())
		return
	}
	if len(moved) > 0 {
		log.Printf("tunnels %v moved to other ports: the forward uses theirs", moved)
		ch.Errors = append(ch.Errors, more.Errors...)
		ch.Peers = append(ch.Peers, more.Peers...)
	}
}
