package instance

import (
	"fmt"
	"net"
	"strconv"
)

// Preflight lists why in can't be installed on this server now (empty =
// it can): any of its names another instance or NeoFast's agent uses, and
// (on Linux) any interface, nftables table, ip rule priority or port of
// its own that something else already holds. Following NeoFast's "rule
// zero", nothing is changed. panelPort is checked too when not 0. mine
// says the instance is installed already, so what it holds is its own.
func Preflight(in *Instance, panelPort int, mine bool) []string {
	var out []string
	if !in.Named() {
		return []string{"the default instance needs no preflight"}
	}
	// The default instance's names count whether it is installed or not.
	others := []*Instance{Default()}
	for _, o := range Siblings() {
		if o.Named() {
			others = append(others, o)
		}
	}
	for _, o := range others {
		if o.Name == in.Name {
			continue
		}
		for _, c := range in.Overlaps(o) {
			out = append(out, fmt.Sprintf("%s is also used by %s", c, describe(o)))
		}
	}
	for _, c := range in.ClashesNeoFast() {
		out = append(out, c+" belongs to NeoFast's agent")
	}
	out = append(out, kernelPreflight(in, mine)...)
	if !mine {
		ports := in.FixedPorts()
		if panelPort != 0 {
			ports = append(ports, panelPort)
		}
		for _, p := range ports {
			if why := portTaken(p); why != "" {
				out = append(out, fmt.Sprintf("port %d is in use (%s)", p, why))
			}
		}
	}
	return out
}

func describe(o *Instance) string {
	if !o.Named() {
		return "the default NeoTunnel instance"
	}
	return "NeoTunnel instance " + o.Name
}

// portTaken says how a port is taken ("" = free for TCP and UDP).
func portTaken(p int) string {
	a := ":" + strconv.Itoa(p)
	if l, err := net.Listen("tcp", a); err != nil {
		return "tcp"
	} else {
		l.Close()
	}
	if c, err := net.ListenPacket("udp", a); err != nil {
		return "udp"
	} else {
		c.Close()
	}
	return ""
}
