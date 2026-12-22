package manage

import (
	"encoding/base64"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"neotunnel/internal/config"
	"neotunnel/internal/events"
	"neotunnel/internal/forward"
	"neotunnel/internal/instance"
	"neotunnel/internal/obfs"
)

// Mode is a ready-made tunnel stack. The last kind carries the traffic.
type Mode struct {
	Name  string        `json:"name"`
	Title string        `json:"title"`
	Kinds []config.Kind `json:"kinds"`
	Layer int           `json:"layer"`
	Port  bool          `json:"port"`  // can run on a chosen UDP port
	UDP   bool          `json:"udp"`   // always runs on a UDP port
	TCP   bool          `json:"tcp"`   // always runs on a TCP port
	Crypt bool          `json:"crypt"` // encrypted by itself
	Peer  bool          `json:"peer"`  // needs NeoTunnel on the far end
	// Stream modes are connection tunnels (like FRP): each user connection
	// rides a stream of a few long-lived sessions; forwards are relays.
	Stream bool `json:"stream,omitempty"`
}

var modes = []Mode{
	{Name: "6to4", Title: "6to4 (SIT + IPIP6)", Kinds: []config.Kind{config.KindSIT, config.KindIPIP6}, Layer: 3, Port: true},
	{Name: "6to4-gre", Title: "6to4 (SIT + GRE6)", Kinds: []config.Kind{config.KindSIT, config.KindIP6GRE}, Layer: 3, Port: true},
	{Name: "ipip", Title: "IPIP", Kinds: []config.Kind{config.KindIPIP}, Layer: 3, Port: true},
	{Name: "gre", Title: "GRE", Kinds: []config.Kind{config.KindGRE}, Layer: 3, Port: true},
	{Name: "sit", Title: "SIT (IPv6 only)", Kinds: []config.Kind{config.KindSIT}, Layer: 3, Port: true},
	{Name: "wireguard", Title: "WireGuard", Kinds: []config.Kind{config.KindWireGuard}, Layer: 3, Port: true, UDP: true, Crypt: true},
	{Name: "obfs", Title: "NeoObfs", Kinds: []config.Kind{config.KindObfs}, Layer: 3, Port: true, UDP: true, Crypt: true, Peer: true},
	{Name: "gretap", Title: "GRETAP (L2)", Kinds: []config.Kind{config.KindGRETAP}, Layer: 2, Port: true},
	{Name: "vxlan", Title: "VXLAN (L2)", Kinds: []config.Kind{config.KindVXLAN}, Layer: 2, Port: true, UDP: true},
	{Name: "geneve", Title: "GENEVE (L2)", Kinds: []config.Kind{config.KindGENEVE}, Layer: 2, Port: true, UDP: true},
	{Name: "l2tpv3", Title: "L2TPv3 (L2)", Kinds: []config.Kind{config.KindL2TPv3}, Layer: 2, Port: true},
	// TCP is the last resort for paths that pass neither UDP nor raw IP.
	{Name: "tcp", Title: "TCP", Kinds: []config.Kind{config.KindTCP}, Layer: 3, Port: true, TCP: true, Peer: true},
	{Name: "eoip", Title: "EoIP (L2)", Kinds: []config.Kind{config.KindEoIP}, Layer: 2, Port: true},
	{Name: "tcpmux", Title: "TCP + mux", Kinds: []config.Kind{config.KindStreamTCP}, Port: true, TCP: true, Peer: true, Stream: true},
	{Name: "tlsmux", Title: "TLS + mux", Kinds: []config.Kind{config.KindStreamTLS}, Port: true, TCP: true, Crypt: true, Peer: true, Stream: true},
}

func Modes() []Mode { return modes }

func ModeNames() []string {
	out := make([]string, len(modes))
	for i, m := range modes {
		out[i] = m.Name
	}
	return out
}

func LookupMode(name string) (Mode, error) {
	for _, m := range modes {
		if m.Name == name {
			return m, nil
		}
	}
	return Mode{}, fmt.Errorf("unknown mode %q (choose: %s)", name, strings.Join(ModeNames(), ", "))
}

// Settings are a tunnel's advanced options. Zero values mean automatic.
type Settings struct {
	MTU       int    `json:"mtu,omitempty"`       // the user-facing tunnel's MTU
	MTUProbe  bool   `json:"mtu_probe,omitempty"` // size from the measured path MTU
	TTL       uint8  `json:"ttl,omitempty"`
	NoDF      bool   `json:"no_df,omitempty"`     // path MTU discovery off: let the path fragment oversized packets
	IgnoreDF  bool   `json:"ignore_df,omitempty"` // GRE, GRETAP: fragment them even when the inner packet sets DF
	DSCP      uint8  `json:"dscp,omitempty"`      // outer DSCP class, 0 = inherit
	Encrypt   string `json:"encrypt,omitempty"`   // IPsec cipher on the bottom tunnel, or config.EncryptAuto
	Padding   int    `json:"padding,omitempty"`   // NeoObfs
	Keepalive int    `json:"keepalive,omitempty"` // WireGuard / NeoObfs
	PeerKey   string `json:"peer_key,omitempty"`  // WireGuard far end not run by NeoTunnel
	// TunnelID is EoIP's tunnel id (nil = derived from the name); it must
	// match a MikroTik far end's tunnel-id.
	TunnelID *uint16 `json:"tunnel_id,omitempty"`
	// Profile: lean, balanced ("") or max; see config.ProfileMax.
	Profile string `json:"profile,omitempty"`
	// Lanes runs the tunnel on this many parallel GRE tunnels (0 or 1 = one,
	// up to config.MaxLanes), so its flows spread over CPU cores.
	Lanes int `json:"lanes,omitempty"`
	// Connection tunnels: the server it was made on listens and the far one
	// connects (Reverse, like FRP), the TLS server name, and how many
	// sessions run at once (0 = by profile).
	Reverse bool   `json:"reverse,omitempty"`
	SNI     string `json:"sni,omitempty"`
	Conns   int    `json:"conns,omitempty"`
	// NeoObfs: Carrier "dns" sends its packets as DNS queries to port 53
	// ("" = plain UDP), and FEC "K:M" follows every K packets with M parity
	// packets ("" = off).
	Carrier string `json:"carrier,omitempty"`
	FEC     string `json:"fec,omitempty"`
}

// obfsExtras checks a NeoObfs tunnel's carrier and FEC against its kind and
// the far server's version.
func obfsExtras(st *config.State, kind config.Kind, peer string, s Settings) error {
	if s.Carrier == "" && s.FEC == "" {
		return nil
	}
	if kind != config.KindObfs {
		return fmt.Errorf("the DNS carrier and FEC are NeoObfs options; choose NeoObfs (or protection \"Obfuscate\")")
	}
	if p, ok := st.Peer(peer); ok && p.Paired() && !p.ObfsCarrier {
		return fmt.Errorf("%s runs an older NeoTunnel without the DNS carrier and FEC; update it first", peer)
	}
	if p, ok := st.Peer(peer); ok && p.Paired() && s.Carrier == config.CarrierFakeTCP && !p.ObfsFakeTCP {
		return fmt.Errorf("%s runs an older NeoTunnel without the FakeTCP carrier; update it first", peer)
	}
	return nil
}

// pmtuFlags are the path MTU discovery flags a tunnel of kind k keeps: kinds
// that have no outer DF bit to clear drop them.
func pmtuFlags(k config.Kind, noDF, ignoreDF bool) (bool, bool, error) {
	if ignoreDF && !config.IgnoreDFKinds(k) {
		return false, false, fmt.Errorf("only GRE and GRETAP over IPv4 can ignore the DF bit; %s can't", k)
	}
	if !config.PMTUKinds(k) {
		return false, false, nil
	}
	return noDF, ignoreDF, nil
}

// normalize spells the defaults the way they are stored.
func (s *Settings) normalize() {
	s.Carrier = strings.ToLower(strings.TrimSpace(s.Carrier))
	if s.Carrier == "udp" {
		s.Carrier = ""
	}
	s.FEC = strings.TrimSpace(s.FEC)
	if s.FEC == "off" || s.FEC == "0" {
		s.FEC = ""
	}
}

func (s Settings) validate() error {
	if !config.ValidProfile(s.Profile) {
		return fmt.Errorf("profile must be lean, balanced or max")
	}
	if s.Lanes < 0 || s.Lanes > config.MaxLanes {
		return fmt.Errorf("lanes must be 1-%d", config.MaxLanes)
	}
	if s.Conns < 0 || s.Conns > config.MaxStreamConns {
		return fmt.Errorf("sessions must be 1-%d", config.MaxStreamConns)
	}
	if s.SNI != "" && !validSNI(s.SNI) {
		return fmt.Errorf("server name %q is not a domain name", s.SNI)
	}
	if s.MTU != 0 && (s.MTU < 576 || s.MTU > 9000) {
		return fmt.Errorf("MTU must be between 576 and 9000")
	}
	if s.Encrypt != "" && s.Encrypt != config.EncryptAuto {
		if _, err := config.LookupCipher(s.Encrypt); err != nil {
			return err
		}
	}
	if s.IgnoreDF && !s.NoDF {
		return fmt.Errorf("ignoring DF needs path MTU discovery off")
	}
	if s.Padding < 0 || s.Padding > 255 {
		return fmt.Errorf("padding must be 0-255 bytes")
	}
	if s.DSCP > 63 {
		return fmt.Errorf("DSCP must be 0-63")
	}
	if s.Keepalive < -1 || s.Keepalive > 3600 {
		return fmt.Errorf("keepalive must be -1 (off), 0 (default) or up to 3600 seconds")
	}
	if s.PeerKey != "" {
		if b, err := base64.StdEncoding.DecodeString(s.PeerKey); err != nil || len(b) != 32 {
			return fmt.Errorf("peer key must be a WireGuard public key (base64, 32 bytes)")
		}
	}
	if s.Carrier != "" && s.Carrier != config.CarrierDNS && s.Carrier != config.CarrierFakeTCP {
		return fmt.Errorf("carrier must be udp (empty), dns or faketcp")
	}
	if _, _, err := obfs.ParseFEC(s.FEC); err != nil {
		return err
	}
	return nil
}

// TunnelRequest creates a tunnel to a managed peer or an unmanaged endpoint.
type TunnelRequest struct {
	Peer   string `json:"peer,omitempty"`
	Remote string `json:"remote,omitempty"` // unmanaged far end (e.g. a MikroTik)
	Mode   string `json:"mode"`
	Name   string `json:"name,omitempty"`
	// Port is the UDP port the tunnel runs on (0 = native protocol; UDP
	// kinds then use their standard or a free port).
	Port uint16 `json:"port,omitempty"`
	// Obfs runs the tunnel over a NeoObfs layer (encrypted, obfuscated UDP).
	Obfs bool `json:"obfs,omitempty"`
	// WireGuard runs an Ethernet (layer 2) tunnel over a WireGuard layer:
	// encrypted at the kernel's speed and carried in UDP, for a path that
	// drops IPsec's ESP (protocol 50) or GRE.
	WireGuard bool `json:"wireguard,omitempty"`
	// Underlay "ipv6" runs the tunnel between the two servers' IPv6
	// addresses (Local6 here, Remote6 there) instead of IPv4: GRE, IPIP and
	// SIT become their IPv6 forms, UDP kinds simply use IPv6.
	Underlay string `json:"underlay,omitempty"`
	Local6   string `json:"local6,omitempty"`
	Remote6  string `json:"remote6,omitempty"`
	Settings
	PoolChoice
	// Optional forward created together with the tunnel.
	Forward      string `json:"forward,omitempty"`
	ForwardTo    uint16 `json:"forward_to,omitempty"`
	Proto        string `json:"proto,omitempty"`
	ForwardMode  string `json:"forward_mode,omitempty"`
	ProxyVersion int    `json:"proxy_version,omitempty"`
	// ForwardPublic delivers the forward at the far server's public address
	// (see config.Forward.Public).
	ForwardPublic bool `json:"forward_public,omitempty"`
	// QueueMbit starts the tunnel with its smart queue at this rate (0 =
	// off; see config.Tunnel.QueueMbit), as the wizard's gaming mode does.
	QueueMbit int `json:"queue_mbit,omitempty"`
}

// CreateTunnel builds the mode's stack (carrier first) and its forward.
func CreateTunnel(req TunnelRequest) (config.Tunnel, Change, error) {
	req.Settings.normalize()
	if m, err := LookupMode(req.Mode); err == nil && m.Stream && req.ForwardMode != config.ForwardSocks {
		// A connection tunnel has no inner address: its forwards are relays.
		req.ForwardMode, req.Proto = config.ForwardRelay, "tcp"
	}
	if req.Forward != "" {
		if req.Proto == "" && req.ForwardMode == config.ForwardRelay {
			req.Proto = "tcp"
		}
		if _, err := forward.ParsePorts(req.Forward); err != nil {
			return config.Tunnel{}, Change{}, err
		}
		if err := config.ValidForwardMode(req.ForwardMode, req.ProxyVersion, req.Proto); err != nil {
			return config.Tunnel{}, Change{}, err
		}
	}
	st, err := Node()
	if err != nil {
		return config.Tunnel{}, Change{}, err
	}
	name, defs, err := PlanTunnel(st, req)
	if err != nil {
		return config.Tunnel{}, Change{}, err
	}
	var peers []string
	if req.Peer != "" {
		peers = []string{req.Peer}
	}
	st, ch, err := Commit(peers, func(s *config.State) error {
		for i := range defs {
			if usedNames(s)[defs[i].Name] {
				return fmt.Errorf("tunnel %q already exists", defs[i].Name)
			}
			if err := s.Allocate(&defs[i]); err != nil {
				return err
			}
			s.Tunnels = append(s.Tunnels, defs[i])
		}
		if req.Forward != "" {
			proto := req.Proto
			if proto == "" {
				proto = "both"
			}
			if err := portsFree(s, req.Forward, proto, ""); err != nil {
				return err
			}
			if t, ok := s.Tunnel(name); ok && req.ForwardMode != config.ForwardSocks {
				if err := checkOwnPorts(s, ForwardRequest{Ports: req.Forward, To: req.ForwardTo}, *t); err != nil {
					return err
				}
				if req.ForwardPublic {
					if err := checkPublic(s, req.ForwardMode, *t); err != nil {
						return err
					}
				}
			}
			s.Forwards = append(s.Forwards, config.Forward{Node: s.Self, Tunnel: name, Proto: proto, Ports: req.Forward,
				To: req.ForwardTo, Mode: req.ForwardMode, ProxyVersion: req.ProxyVersion,
				Public: req.ForwardPublic && req.ForwardMode != config.ForwardSocks})
			if t, ok := s.Tunnel(name); ok {
				relaySecret(s, t, req.ForwardMode)
			}
		}
		return nil
	})
	if err != nil {
		return config.Tunnel{}, Change{}, err
	}
	t, _ := st.Tunnel(name)
	events.Add(events.Event{Tunnel: t.Name, Kind: events.Created, Detail: string(t.Kind)})
	return *t, ch, nil
}

// under6 maps a stack to its IPv6-underlay form.
func under6(kinds []config.Kind) ([]config.Kind, error) {
	if len(kinds) > 1 && kinds[0] == config.KindSIT {
		return nil, fmt.Errorf("6to4 is IPv6 carried over IPv4; over IPv6 pick GRE, IPIP or a UDP kind")
	}
	out := append([]config.Kind(nil), kinds...)
	switch out[0] {
	case config.KindGRE:
		out[0] = config.KindIP6GRE
	case config.KindGRETAP:
		out[0] = config.KindIP6GRETAP
	case config.KindIPIP:
		out[0] = config.KindIPIP6
	case config.KindSIT:
		out[0] = config.KindIP6IP6
	}
	return out, nil
}

// PlanTunnel checks a request and returns the tunnels it creates, bottom
// first, with names but not yet allocated or saved.
func PlanTunnel(st *config.State, req TunnelRequest) (string, []config.Tunnel, error) {
	mode, err := LookupMode(req.Mode)
	if err != nil {
		return "", nil, err
	}
	if err := req.Settings.validate(); err != nil {
		return "", nil, err
	}
	var local6, remote6 netip.Addr
	if v6 := req.Underlay == "ipv6"; v6 {
		local6, err = netip.ParseAddr(req.Local6)
		if err != nil || !local6.Is6() || local6.Is4In6() {
			return "", nil, fmt.Errorf("give this server's IPv6 address for an IPv6 underlay")
		}
		remote6, err = netip.ParseAddr(req.Remote6)
		if err != nil || !remote6.Is6() || remote6.Is4In6() {
			return "", nil, fmt.Errorf("give the far end's IPv6 address for an IPv6 underlay")
		}
	} else if req.Underlay != "" && req.Underlay != "ipv4" {
		return "", nil, fmt.Errorf("underlay must be ipv4 or ipv6")
	}
	if req.Remote != "" {
		switch {
		case mode.Peer || req.Obfs || req.WireGuard:
			what := mode.Title
			if req.Obfs {
				what = "NeoObfs"
			} else if req.WireGuard {
				what = "a WireGuard layer"
			}
			return "", nil, fmt.Errorf("%s needs NeoTunnel on the far end; choose a managed server", what)
		case req.Encrypt != "":
			return "", nil, fmt.Errorf("IPsec keys come from NeoTunnel on both ends; for a router use WireGuard instead")
		case req.ForwardMode == config.ForwardTransparent:
			return "", nil, fmt.Errorf("transparent forwarding needs NeoTunnel on the far end to route replies back")
		case req.ForwardMode == config.ForwardRelay:
			return "", nil, fmt.Errorf("relay mode needs NeoTunnel on the far end to accept the connections")
		}
	}
	if req.Obfs && mode.TCP {
		return "", nil, fmt.Errorf("NeoObfs is UDP; it can't run under a TCP tunnel")
	}
	if req.WireGuard {
		switch {
		case req.Obfs:
			return "", nil, fmt.Errorf("choose one layer: NeoObfs or WireGuard")
		case mode.Layer != 2:
			return "", nil, fmt.Errorf("a WireGuard layer is for Ethernet (layer 2) tunnels; for IP traffic use WireGuard itself")
		}
		req.Encrypt = "" // WireGuard encrypts; IPsec on top only costs speed
	}
	if mode.Stream {
		if req.Peer == "" {
			return "", nil, fmt.Errorf("%s needs NeoTunnel on the far end; choose a managed server", mode.Title)
		}
		if p, ok := st.Peer(req.Peer); ok && p.Paired() && !p.StreamTunnels {
			return "", nil, fmt.Errorf("%s runs an older NeoTunnel without connection tunnels; update it first", req.Peer)
		}
		if req.Encrypt == config.EncryptAuto {
			req.Encrypt = "" // a connection tunnel's cipher doesn't step
		}
	}
	if req.Obfs && mode.Crypt && mode.Name != "wireguard" {
		req.Obfs = false // already encrypted; a second layer only costs speed
	}
	// WireGuard over NeoObfs is kept: on a path whose DPI knows WireGuard's
	// handshake, the NeoObfs layer hides it (its port is the outer one; the
	// WireGuard layer gets a port of its own inside, see NewTunnel).
	auto := req.Encrypt == config.EncryptAuto && !mode.Crypt && !req.Obfs && !req.WireGuard
	if req.Encrypt == config.EncryptAuto {
		req.Encrypt = "" // the first step of automatic encryption
	}
	name := req.Name
	if name == "" {
		name = FreeName(st)
	}
	kinds := mode.Kinds
	if local6.IsValid() {
		if kinds, err = under6(kinds); err != nil {
			return "", nil, err
		}
	}
	if req.Obfs {
		kinds = append([]config.Kind{config.KindObfs}, kinds...)
	}
	if req.WireGuard {
		kinds = append([]config.Kind{config.KindWireGuard}, kinds...)
	}
	if len(kinds) > 1 && len(name) > 8 {
		return "", nil, fmt.Errorf("name %q is too long for a stacked tunnel (max 8 characters)", name)
	}
	bottomKind, _ := config.LookupKind(kinds[0])
	if err := obfsExtras(st, kinds[0], req.Peer, req.Settings); err != nil {
		return "", nil, err
	}
	port := req.Port
	if port == 0 && req.Carrier == config.CarrierDNS {
		port = config.DNSPort
	}
	if port == 0 && (bottomKind.UDP || bottomKind.TCP) && bottomKind.Kind != config.KindVXLAN && bottomKind.Kind != config.KindGENEVE {
		port = FreePort(st, bottomKind.Kind, req.Peer)
	}

	var defs []config.Tunnel
	over := ""
	for i, k := range kinds {
		n := name
		switch {
		case i == len(kinds)-1:
		case k == config.KindObfs:
			n = name + "-o"
		case k == config.KindWireGuard:
			n = name + "-w"
		default:
			n = name + "-6" // carrier
		}
		opts := TunnelOpts{Kind: string(k), Peer: req.Peer, Remote: req.Remote, PoolChoice: req.PoolChoice, stacked: i > 0}
		if i == 0 {
			opts.Port = port // the port belongs to the outer tunnel
			if k == config.KindObfs {
				// Its port checks depend on it: the DNS carrier minds only
				// what listens on its own address.
				opts.Carrier = req.Carrier
			}
		}
		t, err := NewTunnel(st, n, opts)
		if err != nil {
			return "", nil, err
		}
		if over != "" {
			t.Over = over
			t.Sides[0].Endpoint, t.Sides[1].Endpoint = "", ""
		}
		if i == 0 && local6.IsValid() {
			if ki, _ := config.LookupKind(k); ki.FOU && port != 0 {
				return "", nil, fmt.Errorf("a UDP port (FOU) needs an IPv4 underlay; over IPv6 run %s without a port", k)
			}
			t.Sides[0].Endpoint, t.Sides[1].Endpoint = local6.String(), remote6.String()
		}
		if i == 0 {
			t.MTUProbe, t.TTL, t.Keepalive, t.Padding, t.PeerKey = req.MTUProbe, req.TTL, req.Keepalive, req.Padding, req.PeerKey
			t.Carrier, t.FEC = req.Carrier, req.FEC
			t.DSCP = req.DSCP
			if t.NoDF, t.IgnoreDF, err = pmtuFlags(k, req.NoDF, req.IgnoreDF); err != nil {
				return "", nil, err
			}
			ki, _ := config.LookupKind(k)
			if !ki.Encrypted {
				t.Encrypt = req.Encrypt
			}
		}
		if k == config.KindEoIP {
			t.TunnelID = req.TunnelID
			if err := checkTunnelID(t); err != nil {
				return "", nil, err
			}
		}
		over = n
		defs = append(defs, t)
	}
	top := &defs[len(defs)-1]
	if mode.Stream {
		top.Reverse, top.SNI, top.Conns = req.Reverse, req.SNI, req.Conns
		if top.Kind != config.KindStreamTLS {
			top.SNI = ""
		}
		auto = false
	}
	top.Mode, top.MTU, top.Profile = mode.Name, req.MTU, profileOf(req.Profile)
	top.AutoEncrypt = auto
	if req.QueueMbit < 0 || req.QueueMbit > 100_000 {
		return "", nil, fmt.Errorf("smart queue rate must be 0 (off) to 100000 Mbit/s")
	}
	if !mode.Stream {
		top.QueueMbit = req.QueueMbit // a connection tunnel has no interface to queue on
	}
	top.Lanes = lanesOf(req.Lanes)
	if err := checkLanes(*top); err != nil {
		return "", nil, err
	}
	return name, defs, nil
}

// UpdateTunnel changes a tunnel's advanced settings. They land on the right
// layer of a stack: MTU on the tunnel itself, everything about the outer
// packets on the bottom one. Port changes the bottom tunnel's UDP port
// (0 keeps it).
func UpdateTunnel(name string, set Settings, port uint16) (Change, error) {
	set.normalize()
	if err := set.validate(); err != nil {
		return Change{}, err
	}
	st, err := Node()
	if err != nil {
		return Change{}, err
	}
	t, ok := st.Tunnel(name)
	if !ok {
		return Change{}, fmt.Errorf("unknown tunnel %q", name)
	}
	stack := Stack(st, name)
	bottom, _ := st.Tunnel(stack[0])
	// Automatic encryption's NeoObfs layer goes away with it: what the choice
	// lands on is the tunnel above the layer.
	auto := set.Encrypt == config.EncryptAuto
	dropLayer := !auto && bottom.AutoLayer && len(stack) > 1
	if dropLayer {
		if port == bottom.Port {
			port = 0 // the layer's port, which goes with it
		}
		bottom, _ = st.Tunnel(stack[1])
	}
	bk, _ := config.LookupKind(bottom.Kind)
	if set.Carrier != bottom.Carrier || set.FEC != bottom.FEC {
		if err := obfsExtras(st, bottom.Kind, bottom.Sides[1].Node, set); err != nil {
			return Change{}, err
		}
	}
	if port == 0 && set.Carrier == config.CarrierDNS && bottom.Carrier != config.CarrierDNS {
		port = config.DNSPort // DNS goes to port 53
	}
	if auto && bk.Encrypted && !bottom.AutoLayer {
		auto = false
		set.Encrypt = ""
	}
	if set.Encrypt != "" && !auto && bk.Encrypted {
		set.Encrypt = ""
	}
	if set.Encrypt != "" && bottom.Sides[1].Node == "" && !dropLayer {
		return Change{}, fmt.Errorf("IPsec needs NeoTunnel on the far end")
	}
	noDF, ignoreDF, err := pmtuFlags(bottom.Kind, set.NoDF, set.IgnoreDF)
	if err != nil {
		return Change{}, err
	}
	if t.Kind == config.KindEoIP {
		c := *t
		c.TunnelID = set.TunnelID
		if t.Name == bottom.Name && port != 0 {
			c.Port = port
		}
		if err := checkTunnelID(c); err != nil {
			return Change{}, err
		}
	}
	lc := *t
	lc.Lanes = lanesOf(set.Lanes)
	if err := checkLanes(lc); err != nil {
		return Change{}, err
	}
	if port != 0 && port != bottom.Port {
		if !bk.CanUsePort() {
			return Change{}, fmt.Errorf("%s cannot run on a UDP port", bottom.Kind)
		}
		if err := portAvailable(st, port, bottom.Name); err != nil {
			return Change{}, err
		}
		me, _ := bottom.SideOf(st.Self)
		if err := portTaken(st, config.Tunnel{Kind: bottom.Kind, Carrier: set.Carrier}.PortProto(), port, bottom.Sides[1-me].Node, set.Carrier == config.CarrierDNS); err != nil {
			return Change{}, err
		}
	}
	_, ch, err := Commit(st.PeersOf(*t), func(s *config.State) error {
		var b *config.Tunnel
		var ok bool
		if dropLayer {
			b, ok = dropAutoLayer(s, stack[0], stack[1])
		} else {
			b, ok = s.Tunnel(stack[0])
		}
		top, ok2 := s.Tunnel(name)
		if !ok || !ok2 {
			return fmt.Errorf("tunnel %q changed meanwhile", name)
		}
		top.MTU, top.Profile = set.MTU, profileOf(set.Profile)
		top.Lanes = lanesOf(set.Lanes)
		top.AutoEncrypt = auto
		b.MTUProbe, b.TTL = set.MTUProbe, set.TTL
		if !auto {
			b.Encrypt = set.Encrypt
		}
		// A layer that automatic encryption added doesn't hold these flags.
		if !b.AutoLayer {
			b.NoDF, b.IgnoreDF = noDF, ignoreDF
		}
		b.DSCP = set.DSCP
		b.Keepalive, b.Padding = set.Keepalive, set.Padding
		if b.Kind == config.KindObfs {
			b.Carrier, b.FEC = set.Carrier, set.FEC
		}
		if b.Kind == config.KindWireGuard {
			b.PeerKey = set.PeerKey
		}
		if b.Kind == config.KindObfs {
			// Saving is when an older tunnel moves to the faster cipher.
			b.ObfsAES = obfsAES(s, b.Sides[1].Node)
		}
		if top.Kind == config.KindEoIP {
			top.TunnelID = set.TunnelID
		}
		if top.IsStream() {
			top.Reverse, top.Conns = set.Reverse, set.Conns
			if top.Kind == config.KindStreamTLS {
				top.SNI = set.SNI
			}
		}
		if port != 0 {
			b.Port = port
		}
		if b.NeedsSecret() && b.Secret == "" {
			b.Secret = config.NewSecret()
		}
		return nil
	})
	if err == nil {
		events.Add(events.Event{Tunnel: name, Kind: events.Changed, Detail: "settings"})
	}
	return ch, err
}

// SettingsOf returns a tunnel's current settings and bottom port.
func SettingsOf(st *config.State, name string) (Settings, uint16) {
	stack := Stack(st, name)
	ts, _ := st.Effective()
	find := func(n string) config.Tunnel {
		for _, t := range ts {
			if t.Name == n {
				return t
			}
		}
		return config.Tunnel{}
	}
	top, b := find(name), find(stack[0])
	s := Settings{MTU: top.MTU, MTUProbe: b.MTUProbe, TTL: b.TTL, NoDF: b.NoDF, IgnoreDF: b.IgnoreDF, DSCP: b.DSCP, Encrypt: b.Encrypt,
		Padding: b.Padding, Keepalive: b.Keepalive, PeerKey: b.PeerKey, TunnelID: top.TunnelID, Profile: top.Profile, Lanes: top.Lanes,
		Reverse: top.Reverse, SNI: top.SNI, Conns: top.Conns, Carrier: b.Carrier, FEC: b.FEC}
	if top.AutoEncrypt {
		s.Encrypt = config.EncryptAuto
	}
	return s, b.Port
}

// TunnelOpts describes a single tunnel of any kind.
type TunnelOpts struct {
	Kind, Peer, Remote, Over string
	MTU                      int
	Port                     uint16
	VNI                      uint32
	Settings
	PoolChoice
	// stacked: the tunnel will run over another one of the same request, on
	// its inner addresses, so it cannot clash with tunnels on public ones.
	stacked bool
}

// reservedPorts can't be used as tunnel ports.
var reservedPorts = map[uint16]string{uint16(instance.Current().LegacyAgentPort): "neotunnel agent", uint16(instance.Current().ProbePort): "neotunnel tests", 22: "SSH"}

func portAvailable(st *config.State, port uint16, self string) error {
	if what, bad := reservedPorts[port]; bad {
		return fmt.Errorf("port %d is reserved for %s", port, what)
	}
	if st.Panel != nil && int(port) == st.Panel.Port {
		return fmt.Errorf("port %d is the panel's port", port)
	}
	for _, p := range st.AgentPorts() {
		if int(port) == p {
			return fmt.Errorf("port %d is reserved for neotunnel agent", port)
		}
	}
	if other := portUser(st, port); other != "" && other != self {
		return fmt.Errorf("port %d is already used by tunnel %s", port, other)
	}
	for _, o := range siblingStates() {
		if o.st.Panel != nil && int(port) == o.st.Panel.Port {
			return fmt.Errorf("port %d is the panel of %s", port, o.what)
		}
		if other := portUser(o.st, port); other != "" {
			return fmt.Errorf("port %d is used by tunnel %s of %s", port, other, o.what)
		}
	}
	return nil
}

// NewTunnel validates and builds one tunnel definition from this node to a
// peer or remote endpoint (not yet saved).
func NewTunnel(st *config.State, name string, o TunnelOpts) (config.Tunnel, error) {
	if err := config.ValidName(name); err != nil {
		return config.Tunnel{}, err
	}
	kind := config.Kind(strings.ToLower(o.Kind))
	ki, err := config.LookupKind(kind)
	if err != nil {
		return config.Tunnel{}, err
	}
	o.Settings.normalize()
	if err := o.Settings.validate(); err != nil {
		return config.Tunnel{}, err
	}
	t := config.Tunnel{Name: name, Kind: kind, Over: o.Over, MTU: o.MTU, Port: o.Port, VNI: o.VNI,
		MTUProbe: o.MTUProbe, TTL: o.TTL, DSCP: o.DSCP, Encrypt: o.Encrypt, Padding: o.Padding, Keepalive: o.Keepalive, PeerKey: o.PeerKey}
	if t.NoDF, t.IgnoreDF, err = pmtuFlags(kind, o.NoDF, o.IgnoreDF); err != nil {
		return t, err
	}
	if t.Pool4, t.Pool6, err = o.PoolChoice.ranges(st); err != nil {
		return t, err
	}
	if o.MTU == 0 {
		t.MTU = o.Settings.MTU
	}
	if t.Encrypt == config.EncryptAuto {
		t.Encrypt, t.AutoEncrypt = "", !ki.Encrypted
	}
	if kind == config.KindObfs {
		t.ObfsAES = obfsAES(st, o.Peer)
		t.Carrier, t.FEC = o.Carrier, o.FEC
	}
	if err := obfsExtras(st, kind, o.Peer, o.Settings); err != nil {
		return t, err
	}
	if ki.Encrypted {
		t.Encrypt = ""
	}
	if kind == config.KindEoIP {
		t.TunnelID = o.TunnelID
	} else if o.TunnelID != nil {
		return t, fmt.Errorf("a tunnel id is only for EoIP")
	}
	if o.Port != 0 {
		if !ki.CanUsePort() {
			return t, fmt.Errorf("%s cannot run on a UDP port", kind)
		}
		if err := portAvailable(st, o.Port, ""); err != nil {
			return t, err
		}
		if err := portTaken(st, t.PortProto(), o.Port, o.Peer, t.Carrier == config.CarrierDNS); err != nil {
			return t, err
		}
	} else if (ki.UDP || ki.TCP) && kind != config.KindVXLAN && kind != config.KindGENEVE && o.Over == "" {
		t.Port = FreePort(st, kind, o.Peer)
		if t.Carrier == config.CarrierDNS && portAvailable(st, config.DNSPort, "") == nil {
			t.Port = config.DNSPort // DNS goes to port 53
		}
	}
	self := config.Side{Node: st.Self, Endpoint: st.Address}
	switch {
	case o.Peer != "" && o.Remote != "":
		return t, fmt.Errorf("choose a managed server or a remote IP, not both")
	case o.Peer != "":
		p, ok := st.Peer(o.Peer)
		if !ok {
			return t, fmt.Errorf("unknown server %q", o.Peer)
		}
		t.Sides = [2]config.Side{self, {Node: p.Name, Endpoint: p.Address}}
	case o.Remote != "":
		if _, err := netip.ParseAddr(o.Remote); err != nil {
			return t, fmt.Errorf("remote must be an IP: %w", err)
		}
		if ki.NeedsPeer {
			return t, fmt.Errorf("%s needs NeoTunnel on the far end", kind)
		}
		if t.Encrypt != "" || t.AutoEncrypt {
			return t, fmt.Errorf("IPsec needs NeoTunnel on the far end")
		}
		t.Sides = [2]config.Side{self, {Endpoint: o.Remote}}
	default:
		return t, fmt.Errorf("choose a server or a remote IP")
	}
	if t.Port != 0 && st.PeerTakes(t, t.Port, ki.TCP) {
		return t, fmt.Errorf("port %d is already used on %s by another main server's tunnel; pick another", t.Port, t.Sides[1].Node)
	}
	if err := checkTunnelID(t); err != nil {
		return t, err
	}
	if err := checkPoolAddrs(t); err != nil {
		return t, err
	}
	t.Lanes = lanesOf(o.Lanes)
	if err := checkLanes(t); err != nil {
		return t, err
	}
	if other := keylessConflict(st, t); other != "" && !o.stacked {
		return t, fmt.Errorf("tunnel %s already runs %s between these two servers and the kernel allows only one, even on a UDP port: pick GRE, GENEVE or another kind", other, kind)
	}
	if ki.Stream {
		t.Reverse, t.Conns = o.Reverse, o.Conns
		if kind == config.KindStreamTLS {
			t.SNI = o.SNI
		}
		if o.Remote != "" {
			return t, fmt.Errorf("%s needs NeoTunnel on the far end", kind)
		}
		if p, ok := st.Peer(o.Peer); ok && p.Paired() && !p.StreamTunnels {
			return t, fmt.Errorf("%s runs an older NeoTunnel without connection tunnels; update it first", o.Peer)
		}
	}
	if ki.Stream && o.Over != "" {
		return t, fmt.Errorf("a connection tunnel runs between the servers' public addresses, not over another tunnel")
	}
	if o.Over != "" {
		parent, ok := st.Tunnel(o.Over)
		if !ok {
			return t, fmt.Errorf("unknown tunnel %q to run over", o.Over)
		}
		if parent.Sides[1].Node != t.Sides[1].Node || parent.Sides[1].Endpoint != t.Sides[1].Endpoint {
			return t, fmt.Errorf("tunnel %s goes to a different server", o.Over)
		}
		// The underlay comes from the parent's inner addresses.
		t.Sides[0].Endpoint, t.Sides[1].Endpoint = "", ""
		t.Encrypt, t.MTUProbe = "", false
	}
	return t, nil
}

// checkTunnelID rejects an EoIP tunnel id too large for raw EoIPv6's 12
// bits, judging the underlay by the far end's address. Over another tunnel
// the family is known only once subnets are allocated, so rendering checks.
func checkTunnelID(t config.Tunnel) error {
	if t.TunnelID == nil || t.Over != "" {
		return nil
	}
	a, err := netip.ParseAddr(t.Sides[1].Endpoint)
	if err != nil {
		return nil
	}
	if limit := config.EoIPMaxID(a.Unmap().Is6(), t.Port != 0); *t.TunnelID > limit {
		return fmt.Errorf("EoIPv6 without a port carries a 12-bit tunnel id: choose 0-%d", limit)
	}
	return nil
}

// keylessConflict reports a tunnel the kernel can't tell apart from t: SIT,
// IPIP and ip6tnl tunnels have no key, so only one of each type may run
// between the same two addresses, whether or not it runs on a UDP port.
func keylessConflict(st *config.State, t config.Tunnel) string {
	group := func(k config.Kind) string {
		switch k {
		case config.KindSIT, config.KindIPIP:
			return string(k)
		case config.KindIPIP6, config.KindIP6IP6:
			return "ip6tnl"
		}
		return ""
	}
	g := group(t.Kind)
	if g == "" || t.Over != "" {
		return ""
	}
	ts, _ := st.Effective()
	for _, o := range ts {
		if o.Name != t.Name && o.Over == "" && group(o.Kind) == g &&
			((o.Sides[1].Endpoint == t.Sides[1].Endpoint && o.Sides[0].Endpoint == t.Sides[0].Endpoint) ||
				(o.Sides[0].Endpoint == t.Sides[1].Endpoint && o.Sides[1].Endpoint == t.Sides[0].Endpoint)) {
			return o.Name
		}
	}
	return ""
}

// portUser returns the tunnel on this node already running on port.
func portUser(st *config.State, port uint16) string {
	ts, _ := st.Effective()
	for _, t := range ts {
		if t.Port == port {
			return t.Name
		}
	}
	return ""
}

// FreePort picks an unused UDP (or TCP) port for a kind that always needs
// one, also free on peer ("" = none) as far as it reports, and clear of
// what other programs and forwards use at either end.
func FreePort(st *config.State, kind config.Kind, peer string) uint16 {
	ki, _ := config.LookupKind(kind)
	to := config.Tunnel{Sides: [2]config.Side{{Node: peer}}}
	if ki.Stream {
		// A connection tunnel's port is random, like its fallback ports.
		if ps := st.NewRelayPorts(to, 1); len(ps) == 1 {
			return ps[0]
		}
	}
	in := instance.Current()
	start := uint16(in.WGPort)
	switch kind {
	case config.KindObfs:
		start = uint16(in.ObfsPort)
	case config.KindTCP:
		start = uint16(in.TCPPort)
	}
	proto := "udp"
	if ki.TCP {
		proto = "tcp"
	}
	// Ports X-UI or another program listens on, and forwarded ones, at
	// either end (see takenPorts).
	taken := takenPorts(st, peer)
	for p := start; p < 65000; p++ {
		free := portAvailable(st, p, "") == nil && !st.PeerTakes(to, p, ki.TCP) && !config.Taken(taken, to, config.PortKey(proto, p))
		if free && kind == config.KindObfs {
			// NeoObfs' FakeTCP carrier runs on the TCP port of that number: a
			// port free for both lets the carrier change in place.
			free = !st.PeerTakes(to, p, true) && !config.Taken(taken, to, config.PortKey("tcp", p))
		}
		if free {
			return p
		}
	}
	return start
}

// FreeName returns the first unused default tunnel name (t1, t2, ...): one
// that neither this node's tunnels nor those its main servers run here use,
// with the names of its stacked layers.
func FreeName(st *config.State) string {
	used := usedNames(st)
	for i := 1; ; i++ {
		n := fmt.Sprintf("t%d", i)
		if !used[n] && !used[n+"-6"] && !used[n+"-o"] {
			return n
		}
	}
}

// usedNames are the tunnel names this node knows: its own and the managed
// ones it runs.
func usedNames(st *config.State) map[string]bool {
	out := map[string]bool{}
	for _, t := range st.Tunnels {
		out[t.Name] = true
	}
	ts, _ := st.Effective()
	for _, t := range ts {
		out[t.Name] = true
	}
	// A smart tunnel's dummy interface is named like a tunnel's.
	for _, g := range append(st.SmartGroups(), st.Smart...) {
		out[g.Name] = true
	}
	return out
}

// AddTunnel saves a single tunnel built with NewTunnel.
func AddTunnel(t config.Tunnel) (config.Tunnel, Change, error) {
	pre, err := Node()
	if err != nil {
		return t, Change{}, err
	}
	st, ch, err := Commit(pre.PeersOf(t), func(s *config.State) error {
		if usedNames(s)[t.Name] {
			return fmt.Errorf("tunnel %q already exists", t.Name)
		}
		if err := s.Allocate(&t); err != nil {
			return err
		}
		s.Tunnels = append(s.Tunnels, t)
		return nil
	})
	if err != nil {
		return t, Change{}, err
	}
	saved, _ := st.Tunnel(t.Name)
	events.Add(events.Event{Tunnel: t.Name, Kind: events.Created, Detail: string(t.Kind)})
	return *saved, ch, nil
}

// RemoveTunnel removes a tunnel, everything stacked on it and the layers
// under it that nothing else uses, on both ends.
func RemoveTunnel(name string) ([]string, Change, error) {
	st, err := Node()
	if err != nil {
		return nil, Change{}, err
	}
	t, ok := st.Tunnel(name)
	if !ok {
		ts, _ := st.Effective()
		for _, t := range ts {
			if t.Name == name && t.MasterName != "" {
				return nil, Change{}, fmt.Errorf("tunnel %q is managed by %s; change it there", name, t.MasterName)
			}
		}
		return nil, Change{}, fmt.Errorf("unknown tunnel %q", name)
	}
	drop := Dependents(st, name)
	// Removing the user-facing tunnel of a stack also removes its carriers.
	for under := t.Over; under != ""; {
		if len(Dependents(st, under)) != len(drop)+1 {
			break
		}
		drop = append(drop, under)
		ut, ok := st.Tunnel(under)
		if !ok {
			break
		}
		under = ut.Over
	}
	var peers []string
	for _, n := range drop {
		if dt, ok := st.Tunnel(n); ok {
			peers = append(peers, st.PeersOf(*dt)...)
		}
	}
	_, ch, err := Commit(peers, func(s *config.State) error {
		removeTunnels(s, drop)
		return nil
	})
	return drop, ch, err
}

// Stack returns name and the tunnels it runs over, underlay first.
func Stack(st *config.State, name string) []string {
	ts, _ := st.Effective()
	byName := map[string]config.Tunnel{}
	for _, t := range ts {
		byName[t.Name] = t
	}
	var out []string
	for n := name; n != "" && len(out) < 5; {
		out = append([]string{n}, out...)
		t, ok := byName[n]
		if !ok {
			break
		}
		n = t.Over
	}
	return out
}

// Dependents returns name plus every tunnel stacked on it.
func Dependents(st *config.State, name string) []string {
	out := []string{name}
	for i := 0; i < len(out); i++ {
		for _, t := range st.Tunnels {
			if t.Over == out[i] {
				out = append(out, t.Name)
			}
		}
	}
	return out
}

func removeTunnels(s *config.State, names []string) {
	drop := map[string]bool{}
	for _, n := range names {
		drop[n] = true
	}
	var ts []config.Tunnel
	for _, t := range s.Tunnels {
		if !drop[t.Name] {
			ts = append(ts, t)
		}
	}
	s.Tunnels = ts
	// A forward goes with its tunnel, unless it has a backup that stays: then
	// the first such backup becomes its tunnel and the port keeps working. A
	// forward that loses a backup just runs without it.
	var fs []config.Forward
	for _, f := range s.Forwards {
		left := slices.DeleteFunc(f.Paths(), func(n string) bool { return drop[n] })
		if len(left) == 0 {
			continue
		}
		f.Tunnel = left[0]
		f.SetBackups(left[1:])
		fs = append(fs, f)
	}
	s.Forwards = fs
	// A smart tunnel just loses the member.
	for i := range s.Smart {
		g := &s.Smart[i]
		g.Members = slices.DeleteFunc(g.Members, func(n string) bool { return drop[n] })
		if drop[g.Pinned] {
			g.Pinned = ""
		}
	}
}

// Limits are a tunnel's switch and caps, set on the user-facing tunnel.
type Limits struct {
	Disabled bool    `json:"disabled"`
	RateMbit int     `json:"rate_mbit"`
	QuotaGB  float64 `json:"quota_gb"`
	// QueueMbit is the smart queue's rate (0 = off); see config.Tunnel.
	QueueMbit int `json:"queue_mbit"`
}

// SetLimits turns a tunnel on or off and sets its speed limit and monthly
// quota. Both ends apply them.
func SetLimits(name string, l Limits) (Change, error) {
	if l.RateMbit < 0 || l.RateMbit > 100_000 {
		return Change{}, fmt.Errorf("speed limit must be 0 (none) to 100000 Mbit/s")
	}
	if l.QuotaGB < 0 || l.QuotaGB > 1_000_000 {
		return Change{}, fmt.Errorf("quota must be 0 (none) to 1000000 GB")
	}
	if l.QueueMbit < 0 || l.QueueMbit > 100_000 {
		return Change{}, fmt.Errorf("smart queue rate must be 0 (off) to 100000 Mbit/s")
	}
	st, err := Node()
	if err != nil {
		return Change{}, err
	}
	t, ok := st.Tunnel(name)
	if !ok {
		return Change{}, fmt.Errorf("unknown tunnel %q", name)
	}
	_, ch, err := Commit(st.PeersOf(*t), func(s *config.State) error {
		top, ok := s.Tunnel(name)
		if !ok {
			return fmt.Errorf("tunnel %q changed meanwhile", name)
		}
		top.Disabled, top.RateMbit, top.QuotaGB = l.Disabled, l.RateMbit, l.QuotaGB
		top.QueueMbit = l.QueueMbit
		return nil
	})
	if err == nil {
		if t.Disabled != l.Disabled {
			kind := events.On
			if l.Disabled {
				kind = events.Off
			}
			events.Add(events.Event{Tunnel: name, Kind: kind})
		}
		if t.RateMbit != l.RateMbit || t.QuotaGB != l.QuotaGB || t.QueueMbit != l.QueueMbit {
			events.Add(events.Event{Tunnel: name, Kind: events.Changed, Detail: "limits"})
		}
	}
	return ch, err
}

// LimitsOf returns a tunnel's switch and caps.
func LimitsOf(t config.Tunnel) Limits {
	return Limits{Disabled: t.Disabled, RateMbit: t.RateMbit, QuotaGB: t.QuotaGB, QueueMbit: t.QueueMbit}
}

// profileOf stores balanced as "".
func profileOf(p string) string {
	if p == "balanced" {
		return ""
	}
	return p
}

// lanesOf stores one lane as 0.
func lanesOf(n int) int {
	if n <= 1 {
		return 0
	}
	return n
}

// checkLanes allows several lanes only where they work: kernel GRE kinds
// (each lane is a GRE key) to a far end that runs NeoTunnel.
func checkLanes(t config.Tunnel) error {
	if t.LaneCount() < 2 {
		return nil
	}
	if !config.LaneKinds(t.Kind) {
		return fmt.Errorf("%s cannot run on several lanes; GRE and GRETAP can", t.Kind)
	}
	if t.Sides[0].Node == "" || t.Sides[1].Node == "" {
		return fmt.Errorf("lanes need NeoTunnel on the far end (toward a MikroTik, bond several EoIP tunnels there)")
	}
	return nil
}

// RandomPort picks a random port in the instance's range (20000-60000 for
// the default instance) for a tunnel
// that no tunnel, forward, the panel or a reserved service uses here, and
// that nothing else on this server is bound to (tcp or udp). The far
// server's side is checked by the wizard's live test.
func RandomPort(st *config.State, proto string) (uint16, error) {
	if proto != "tcp" {
		proto = "udp"
	}
	in := instance.Current()
	for range 300 {
		p := uint16(in.PortMin + rand.IntN(in.PortMax-in.PortMin+1))
		if portAvailable(st, p, "") != nil || portsFree(st, strconv.Itoa(int(p)), proto, "") != nil {
			continue
		}
		if !bindable(proto, p) {
			continue
		}
		return p, nil
	}
	return 0, fmt.Errorf("no free %s port found between %d and %d", proto, in.PortMin, in.PortMax)
}

// bindable reports whether nothing on this server holds proto/port.
func bindable(proto string, port uint16) bool {
	addr := ":" + strconv.Itoa(int(port))
	if proto == "tcp" {
		l, err := net.Listen("tcp", addr)
		if err != nil {
			return false
		}
		l.Close()
		return true
	}
	c, err := net.ListenPacket("udp", addr)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// FixClashes moves this server's tunnels to peer off the inner subnets,
// ports and VXLAN/GENEVE ids the peer reports taken there by another main
// server's tunnels (a peer can have several main servers), and off ports
// other programs or forwards use at either end (see takenPorts). Both ends of
// these tunnels are ours, so they move together; the change is pushed.
// It returns the tunnels it moved.
func FixClashes(peer string) ([]string, Change, error) {
	st, err := Node()
	if err != nil {
		return nil, Change{}, err
	}
	clashing := func(s *config.State) []int {
		var out []int
		taken := takenPorts(s, peer)
		for i, t := range s.Tunnels {
			if _, ok := t.SideOf(peer); !ok {
				continue
			}
			if nets, port, vni := s.PeerClash(t); nets || port || vni || portMoves(s, t, peer, taken) {
				out = append(out, i)
			}
		}
		return out
	}
	if len(clashing(st)) == 0 {
		return nil, Change{}, nil
	}
	var moved []string
	_, ch, err := Commit([]string{peer}, func(s *config.State) error {
		moved = nil
		for _, i := range clashing(s) {
			t := &s.Tunnels[i]
			nets, port, vni := s.PeerClash(*t)
			port = port || portMoves(s, *t, peer, takenPorts(s, peer))
			if nets {
				t.Net4, t.Net6 = "", ""
				if err := s.Allocate(t); err != nil {
					return err
				}
			}
			if port {
				t.Port = FreePort(s, t.Kind, peer)
			}
			if vni {
				s.NewVNI(t)
			}
			moved = append(moved, t.Name)
		}
		return nil
	})
	return moved, ch, err
}

// validSNI accepts a domain name: letters, digits, hyphens and dots.
func validSNI(s string) bool {
	if len(s) > 253 || strings.HasPrefix(s, ".") || strings.HasSuffix(s, ".") || !strings.Contains(s, ".") {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '.') {
			return false
		}
	}
	return true
}
