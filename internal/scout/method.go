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
// (see manage.modes), the carrier for NeoObfs modes, and a TLS name where
// the method leaned on one. An empty Mode means scout can test the shape
// but no tunnel carries traffic that way yet.
type Build struct {
	Mode    string `json:"mode,omitempty"`
	Carrier string `json:"carrier,omitempty"`
	SNI     string `json:"sni,omitempty"`
	Port    int    `json:"port,omitempty"`
	Note    string `json:"note,omitempty"`
}

// Method describes one test. The shaping funcs are nil for raw methods,
// which build whole packets in the raw sender (see raw_linux.go).
type Method struct {
	ID    byte
	Name  string // stable id, in results and the "only" filter
	Title string // Persian, for the panel
	Label string // English, for terminals
	Cat   Cat
	// Port is the TCP or UDP port, or 0 to let the run pick a free one.
	// For raw methods it is the IP protocol number.
	Port int
	// Proto is the raw IP protocol number (CatRaw only).
	Proto int
	Build Build

	// tcpPrelude is sent once at the start of a TCP stream, before any
	// frame, to shape how the connection opens. Split marks where to cut
	// it into two writes (0 = one write); a filter that reassembles sees
	// the same bytes, a shallow one may not.
	tcpPrelude func() []byte
	tcpSplit   int

	// udpPrefix sits before the frame in every datagram of a UDP method,
	// to shape it (a DNS header, an NTP header…); the responder skips it.
	udpPrefix func(seq uint32) []byte
}

// Method ids. Stable: they travel on the wire and in saved results.
const (
	mTCPPlain byte = iota + 1
	mTCPHTTP
	mTCPTLSBare
	mTCPTLSName
	mTCPTLSSplit
	mTCPSSH
	mUDPPlain
	mUDPDNS
	mUDPNTP
	mUDPQUIC
	mUDPWireGuard
	mUDPSTUN
	mICMPEcho
	mRawIPIP
	mRaw6in4
	mRawGRE
	mRawESP
	mRawFakeTCP
)

// AllowedNames are TLS server names a filter is likely to pass even when
// it blocks the rest: the big hosts on the whitelists seen during the
// shutdowns. One per TLS-name method variant; the first is the default.
var AllowedNames = []string{"www.google.com", "www.microsoft.com", "aparat.com"}

// Catalog is every method, in the order the panel shows them.
var Catalog = buildCatalog()

func buildCatalog() []Method {
	ms := []Method{
		{ID: mTCPPlain, Name: "tcp-plain", Label: "TCP, random bytes", Title: "TCP ساده (بایت تصادفی)", Cat: CatTCP, Port: 443,
			Build:      Build{Mode: "tcpmux", Note: "اتصال TCP بدون شکل خاص"},
			tcpPrelude: func() []byte { return randBytes(16) }},
		{ID: mTCPHTTP, Name: "tcp-http", Label: "TCP, like a web request", Title: "TCP شبیه وب (HTTP)", Cat: CatTCP, Port: 80,
			Build: Build{Mode: "tcpmux"},
			tcpPrelude: func() []byte {
				return []byte("GET / HTTP/1.1\r\nHost: " + AllowedNames[0] + "\r\nUser-Agent: Mozilla/5.0\r\n\r\n")
			}},
		{ID: mTCPTLSBare, Name: "tcp-tls", Label: "TLS without a name", Title: "TLS بدون SNI", Cat: CatTCP, Port: 443,
			Build:      Build{Mode: "tlsmux", Note: "اتصال به IP بدون نام"},
			tcpPrelude: func() []byte { return clientHello("") }},
		{ID: mTCPTLSName, Name: "tcp-tls-sni", Label: "TLS with an allowed name", Title: "TLS با نام مجاز (SNI)", Cat: CatTCP, Port: 443,
			Build:      Build{Mode: "tlsmux", SNI: AllowedNames[0], Note: "TLS + mux با نام مجاز"},
			tcpPrelude: func() []byte { return clientHello(AllowedNames[0]) }},
		{ID: mTCPTLSSplit, Name: "tcp-tls-split", Label: "TLS, allowed name, split", Title: "TLS با نام مجاز، بریده", Cat: CatTCP, Port: 443,
			Build:      Build{Mode: "tlsmux", SNI: AllowedNames[0], Note: "ClientHello در دو تکه"},
			tcpPrelude: func() []byte { return clientHello(AllowedNames[0]) }, tcpSplit: 1},
		{ID: mTCPSSH, Name: "tcp-ssh", Label: "TCP, like SSH", Title: "TCP شبیه SSH", Cat: CatTCP, Port: 22,
			Build:      Build{Mode: "tcpmux"},
			tcpPrelude: func() []byte { return []byte("SSH-2.0-OpenSSH_9.6\r\n") }},

		{ID: mUDPPlain, Name: "udp-plain", Label: "UDP, random bytes", Title: "UDP ساده", Cat: CatUDP, Port: 443,
			Build:     Build{Mode: "obfs", Note: "NeoObfs روی UDP"},
			udpPrefix: func(uint32) []byte { return nil }},
		{ID: mUDPDNS, Name: "udp-dns", Label: "UDP, like DNS", Title: "UDP شبیه DNS", Cat: CatUDP, Port: 53,
			Build:     Build{Mode: "obfs", Carrier: "dns", Note: "NeoObfs با پوشش DNS"},
			udpPrefix: dnsPrefix},
		{ID: mUDPNTP, Name: "udp-ntp", Label: "UDP, like NTP", Title: "UDP شبیه NTP", Cat: CatUDP, Port: 123,
			Build:     Build{Mode: "obfs"},
			udpPrefix: func(uint32) []byte { return ntpPrefix() }},
		{ID: mUDPQUIC, Name: "udp-quic", Label: "UDP, like QUIC", Title: "UDP شبیه QUIC", Cat: CatUDP, Port: 443,
			Build:     Build{Mode: "obfs"},
			udpPrefix: quicPrefix},
		{ID: mUDPWireGuard, Name: "udp-wg", Label: "UDP, like WireGuard", Title: "UDP شبیه WireGuard", Cat: CatUDP, Port: 51820,
			Build:     Build{Mode: "wireguard"},
			udpPrefix: func(uint32) []byte { return wireGuardPrefix() }},
		{ID: mUDPSTUN, Name: "udp-stun", Label: "UDP, like STUN", Title: "UDP شبیه STUN", Cat: CatUDP, Port: 3478,
			Build:     Build{Mode: "obfs"},
			udpPrefix: stunPrefix},

		{ID: mICMPEcho, Name: "icmp", Label: "ICMP with a real payload", Title: "ICMP (محموله‌ی واقعی، نه فقط پینگ)", Cat: CatRaw, Proto: 1,
			Build: Build{Note: "فقط برای سنجش؛ تانلی با ICMP نداریم"}},
		{ID: mRawIPIP, Name: "ipip", Label: "IP-in-IP (proto 4)", Title: "IP-in-IP (پروتکل ۴)", Cat: CatRaw, Proto: 4,
			Build: Build{Mode: "ipip"}},
		{ID: mRaw6in4, Name: "6in4", Label: "6in4 (proto 41)", Title: "6in4 (پروتکل ۴۱)", Cat: CatRaw, Proto: 41,
			Build: Build{Mode: "sit"}},
		{ID: mRawGRE, Name: "gre", Label: "GRE (proto 47)", Title: "GRE (پروتکل ۴۷)", Cat: CatRaw, Proto: 47,
			Build: Build{Mode: "gre"}},
		{ID: mRawESP, Name: "esp", Label: "ESP / IPsec (proto 50)", Title: "ESP/IPsec (پروتکل ۵۰)", Cat: CatRaw, Proto: 50,
			Build: Build{Note: "لایه‌ی رمز IPsec روی تانل"}},
		{ID: mRawFakeTCP, Name: "faketcp", Label: "FakeTCP (raw TCP)", Title: "FakeTCP (سگمنت TCP خام)", Cat: CatRaw, Proto: 6,
			Build: Build{Mode: "obfs", Carrier: "faketcp", Note: "NeoObfs داخل سگمنت TCP"}},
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

// methodByID finds a method by its wire id.
func methodByID(id byte) (Method, bool) {
	for _, m := range Catalog {
		if m.ID == id {
			return m, true
		}
	}
	return Method{}, false
}
