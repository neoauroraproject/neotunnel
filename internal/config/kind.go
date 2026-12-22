package config

import "fmt"

type Kind string

const (
	KindSIT       Kind = "sit"       // IPv6 over IPv4 (the "6to4" carrier)
	KindIPIP      Kind = "ipip"      // IPv4 over IPv4
	KindGRE       Kind = "gre"       // L3 GRE over IPv4
	KindGRETAP    Kind = "gretap"    // L2 GRE over IPv4
	KindIP6GRE    Kind = "ip6gre"    // L3 GRE over IPv6
	KindIP6GRETAP Kind = "ip6gretap" // L2 GRE over IPv6
	KindIPIP6     Kind = "ipip6"     // IPv4 over IPv6
	KindIP6IP6    Kind = "ip6ip6"    // IPv6 over IPv6
	KindVXLAN     Kind = "vxlan"     // L2 over UDP
	KindGENEVE    Kind = "geneve"    // L2 over UDP
	KindL2TPv3    Kind = "l2tpv3"    // L2 pseudowire over IP (proto 115) or UDP
	KindWireGuard Kind = "wireguard" // L3, encrypted, over UDP (kernel)
	KindObfs      Kind = "obfs"      // L3, encrypted and obfuscated UDP (user space)
	KindTCP       Kind = "tcp"       // L3 over a TCP connection (user space), optionally encrypted
	KindEoIP      Kind = "eoip"      // L2, MikroTik EoIP / EoIPv6 (user space)
	// Connection tunnels carry each user connection on its own stream over
	// a few long-lived sessions (see internal/transport), not packets.
	KindStreamTCP Kind = "stream-tcp" // sessions over plain TCP, multiplexed
	KindStreamTLS Kind = "stream-tls" // the same inside TLS with a browser's fingerprint
)

// KindInfo describes what a tunnel kind carries and costs.
type KindInfo struct {
	Kind     Kind
	Title    string
	Layer    int  // 2 or 3
	Under6   bool // needs an IPv6 underlay (false = IPv4, or either when UnderAny)
	UnderAny bool // works over IPv4 or IPv6
	Carry4   bool
	Carry6   bool
	// Overhead in bytes for an IPv4 underlay without a port; see OverheadFor.
	Overhead int
	// IPProto is the outer IP protocol (0 for kinds that always use UDP).
	IPProto int
	// FOU: the kind can be wrapped in UDP on a chosen port, which also gets
	// it past protocol filtering.
	FOU bool
	// UDP kinds always run on a port; PortEncap kinds switch to their own
	// UDP encapsulation when a port is set (L2TPv3).
	UDP       bool
	PortEncap bool
	// TCP kinds always run on a TCP port.
	TCP bool
	// Encrypted kinds protect their traffic themselves.
	Encrypted bool
	// Userspace kinds are served by the daemon's own data plane.
	Userspace bool
	// Managed kinds need NeoTunnel on both ends (keys are derived from the
	// tunnel's shared secret).
	NeedsPeer bool
	// Stream kinds are connection tunnels: no interface and no inner
	// addresses; their forwards are relays over the tunnel's sessions.
	Stream bool
}

var kinds = []KindInfo{
	{Kind: KindSIT, Title: "SIT / 6to4 (IPv6 in IPv4)", Layer: 3, Carry6: true, Overhead: 20, IPProto: 41, FOU: true},
	{Kind: KindIPIP, Title: "IPIP (IPv4 in IPv4)", Layer: 3, Carry4: true, Overhead: 20, IPProto: 4, FOU: true},
	{Kind: KindGRE, Title: "GRE", Layer: 3, Carry4: true, Carry6: true, Overhead: 24, IPProto: 47, FOU: true},
	{Kind: KindGRETAP, Title: "GRETAP (Ethernet over GRE)", Layer: 2, Carry4: true, Carry6: true, Overhead: 38, IPProto: 47, FOU: true},
	{Kind: KindIP6GRE, Title: "GRE over IPv6", Layer: 3, Under6: true, Carry4: true, Carry6: true, Overhead: 44, IPProto: 47},
	{Kind: KindIP6GRETAP, Title: "GRETAP over IPv6", Layer: 2, Under6: true, Carry4: true, Carry6: true, Overhead: 58, IPProto: 47},
	{Kind: KindIPIP6, Title: "IPIP6 (IPv4 in IPv6)", Layer: 3, Under6: true, Carry4: true, Overhead: 40, IPProto: 4},
	{Kind: KindIP6IP6, Title: "IP6IP6 (IPv6 in IPv6)", Layer: 3, Under6: true, Carry6: true, Overhead: 40, IPProto: 41},
	{Kind: KindVXLAN, Title: "VXLAN", Layer: 2, UnderAny: true, Carry4: true, Carry6: true, Overhead: 50, UDP: true},
	{Kind: KindGENEVE, Title: "GENEVE", Layer: 2, UnderAny: true, Carry4: true, Carry6: true, Overhead: 50, UDP: true},
	{Kind: KindL2TPv3, Title: "L2TPv3 (Ethernet pseudowire)", Layer: 2, UnderAny: true, Carry4: true, Carry6: true, Overhead: 38, IPProto: 115, PortEncap: true},
	{Kind: KindWireGuard, Title: "WireGuard", Layer: 3, UnderAny: true, Carry4: true, Carry6: true, Overhead: 60, UDP: true, Encrypted: true, NeedsPeer: false},
	{Kind: KindEoIP, Title: "EoIP / EoIPv6 (MikroTik Ethernet over IP)", Layer: 2, UnderAny: true, Carry4: true, Carry6: true, Overhead: 42, IPProto: 47, PortEncap: true, Userspace: true},
	{Kind: KindObfs, Title: "NeoObfs (encrypted, obfuscated UDP)", Layer: 3, UnderAny: true, Carry4: true, Carry6: true, Overhead: ObfsOverhead, UDP: true, Encrypted: true, Userspace: true, NeedsPeer: true},
	{Kind: KindTCP, Title: "TCP (packets over a TCP connection)", Layer: 3, UnderAny: true, Carry4: true, Carry6: true, Overhead: TCPOverhead, TCP: true, Userspace: true, NeedsPeer: true},
	{Kind: KindStreamTCP, Title: "TCP + mux (connection tunnel)", UnderAny: true, TCP: true, Userspace: true, NeedsPeer: true, Stream: true},
	{Kind: KindStreamTLS, Title: "TLS + mux (connection tunnel)", UnderAny: true, TCP: true, Encrypted: true, Userspace: true, NeedsPeer: true, Stream: true},
}

// ObfsOverhead is NeoObfs' per-packet cost over IPv4 without padding:
// IP 20 + UDP 8 + nonce 24 + tag 16 + header 14.
const ObfsOverhead = 82

// NeoObfs' DNS carrier: its value of Tunnel.Carrier, its default port and
// what it adds to each packet (obfs.DNSOverhead); and what FEC parities
// need beyond a packet (obfs.FECOverhead), which the MTU leaves room for.
const (
	CarrierDNS         = "dns"
	DNSPort            = 53
	DNSCarrierOverhead = 45
	FECOverhead        = 45
)

// NeoObfs' FakeTCP carrier: its value of Tunnel.Carrier, and what it adds
// to each packet over UDP (a TCP header with timestamps and a length, 34,
// for UDP's 8).
const (
	CarrierFakeTCP         = "faketcp"
	FakeTCPCarrierOverhead = 26
)

// PortProto is the protocol of t's own port, "tcp" or "udp": what other
// programs must not listen on.
func (t Tunnel) PortProto() string {
	if ki, err := LookupKind(t.Kind); (err == nil && ki.TCP) || t.Carrier == CarrierFakeTCP {
		return "tcp"
	}
	return "udp"
}

// TCPOverhead is the TCP transport's cost per packet over IPv4: IP 20 +
// TCP 32 (with timestamps) + length 2, shared by the packets of a segment;
// TCPTagOverhead is added with a cipher.
const (
	TCPOverhead    = 54
	TCPTagOverhead = 16
)

func Kinds() []KindInfo { return kinds }

func LookupKind(k Kind) (KindInfo, error) {
	for _, ki := range kinds {
		if ki.Kind == k {
			return ki, nil
		}
	}
	return KindInfo{}, fmt.Errorf("unknown tunnel kind %q", k)
}

// CanUsePort reports whether the kind can run on a chosen UDP port.
func (ki KindInfo) CanUsePort() bool { return ki.UDP || ki.TCP || ki.FOU || ki.PortEncap }

// IsGRE reports whether the kind carries a GRE key field.
func (ki KindInfo) IsGRE() bool {
	switch ki.Kind {
	case KindGRE, KindGRETAP, KindIP6GRE, KindIP6GRETAP:
		return true
	}
	return false
}

// OverheadFor returns the encapsulation cost given the underlay family and
// whether a port is in use (FOU for IP-protocol kinds, UDP encap for L2TPv3).
func (ki KindInfo) OverheadFor(under6, port bool) int {
	if ki.Kind == KindEoIP {
		return eoipOverhead(under6, port)
	}
	o := ki.Overhead
	if ki.IsGRE() {
		o += 4 // key field; we always set a key
	}
	if ki.UnderAny && under6 {
		o += 20
	}
	if port && ki.FOU {
		o += 8
	}
	if port && ki.PortEncap {
		o += 12 // UDP header + L2TPv3 UDP header
	}
	return o
}

// EtherIPProto is EoIPv6's outer IP protocol (EtherIP, RFC 3378).
const EtherIPProto = 97

// eoipOverhead: EoIP is outer IP + an 8-byte GRE header + the Ethernet
// header (42 over IPv4); EoIPv6 has a 2-byte EtherIP header instead (56).
// On a port the GRE-style header rides in UDP over either family.
func eoipOverhead(under6, port bool) int {
	ip := 20
	if under6 {
		ip = 40
	}
	switch {
	case port:
		return ip + 8 + 8 + 14
	case under6:
		return ip + 2 + 14
	}
	return ip + 8 + 14
}

// OuterProto is the IP protocol the kind's packets use without a port.
func (ki KindInfo) OuterProto(under6 bool) int {
	if ki.Kind == KindEoIP && under6 {
		return EtherIPProto
	}
	return ki.IPProto
}

// EoIPMaxID is the largest EoIP tunnel id the framing carries: 16 bits in
// EoIP's GRE header (also on a UDP port), 12 in raw EoIPv6's EtherIP header.
func EoIPMaxID(under6, port bool) uint16 {
	if under6 && !port {
		return 0x0fff
	}
	return 0xffff
}
