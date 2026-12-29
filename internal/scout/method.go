package scout

// A method is one shape of traffic scout tries. Each is a category (a TCP
// stream, a UDP flow, or a raw IP packet), a port or protocol number, and
// a way to shape its bytes so a filter on the path sees it as one thing or
// another — plain, a web request, a TLS handshake to an allowed name, a
// DNS query, an odd IP protocol. When a method gets through, Build names
// the NeoTunnel tunnel that carries traffic the same way, so the panel can
// offer to build it.

// Cat is a method's family.
type Cat byte

const (
	CatTCP Cat = iota
	CatUDP
	CatRaw
)

// Build is the NeoTunnel tunnel a winning method maps to: the wizard mode
// (see manage.modes), the carrier for NeoObfs modes, the TLS name where the
// method leaned on one, and the port that was tested. An empty Mode means scout can test the shape
// but no tunnel carries traffic that way yet.
type Build struct {
	Mode    string `json:"mode,omitempty"`
	Carrier string `json:"carrier,omitempty"`
	SNI     string `json:"sni,omitempty"`
	Port    int    `json:"port,omitempty"`
	// Protect is the wizard's protection ("ipsec"), where the tunnel only
	// looks like what was tested when it is encrypted.
	Protect string `json:"protect,omitempty"`
}

// Method describes one test.
type Method struct {
	ID    byte
	Name  string // stable id, in results and the "only" filter
	Title string // Persian, for the panel
	Label string // English, for terminals
	Cat   Cat
	// Port is the TCP or UDP port (0 for raw methods).
	Port int
	// Proto is the raw IP protocol number (CatRaw only).
	Proto int
	Build Build

	// A TCP method's opening bytes, in the pieces they are sent in, and
	// how it frames what follows.
	hello  func() [][]byte
	stream streamKind
	// tiny sends the start of the stream in pieces of a few bytes, so no
	// single packet has enough to judge it by. junk is how many meaningless
	// datagrams go before a UDP method's first; more are mixed in later.
	tiny bool
	junk int
	// A UDP or raw method's packets.
	pkt shape
}

// The server names the TLS methods show: a big foreign host that filters
// tend to let through, and a domestic one.
const (
	NameWorld = "www.google.com"
	NameIran  = "www.aparat.com"
)

// Catalog is every method, in the order the panel shows them. The ids
// travel on the wire: a change to them needs a new Version.
var Catalog = buildCatalog()

func buildCatalog() []Method {
	tcp := func(port int, name, label, title string, k streamKind, hello func() [][]byte, b Build) Method {
		b.Port = port
		return Method{Name: name, Label: label, Title: title, Cat: CatTCP, Port: port, stream: k, hello: hello, Build: b}
	}
	udp := func(port int, name, label, title string, s shape, b Build) Method {
		b.Port = port
		return Method{Name: name, Label: label, Title: title, Cat: CatUDP, Port: port, pkt: s, Build: b}
	}
	raw := func(proto int, name, label, title string, s shape, b Build) Method {
		return Method{Name: name, Label: label, Title: title, Cat: CatRaw, Proto: proto, pkt: s, Build: b}
	}
	// Only a tunnel that looks the same on the wire is offered; the other
	// methods tell what the path lets through.
	tlsTo := func(sni string) Build { return Build{Mode: "tlsmux", SNI: sni} }
	ms := []Method{
		tcp(443, "tcp-plain", "TCP, noise", "TCP نویز (بایت تصادفی)", streamNoise, nil, Build{Mode: "tcpmux", Protect: "ipsec"}),
		tcp(8443, "tcp-alt", "TCP, noise, another port", "TCP نویز، پورت دیگر", streamNoise, nil, Build{Mode: "tcpmux", Protect: "ipsec"}),
		tcp(443, "tcp-tiny", "TCP, noise in tiny pieces", "TCP نویز، تکه‌تکه", streamNoise, nil, Build{}),
		tcp(80, "tcp-http", "WebSocket over HTTP", "وب‌سوکت (HTTP)", streamWS, wsHello, Build{}),
		tcp(22, "tcp-ssh", "TCP, like SSH", "TCP شبیه SSH", streamSSH, sshHello, Build{}),
		tcp(443, "tcp-tls", "TLS without a name", "TLS بدون SNI", streamTLS, tlsHello(""), tlsTo("")),
		tcp(443, "tcp-tls-sni", "TLS, foreign name", "TLS با نام خارجی (google)", streamTLS, tlsHello(NameWorld), tlsTo(NameWorld)),
		tcp(443, "tcp-tls-ir", "TLS, Iranian name", "TLS با نام ایرانی (aparat)", streamTLS, tlsHello(NameIran), tlsTo(NameIran)),
		tcp(8443, "tcp-tls-alt", "TLS, another port", "TLS، پورت دیگر", streamTLS, tlsHello(NameWorld), tlsTo(NameWorld)),
		tcp(443, "tcp-tls-split", "TLS, hello in 2 packets", "TLS، نام بریده در دو بسته", streamTLS, tlsSplit(NameWorld), Build{}),
		tcp(443, "tcp-tls-frag", "TLS, hello in 2 records", "TLS، نام بریده در دو رکورد", streamTLS, tlsFrag(NameWorld), Build{}),

		udp(443, "udp-plain", "UDP, noise", "UDP نویز (NeoObfs)", noise, Build{Mode: "obfs"}),
		udp(20443, "udp-alt", "UDP, noise, high port", "UDP نویز، پورت بالا", noise, Build{Mode: "obfs"}),
		udp(443, "udp-junk", "UDP, noise + decoys", "UDP نویز با بسته‌های گمراه‌کننده", noise, Build{}),
		udp(53, "udp-dns", "UDP, like DNS", "UDP شبیه DNS", dnsShape, Build{Mode: "obfs", Carrier: "dns"}),
		udp(443, "udp-quic", "UDP, like QUIC", "UDP شبیه QUIC", quicShape, Build{}),
		udp(443, "udp-dtls", "UDP, like DTLS", "UDP شبیه DTLS", dtlsShape, Build{}),
		udp(3478, "udp-stun", "UDP, like a video call", "UDP شبیه تماس تصویری (STUN)", stunShape, Build{}),
		udp(123, "udp-ntp", "UDP, like NTP", "UDP شبیه NTP", ntpShape, Build{}),
		udp(51820, "udp-wg", "WireGuard", "WireGuard", wgShape, Build{Mode: "wireguard"}),
		udp(51820, "wg-junk", "WireGuard after noise", "WireGuard با نویز پیش از اتصال", wgShape, Build{}),
		udp(4789, "vxlan", "VXLAN", "VXLAN", vxlanShape, Build{Mode: "vxlan"}),
		udp(6081, "geneve", "GENEVE", "GENEVE", geneveShape, Build{Mode: "geneve"}),
		udp(1701, "l2tp-udp", "L2TPv3 over UDP", "L2TPv3 روی UDP", l2tpUDPShape, Build{Mode: "l2tpv3"}),

		raw(4, "ipip", "IPIP (proto 4)", "IPIP (پروتکل ۴)", ipipShape, Build{Mode: "ipip"}),
		raw(4, "ipip-noise", "IPIP, noise inside", "IPIP با محتوای نویز", noise, Build{}),
		raw(41, "6to4", "6to4 (proto 41)", "6to4 (پروتکل ۴۱)", sit4Shape, Build{Mode: "6to4"}),
		raw(41, "sit", "SIT, IPv6 only", "SIT، فقط IPv6", sitShape, Build{Mode: "sit"}),
		raw(47, "gre", "GRE (proto 47)", "GRE (پروتکل ۴۷)", greShape, Build{Mode: "gre"}),
		raw(47, "gre-noise", "GRE, noise inside", "GRE با محتوای نویز", greNoise, Build{}),
		raw(47, "gretap", "GRETAP", "GRETAP", greTapSh, Build{Mode: "gretap"}),
		raw(47, "eoip", "EoIP (MikroTik)", "EoIP (میکروتیک)", eoipShape, Build{Mode: "eoip"}),
		raw(115, "l2tpv3", "L2TPv3 (proto 115)", "L2TPv3 (پروتکل ۱۱۵)", l2tpShape, Build{Mode: "l2tpv3"}),
		raw(50, "esp", "IPIP in IPsec (proto 50)", "IPIP رمزشده با IPsec", espShape, Build{Mode: "ipip", Protect: "ipsec"}),
		raw(6, "faketcp", "FakeTCP", "FakeTCP (NeoObfs)", fakeTCPSeg, Build{Mode: "obfs", Carrier: "faketcp", Port: fakeTCPTo}),
		raw(1, "icmp", "ICMP with real data", "ICMP با داده‌ی واقعی", icmpShape, Build{}),
	}
	for i := range ms {
		switch ms[i].Name {
		case "tcp-tiny":
			ms[i].tiny = true
		case "udp-junk", "wg-junk":
			ms[i].junk = 6
		}
		ms[i].ID = byte(i + 1)
	}
	return ms
}

// MethodByName finds a method by its stable name.
func MethodByName(name string) (Method, bool) {
	for _, m := range Catalog {
		if m.Name == name {
			return m, true
		}
	}
	return Method{}, false
}
