package config

import (
	"fmt"
	"strconv"
	"strings"
)

// Listening lists the ports ("udp/2053", "tcp/443") other programs on this
// server listen on: X-UI's inbounds, a web server, wg-quick... A tunnel
// must not run on one of them. The kernel's own sockets (the tunnels' WireGuard,
// VXLAN and FOU ports) and this process's own (NeoTunnel's userspace
// tunnels, relays and panel) are left out. Tests replace it.
var Listening = listening

// PortKey is a port in the form Listening and a peer's BusyPorts use.
func PortKey(proto string, port uint16) string {
	return fmt.Sprintf("%s/%d", proto, port)
}

// LoopbackSuffix marks a listener bound to a loopback address only
// ("udp/53@lo", e.g. systemd-resolved on 127.0.0.53): it keeps a tunnel
// that listens on every address off its port, but not NeoObfs' DNS carrier,
// which listens on the server's own address (see Taken).
const LoopbackSuffix = "@lo"

// AddrSuffix marks a listener bound to one other address of the server
// ("udp/53@=10.0.0.5", e.g. a resolver on a bridge or a private address):
// the DNS carrier minds only one on the address it listens on itself.
const AddrSuffix = "@="

// Taken reports whether keys hold proto/port for t. A listener on every
// address counts for every tunnel; one on a loopback or another single
// address counts unless t is a DNS carrier, which listens on its own
// address only (one bound to that address still counts).
func Taken(keys map[string]bool, t Tunnel, k string) bool {
	if keys[k] {
		return true
	}
	if t.Carrier == CarrierDNS {
		for _, sd := range t.Sides {
			if sd.Endpoint != "" && keys[k+AddrSuffix+sd.Endpoint] {
				return true
			}
		}
		return false
	}
	return Held(keys, k)
}

// Held reports whether anything listens on k, on whatever address.
func Held(keys map[string]bool, k string) bool {
	if keys[k] {
		return true
	}
	for x := range keys {
		if strings.HasPrefix(x, k+"@") {
			return true
		}
	}
	return false
}

// ForwardPorts lists the ports ("udp/2053") clients of forwards reach on
// node: the ports forwarded there, and the ports forwards from the other end
// of a tunnel deliver to there (the service behind them, X-UI's inbound,
// listens on them). Packets of a tunnel on one of them would be taken by the
// forward, or reach the service instead of the tunnel.
func (s *State) ForwardPorts(node string) map[string]bool {
	out := map[string]bool{}
	ts, fs := s.Effective()
	fs = append(fs, s.Forwards...)
	byName := map[string]Tunnel{}
	for _, t := range append(ts, s.Tunnels...) {
		byName[t.Name] = t
	}
	add := func(proto string, ports []uint16) {
		for _, k := range portKeys(proto, ports) {
			out[k] = true
		}
	}
	for _, f := range fs {
		ports := expandPorts(f.Ports)
		if f.Node == node {
			add(f.Proto, ports)
		}
		t, ok := byName[f.Tunnel]
		if !ok || f.Mode == ForwardSocks {
			continue
		}
		me, ok := t.SideOf(f.Node)
		if !ok || t.Sides[1-me].Node != node {
			continue
		}
		if f.To != 0 {
			ports = []uint16{f.To}
		}
		add(f.Proto, ports)
	}
	return out
}

// ForwardKeys are the keys ("udp/443") of a forward's ports, by its proto
// (tcp, udp, both or "").
func ForwardKeys(proto, ports string) []string {
	return portKeys(proto, expandPorts(ports))
}

func portKeys(proto string, ports []uint16) []string {
	var out []string
	for _, pr := range []string{"tcp", "udp"} {
		if proto != "" && proto != "both" && proto != pr {
			continue
		}
		for _, p := range ports {
			out = append(out, PortKey(pr, p))
		}
	}
	return out
}

// OtherListeners is Listening without the ports of this node's tunnels:
// what a tunnel of NeoTunnel holds is never another program's, whichever
// process looks (the CLI sees the service's sockets as foreign).
func (s *State) OtherListeners() []string {
	ts, _ := s.Effective()
	ours := map[string]bool{}
	for _, t := range append(ts, s.Tunnels...) {
		if t.Port == 0 {
			continue
		}
		ours[PortKey(t.PortProto(), t.Port)] = true
		for _, p := range t.RelayPorts {
			ours[PortKey("tcp", p)] = true
		}
	}
	var out []string
	for _, k := range Listening() {
		if !ours[k] {
			out = append(out, k)
		}
	}
	return out
}

// expandPorts lists every port in "443,8080-8090".
func expandPorts(s string) []uint16 {
	var out []uint16
	for _, f := range strings.Split(s, ",") {
		a, b, isRange := strings.Cut(strings.TrimSpace(f), "-")
		lo, err := strconv.Atoi(strings.TrimSpace(a))
		if err != nil {
			continue
		}
		hi := lo
		if isRange {
			if hi, err = strconv.Atoi(strings.TrimSpace(b)); err != nil {
				continue
			}
		}
		for p := lo; p <= hi && p <= 65535; p++ {
			if p > 0 {
				out = append(out, uint16(p))
			}
		}
	}
	return out
}
