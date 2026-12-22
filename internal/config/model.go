// Package config holds NeoTunnel's persistent data model.
//
// A node keeps two sets of definitions: Local (owned and edited on this node,
// including the tunnels it manages on its peers) and Managed (pushed by the
// node's master and only replaced as a whole). Tunnels are described once,
// symmetrically, by their two Sides; each node renders its own end.
package config

import (
	"fmt"
	"regexp"
	"slices"
	"time"

	"neotunnel/internal/instance"
)

const SchemaVersion = 1

type State struct {
	Schema int    `json:"schema"`
	Self   string `json:"self"` // this node's name
	// Label is this node's display name in the panel and menus (empty =
	// Self). Self stays its ID: tunnels, keys and peers know it by that.
	Label string `json:"label,omitempty"`
	// Country is where this server's public IP is, as Cloudflare sees it
	// (two letters, see package geo), for its flag; CountrySet is one the
	// user gave instead, which wins.
	Country    string `json:"country,omitempty"`
	CountrySet string `json:"country_set,omitempty"`
	Revision   uint64 `json:"revision"` // bumped on every local change
	ULA48      string `json:"ula48,omitempty"`
	Address    string `json:"address,omitempty"` // this node's public IP, used in setup links
	// AddressLocal: Address was on one of this server's own interfaces when
	// last checked. Only then does the daemon move to a new public IP by
	// itself once Address is gone from them (see manage.FollowAddress); an
	// address behind NAT, or one the user set to something else, stays.
	AddressLocal bool `json:"address_local,omitempty"`
	// AgentPort is where this node's agent listens, picked at random once
	// (0 on nodes from before, which listen on 7710; see agentport.go).
	// AgentLegacy: the node was paired on 7710 first and listens there too.
	AgentPort   int  `json:"agent_port,omitempty"`
	AgentLegacy bool `json:"agent_legacy,omitempty"`

	Tunnels  []Tunnel  `json:"tunnels,omitempty"`
	Forwards []Forward `json:"forwards,omitempty"`
	Peers    []Peer    `json:"peers,omitempty"`
	// Smart are the smart tunnels made here (see Smart).
	Smart []Smart `json:"smart,omitempty"`

	// Pools are the address pools the user defined, next to the ready-made
	// ones (see AllPools).
	Pools []AddressPool `json:"pools,omitempty"`
	// PortOrder is the order the user arranged the ports in, by PortKey. It
	// only affects how forwards are listed.
	PortOrder []string `json:"port_order,omitempty"`

	// Managed is the first server that manages this node, More the others
	// (see Masters).
	Managed *Managed   `json:"managed,omitempty"`
	More    []*Managed `json:"more_masters,omitempty"`
	// ForgetMasterDays: a master silent this many days is forgotten here,
	// with its tunnels (0 = DefaultForgetMasterDays, -1 = never; see
	// SilentMasters).
	ForgetMasterDays int `json:"forget_master_days,omitempty"`
	// Gone are servers removed here before they could be told to drop
	// this server's tunnels: each is told again whenever it answers, for
	// GoneKeep (see manage.RemovePeer).
	Gone     []GonePeer `json:"gone_peers,omitempty"`
	Panel    *Panel     `json:"panel,omitempty"`
	Defaults *Defaults  `json:"defaults,omitempty"`
	// Fetch sends this server's own downloads from listed sites through a
	// tunnel (nil = off).
	Fetch *Fetch `json:"fetch,omitempty"`
	// Guard is the firewall for this server's public interface (nil = off;
	// see package guard).
	Guard *Guard `json:"guard,omitempty"`
	// Telegram is the bot that sends alerts and reports and answers
	// questions about traffic (nil = off; see package telegram).
	Telegram *Telegram `json:"telegram,omitempty"`
}

// Telegram configures the bot.
type Telegram struct {
	On    bool   `json:"on"`
	Token string `json:"token,omitempty"`
	// Admins are the chat IDs that get alerts and reports and may ask
	// about everything.
	Admins []int64 `json:"admins,omitempty"`
	// Proxy carries the bot's traffic: "" goes direct, a socks5:// URL
	// through that proxy (an internal proxy of this server goes through a
	// tunnel and leaves from the far server).
	Proxy string `json:"proxy,omitempty"`
	// Mute lists alerts that are not sent: down, recover, restart,
	// failover, cipher, quota, port, upgrade, guard, master, smart.
	Mute []string `json:"mute,omitempty"`
	// Users lets anyone who starts the bot look up a port's traffic, of
	// UserPorts ("" = every forward).
	Users     bool             `json:"users,omitempty"`
	UserPorts string           `json:"user_ports,omitempty"`
	Reports   []TelegramReport `json:"reports,omitempty"`
	// LinkCode, until LinkUntil (unix), makes whoever sends /start <code>
	// an admin.
	LinkCode  string `json:"link_code,omitempty"`
	LinkUntil int64  `json:"link_until,omitempty"`
}

// TelegramReport is a report sent to the admins on a schedule.
type TelegramReport struct {
	Every  string `json:"every"`            // hourly, daily or weekly (Saturdays)
	At     string `json:"at,omitempty"`     // HH:MM, Tehran time (hourly: the minute)
	Ports  string `json:"ports,omitempty"`  // "443,10400"; "" = every forward
	System bool   `json:"system,omitempty"` // include tunnels, CPU and the card
}

// Guard keeps everything on the public interface closed except what this
// server uses: SSH, the panel, its peers, its forwards and the ports
// programs listen on, each open to everyone or to Iranian addresses only.
type Guard struct {
	On bool `json:"on"`
	// ConfigIran: forwards and Xray inbounds accept Iranian addresses only.
	ConfigIran bool `json:"config_iran,omitempty"`
	// ICMP is who gets an answer to ping: "closed" (default; peers only),
	// "iran" or "open". The ICMP that path MTU discovery needs always passes.
	ICMP string `json:"icmp,omitempty"`
	// Ports overrides a port's scope, by "tcp/443": "all", "iran" or
	// "closed".
	Ports map[string]string `json:"ports,omitempty"`
	// Allow is always let in, Block always kept out (but never from SSH or
	// the panel): IPs, CIDR ranges or geoip:ir.
	Allow []string `json:"allow,omitempty"`
	Block []string `json:"block,omitempty"`
	// Ifaces names the interfaces to guard; empty = the public ones (the
	// one with this server's address and those with a default route).
	Ifaces []string `json:"ifaces,omitempty"`
	// ConfirmBy (unix) is set when the guard is turned on from the panel:
	// unless the panel confirms it can still reach the server by then, the
	// daemon turns the guard off again.
	ConfirmBy int64 `json:"confirm_by,omitempty"`
}

// Guard scopes.
const (
	ScopeAll    = "all"
	ScopeIran   = "iran"
	ScopeClosed = "closed"
)

// Defaults pre-fill the advanced options of new tunnels and forwards.
type Defaults struct {
	Encrypt     string `json:"encrypt,omitempty"`      // IPsec cipher for new tunnels to NeoTunnel servers
	MTUProbe    bool   `json:"mtu_probe,omitempty"`    // unused: every tunnel's path MTU is measured
	Obfs        bool   `json:"obfs,omitempty"`         // run new tunnels over a NeoObfs layer
	Padding     int    `json:"padding,omitempty"`      // NeoObfs random padding
	ForwardMode string `json:"forward_mode,omitempty"` // nat, transparent, proxy, relay
	// NoRecover turns off the daemon's automatic recovery of tunnels that
	// lose most of their packets (restart once, then move forwards to the
	// backup); see daemon/recover.go.
	NoRecover bool `json:"no_recover,omitempty"`
	// Pool names the address pool new tunnels use ("" = the default one).
	Pool string `json:"pool,omitempty"`
	// AutoWait is how many minutes a tunnel on automatic encryption gets on
	// each step before the next one (0 = 5); see daemon/autocrypt.go.
	AutoWait int `json:"auto_wait,omitempty"`
	// NoNightly turns off the light speed test of every tunnel each night
	// (see daemon/nightly.go).
	NoNightly bool `json:"no_nightly,omitempty"`
	// NoAutoUpgrade keeps paired servers on their version when this one
	// is upgraded (see daemon/autoupgrade.go).
	NoAutoUpgrade bool `json:"no_auto_upgrade,omitempty"`
}

// D returns the defaults, never nil.
func (s *State) D() Defaults {
	if s.Defaults == nil {
		return Defaults{}
	}
	return *s.Defaults
}

// Panel is the web panel's configuration (nil = panel disabled).
type Panel struct {
	Port     int    `json:"port"`
	Path     string `json:"path"` // secret URL prefix, e.g. "/k3x9q2"
	User     string `json:"user"`
	PassHash string `json:"pass_hash"` // bcrypt
	// Domain is the name the panel is opened at, and Cert where its
	// certificate comes from: "acme" (Let's Encrypt, renewed by the daemon),
	// "custom" (pasted in the panel) or "" (self-signed, opened by IP).
	Domain string `json:"domain,omitempty"`
	Cert   string `json:"cert,omitempty"`
	// Tokens let programs use the panel's API without the password.
	Tokens []APIToken `json:"tokens,omitempty"`
	// Webhook is where the daemon posts its events (nil = nowhere).
	Webhook *Webhook `json:"webhook,omitempty"`
}

// Webhook posts each event as JSON to URL, signed with Secret (HMAC-SHA256
// of the body, in the X-NeoTunnel-Signature header as "sha256=<hex>").
type Webhook struct {
	URL    string `json:"url"`
	Secret string `json:"secret"`
}

// APIToken lets a program call the panel's API ("Authorization: Bearer
// <token>"). Only the token's hash is kept; the token is shown once.
type APIToken struct {
	ID      string `json:"id"` // public, the token's first characters
	Name    string `json:"name"`
	Hash    string `json:"hash"` // SHA-256 of the token, hex
	Scope   string `json:"scope"`
	Created int64  `json:"created"`
}

// What an API token may do: read (look only), ports (look, and manage
// forwards and sold ports) or full (everything a token may: never the
// panel's own settings, backups, tokens or secrets).
const (
	ScopeRead  = "read"
	ScopePorts = "ports"
	ScopeFull  = "full"
)

// Panel certificate sources.
const (
	CertACME   = "acme"
	CertCustom = "custom"
)

// Managed is the part of the state owned by this node's master.
type Managed struct {
	Master   MasterRef `json:"master"`
	Self     string    `json:"self"` // the name the master knows us by
	Revision uint64    `json:"revision"`
	Tunnels  []Tunnel  `json:"tunnels,omitempty"`
	Forwards []Forward `json:"forwards,omitempty"`
	Smart    []Smart   `json:"smart,omitempty"`

	// EnrollToken lets the daemon register with the master once it becomes
	// reachable. Cleared after a successful registration.
	EnrollToken string `json:"enroll_token,omitempty"`

	// LastContact is when the master last reached this node (zero on
	// nodes from before; the daemon starts the count then).
	LastContact time.Time `json:"last_contact,omitempty"`
	// Keep: never forget this master for being silent.
	Keep bool `json:"keep,omitempty"`
	// Dropped are tunnels of this master (its names for them) removed on
	// this node by hand while it couldn't be reached: they stay out of
	// whatever it sends until it restores them or deletes them itself.
	Dropped []string `json:"dropped,omitempty"`
	// TellAddress is this server's new public IP, still to be told to the
	// master ("" = nothing to tell): the master's tunnels here dial the old
	// one until it moves them.
	TellAddress string `json:"tell_address,omitempty"`
	// Tagged: its tunnels keep local names (LocalName) although it is the
	// first master now. It was a later one, and kept its names when the
	// first was forgotten, so its interfaces didn't have to be rebuilt.
	Tagged bool `json:"tagged,omitempty"`
}

// GonePeer is a removed server that still has to be told to drop this
// server's tunnels.
type GonePeer struct {
	Peer  Peer      `json:"peer"`
	Since time.Time `json:"since"`
}

type MasterRef struct {
	Name      string `json:"name"`
	PublicKey string `json:"public_key"` // base64 ed25519
	Address   string `json:"address"`    // host:port of the master's agent
}

type Peer struct {
	Name string `json:"name"`
	// Label is the display name (empty = Name); Name stays the peer's ID.
	Label     string `json:"label,omitempty"`
	Address   string `json:"address"` // public IP/host the peer is reached at
	AgentPort int    `json:"agent_port"`
	PublicKey string `json:"public_key,omitempty"` // empty until paired

	// EnrollToken authorizes the peer's first registration and the binary
	// download; it is reused while valid so earlier links keep working.
	EnrollToken   string    `json:"enroll_token,omitempty"`
	EnrollExpires time.Time `json:"enroll_expires,omitempty"`

	Version string `json:"version,omitempty"`
	Arch    string `json:"arch,omitempty"`
	// Address6 is the peer's public IPv6, as it reports it, for tunnels over
	// an IPv6 underlay.
	Address6 string `json:"address6,omitempty"`
	// AESNI is whether the peer's CPU has AES instructions, as it reports.
	AESNI *bool `json:"aes_ni,omitempty"`
	// ObfsAES: the peer's version can run NeoObfs on AES-128-GCM.
	ObfsAES bool `json:"obfs_aes,omitempty"`
	// ObfsCarrier: the peer's version runs NeoObfs as DNS queries and
	// rebuilds lost packets from FEC parities.
	ObfsCarrier bool `json:"obfs_carrier,omitempty"`
	// Country is the country the peer reports for its public IP; CountrySet
	// one the user gave here instead, which wins (see Flag).
	Country    string `json:"country,omitempty"`
	CountrySet string `json:"country_set,omitempty"`
	// StreamTunnels: the peer's version runs connection tunnels and takes
	// relay connections on each tunnel's own ports (RelayPorts).
	StreamTunnels bool `json:"stream_tunnels,omitempty"`
	// StreamTests: the peer's version takes speed tests over connection
	// tunnels and runs temporary ones for checks and comparisons.
	StreamTests bool `json:"stream_tests,omitempty"`
	// StreamFallback: the peer's version takes the relay connections of
	// nat, transparent and proxy forwards that moved to a connection
	// tunnel as their backup (see Forward.RelaysOn).
	StreamFallback bool `json:"stream_fallback,omitempty"`
	// SmartTunnels: the peer's version runs smart tunnels (see Smart).
	SmartTunnels bool `json:"smart_tunnels,omitempty"`
	// ObfsFakeTCP: the peer's version runs NeoObfs inside TCP segments.
	ObfsFakeTCP bool `json:"obfs_faketcp,omitempty"`
	// RolledBack is the last version an upgrade of the peer went back from
	// (it didn't answer in time); automatic upgrades skip it.
	RolledBack      string    `json:"rolled_back,omitempty"`
	AppliedRevision uint64    `json:"applied_revision,omitempty"`
	LastSeen        time.Time `json:"last_seen,omitempty"`
	// Busy and BusyPorts are what the peer reports taken there by tunnels
	// of its other main servers (inner subnets; "udp/51820" ports and
	// VXLAN/GENEVE ids): new tunnels to it get others.
	Busy      []string `json:"busy_nets,omitempty"`
	BusyPorts []string `json:"busy_ports,omitempty"`
	// Dropped are tunnels of ours the peer reports removed there by hand
	// (see Managed.Dropped).
	Dropped []string `json:"dropped,omitempty"`
}

func (p Peer) Paired() bool { return p.PublicKey != "" }

type Tunnel struct {
	Name string `json:"name"`
	// Label is the display name (empty = Name). Name stays the tunnel's
	// ID: interfaces, keys and ports derive from it, so renaming only
	// changes the label and never touches the running tunnel.
	Label string `json:"label,omitempty"`
	// Origin, MasterName and MasterKey are set on the copies of a master's
	// tunnels this node runs (see Masters): the name both ends know when
	// Name is a local one, and whose tunnel it is.
	Origin     string `json:"-"`
	MasterName string `json:"-"`
	MasterKey  string `json:"-"`
	Kind       Kind   `json:"kind"`
	// Over names another tunnel whose inner addresses serve as this tunnel's
	// underlay (e.g. ipip6 over sit for the classic "6to4" stack).
	Over  string  `json:"over,omitempty"`
	Sides [2]Side `json:"sides"`

	Net4 string `json:"net4,omitempty"` // inner IPv4 subnet, side 0 = .1, side 1 = .2
	Net6 string `json:"net6,omitempty"` // inner IPv6 subnet, side 0 = ::1, side 1 = ::2
	// Pool4 and Pool6 are the ranges Net4 and Net6 are carved from when they
	// aren't the default ones, so a tunnel that has to move stays in them.
	Pool4 string `json:"pool4,omitempty"`
	Pool6 string `json:"pool6,omitempty"`

	Key uint32 `json:"key,omitempty"` // GRE key
	VNI uint32 `json:"vni,omitempty"` // VXLAN / GENEVE id
	// TunnelID is EoIP's tunnel id, set to match a MikroTik far end's
	// tunnel-id; nil derives it from Key. It must fit 12 bits on raw EoIPv6.
	TunnelID *uint16 `json:"tunnel_id,omitempty"`
	// Port is the UDP port the tunnel runs on: VXLAN/GENEVE always use one;
	// SIT, IPIP, GRE and GRETAP are wrapped in UDP (FOU) when it is set.
	Port uint16 `json:"port,omitempty"`
	MTU  int    `json:"mtu,omitempty"` // 0 = automatic
	TTL  uint8  `json:"ttl,omitempty"` // 0 = 255
	// MTUProbe is kept for older states and peers: every tunnel is now
	// sized from the measured path MTU to its far end (re-checked
	// periodically), unless its MTU is set by hand.
	MTUProbe bool `json:"mtu_probe,omitempty"`
	// NoDF clears the Don't-Fragment bit on the outer packets, so an
	// oversized packet is fragmented on the path instead of dropped. Default
	// (false) sets DF, which is faster but needs a correct MTU.
	NoDF bool `json:"no_df,omitempty"`
	// IgnoreDF goes further on GRE and GRETAP over IPv4: an oversized packet
	// is fragmented even when the inner packet asks not to be, where NoDF
	// alone copies that request to the outer packet. Needs NoDF.
	IgnoreDF bool `json:"ignore_df,omitempty"`
	// DSCP is the outer packets' DSCP class: 0 inherits from the inner
	// packet, 1-63 sets a fixed class (e.g. for a provider that prioritizes
	// one). Only kernel IP tunnels honor it.
	DSCP uint8 `json:"dscp,omitempty"`

	// Secret seeds every key of the tunnel (IPsec, WireGuard, NeoObfs):
	// 32 random bytes, base64, shared by both sides.
	Secret string `json:"secret,omitempty"`
	// Encrypt protects the tunnel's outer packets with kernel IPsec (ESP in
	// transport mode, like MikroTik's ipsec-secret); see Ciphers.
	Encrypt string `json:"encrypt,omitempty"`
	// AutoEncrypt, on the user-facing tunnel, lets the daemon step the
	// tunnel's encryption from none toward the strongest while traffic does
	// not pass (see daemon/autocrypt.go). The current step stays in Encrypt
	// of the bottom tunnel, or is a NeoObfs layer marked AutoLayer.
	AutoEncrypt bool `json:"auto_encrypt,omitempty"`
	AutoLayer   bool `json:"auto_layer,omitempty"`
	// ObfsAES runs a NeoObfs tunnel on AES-128-GCM, chosen when both servers
	// have AES instructions and the far one understands it.
	ObfsAES bool `json:"obfs_aes,omitempty"`
	// Padding adds up to this many random bytes to NeoObfs packets so their
	// sizes don't reveal the traffic inside.
	Padding int `json:"padding,omitempty"`
	// Carrier is how a NeoObfs tunnel's packets travel: "" plain UDP,
	// CarrierDNS as DNS queries to the tunnel's port (53) on the far end.
	Carrier string `json:"carrier,omitempty"`
	// FEC makes a NeoObfs tunnel follow every K packets it sends with M
	// parity packets ("K:M"; "" = off), for paths that lose packets.
	FEC string `json:"fec,omitempty"`
	// Keepalive in seconds for WireGuard and NeoObfs (0 = 25, -1 = off).
	Keepalive int `json:"keepalive,omitempty"`
	// PeerKey is a WireGuard far end's public key when it doesn't run
	// NeoTunnel (e.g. a MikroTik); managed ends derive keys from Secret.
	PeerKey string `json:"peer_key,omitempty"`

	// Mode labels the user-facing tunnel of a stack (e.g. "6to4").
	Mode string `json:"mode,omitempty"`

	// Disabled keeps the tunnel defined but down, with every tunnel under it
	// that nothing else uses.
	Disabled bool `json:"disabled,omitempty"`
	// RateMbit caps what each side sends into the tunnel (0 = no limit), so
	// both directions are limited.
	RateMbit int `json:"rate_mbit,omitempty"`
	// QuotaGB is a monthly traffic allowance (download + upload): once a
	// side has counted this much this month, it takes the tunnel down until
	// the month ends or the quota is raised.
	QuotaGB float64 `json:"quota_gb,omitempty"`
	// QueueMbit runs a smart queue (CAKE) at this rate on what each side
	// sends, a little under the path's real speed, so ping stays low under
	// load (0 = off).
	QueueMbit int `json:"queue_mbit,omitempty"`
	// Profile tunes the tunnel for its traffic: ProfileLean, ProfileMax, or
	// "" for balanced. Set on the user-facing tunnel; it applies to every
	// layer of its stack.
	Profile string `json:"profile,omitempty"`
	// Lanes carries the tunnel over this many parallel tunnels between the
	// same two servers (0 or 1 = one), each inner flow pinned to one lane,
	// so the work spreads over CPU cores; see LaneKinds.
	Lanes int `json:"lanes,omitempty"`

	// RelayPorts are the TCP ports the far end accepts the tunnel's relay
	// connections on, tried in order until one connects (none = 7712, as
	// older versions do). On a connection tunnel they follow Port as the
	// ports its listening side serves the tunnel's sessions on.
	RelayPorts []uint16 `json:"relay_ports,omitempty"`
	// Reverse makes a connection tunnel's side 0 (the server it was made
	// on) listen and the far server connect to it, like FRP: for a path
	// that only lets connections in toward side 0.
	Reverse bool `json:"reverse,omitempty"`
	// SNI is the server name a TLS connection tunnel sends ("" = none, as a
	// browser does for an IP address).
	SNI string `json:"sni,omitempty"`
	// Conns is how many sessions a connection tunnel keeps open at once
	// (0 = by profile); each user connection rides one of them.
	Conns int `json:"conns,omitempty"`
}

// MaxRelayPorts is how many ports a tunnel's relay (or a connection
// tunnel's listener) is tried on.
const MaxRelayPorts = 3

// LegacyRelayPort is the fixed relay port of versions before RelayPorts.
var LegacyRelayPort = uint16(instance.Current().RelayPort)

// IsStream reports whether the tunnel is a connection tunnel.
func (t Tunnel) IsStream() bool {
	ki, err := LookupKind(t.Kind)
	return err == nil && ki.Stream
}

// RelayPortsOf are the ports the tunnel's relay listener is tried on, in
// order.
func (t Tunnel) RelayPortsOf() []uint16 {
	if len(t.RelayPorts) == 0 {
		return []uint16{LegacyRelayPort}
	}
	return t.RelayPorts
}

// StreamPorts are the ports a connection tunnel's listening side serves
// its sessions on, in the order the other side tries them: Port, then
// RelayPorts, at most MaxRelayPorts.
func (t Tunnel) StreamPorts() []uint16 {
	var out []uint16
	for _, p := range append([]uint16{t.Port}, t.RelayPorts...) {
		if p != 0 && !slices.Contains(out, p) && len(out) < MaxRelayPorts {
			out = append(out, p)
		}
	}
	return out
}

// Listener is the side of a connection tunnel that listens.
func (t Tunnel) Listener() int {
	if t.Reverse {
		return 0
	}
	return 1
}

// StreamConns is how many sessions a connection tunnel keeps open.
func (t Tunnel) StreamConns() int {
	if t.Conns > 0 {
		return min(t.Conns, MaxStreamConns)
	}
	switch t.Profile {
	case ProfileLean:
		return 2
	case ProfileMax:
		return 8
	}
	return 4
}

// MaxStreamConns caps Conns.
const MaxStreamConns = 16

// MaxLanes is the most lanes a tunnel can have (lane interfaces are named
// nt-<name>.<n>, which must fit 15 characters).
const MaxLanes = 8

// LaneCount is the number of parallel tunnels the tunnel runs on (>= 1).
func (t Tunnel) LaneCount() int {
	if t.Lanes < 1 {
		return 1
	}
	return t.Lanes
}

// PMTUKinds reports whether a kind honors a tunnel's path MTU discovery flag:
// those that set a DF bit on outer IPv4 packets (IPv6 has no such bit).
func PMTUKinds(k Kind) bool {
	switch k {
	case KindSIT, KindIPIP, KindGRE, KindGRETAP, KindEoIP:
		return true
	}
	return false
}

// IgnoreDFKinds reports whether a kind can also ignore the inner DF bit.
func IgnoreDFKinds(k Kind) bool { return k == KindGRE || k == KindGRETAP }

// LaneKinds reports whether a kind can run on several lanes: the kernel GRE
// family, whose lanes are told apart by their keys. (Keyless SIT and IPIP
// allow one tunnel per address pair; EoIP's user-space carrier is per tunnel.)
func LaneKinds(k Kind) bool {
	switch k {
	case KindGRE, KindGRETAP, KindIP6GRE, KindIP6GRETAP:
		return true
	}
	return false
}

type Side struct {
	Node     string `json:"node"`
	Endpoint string `json:"endpoint,omitempty"` // public address the other side dials
	Local    string `json:"local,omitempty"`    // optional source override (NAT)
}

// SideOf returns this node's side index and whether the tunnel involves it.
func (t Tunnel) SideOf(node string) (int, bool) {
	switch node {
	case t.Sides[0].Node:
		return 0, true
	case t.Sides[1].Node:
		return 1, true
	}
	return 0, false
}

// Forward exposes ports on Node and DNATs them through Tunnel to the far end.
// Different forwards can send different ports to different tunnels, so one
// server can serve many destinations.
type Forward struct {
	Node   string `json:"node"`
	Tunnel string `json:"tunnel"`
	Proto  string `json:"proto"`        // tcp, udp, both
	Ports  string `json:"ports"`        // "443,8080-8090"
	To     uint16 `json:"to,omitempty"` // target port on the far end; 0 = same port
	// Mode decides what the far end sees as the client's address:
	//   nat (default)  this node's tunnel address (kernel DNAT + masquerade)
	//   transparent    the real client IP (kernel; the far end routes replies
	//                  back through the tunnel, so it must run NeoTunnel)
	//   proxy          a PROXY protocol header carrying the client's address,
	//                  sent by a relay in the daemon (nginx, HAProxy, Xray...)
	//   relay          TCP only, without the tunnel's packets: each user
	//                  connection is carried to the far node as its own TCP
	//                  connection (port 7712, keyed by the tunnel's secret,
	//                  encrypted when the tunnel is), and the far node
	//                  connects to the port on its own loopback. A PROXY
	//                  header is sent when ProxyVersion is 1 or 2.
	//   socks          a SOCKS5 and HTTP proxy on this node (one port, both
	//                  protocols) for programs here: each connection goes
	//                  through the tunnel to the far node like a relay one,
	//                  and leaves to the internet from there.
	Mode string `json:"mode,omitempty"`
	// ProxyVersion is the PROXY protocol version: 2 (default, TCP and UDP)
	// or 1 (text, TCP only). In relay mode 0 sends no header.
	ProxyVersion int `json:"proxy_version,omitempty"`
	// Backup names a second tunnel to the same far node: when Tunnel stops
	// passing traffic the daemon moves the forward there, and back once
	// Tunnel is healthy again (see package failover). MoreBackups are the
	// next ones, tried in order; see Backups.
	Backup      string   `json:"backup,omitempty"`
	MoreBackups []string `json:"more_backups,omitempty"`
	// Listen is the address a socks forward listens on: "" = 127.0.0.1,
	// only programs on this server. Any other needs Auth.
	Listen string `json:"listen,omitempty"`
	// Auth is "user:password" for a socks forward ("" = none).
	Auth string `json:"auth,omitempty"`
	// Fetch marks the socks forward a main server sends its peer for its
	// downloads through the tunnel (see Fetch); it has no listener there.
	Fetch bool `json:"fetch,omitempty"`
	// Best runs a forward with backups on whichever of its tunnels has the
	// best loss and ping, not only on the first one that works (see package
	// failover).
	Best bool `json:"best,omitempty"`
	// Public delivers the forward at the far server's public address
	// instead of its address inside the tunnel (in relay mode, instead of
	// its loopback): for a service there that listens on the public address
	// only, or a firewall there that drops traffic from private ranges. The
	// traffic still travels inside the tunnel.
	Public bool `json:"public,omitempty"`
	// Plan sells the port as a product: caps on speed, traffic, time and
	// clients, which the node it listens on enforces (nil = none).
	Plan *PortPlan `json:"plan,omitempty"`
}

// PortPlan is what a port's buyer gets. Zero values are no limit.
type PortPlan struct {
	// Customer is whom the port is for, a note for the seller.
	Customer string `json:"customer,omitempty"`
	// RateMbit caps each direction, all of the port's clients together.
	RateMbit int `json:"rate_mbit,omitempty"`
	// QuotaGB is download + upload in a period, then the port closes.
	QuotaGB float64 `json:"quota_gb,omitempty"`
	// Start is when the plan's current period began (unix seconds); the
	// quota counts from there. ResetDays starts a new period that many days
	// after the last one (0 = one period for the whole plan).
	Start     int64 `json:"start,omitempty"`
	ResetDays int   `json:"reset_days,omitempty"`
	// Expires closes the port at that time (unix seconds).
	Expires int64 `json:"expires,omitempty"`
	// MaxConns caps the port's open connections, MaxIPs the client
	// addresses using it at once (each address family on its own).
	MaxConns int `json:"max_conns,omitempty"`
	MaxIPs   int `json:"max_ips,omitempty"`
	// Paused closes the port until it is turned back on.
	Paused bool `json:"paused,omitempty"`
}

// PeriodStart is when the plan's period that holds now began.
func (p PortPlan) PeriodStart(now int64) int64 {
	if p.ResetDays <= 0 || now <= p.Start {
		return p.Start
	}
	step := int64(p.ResetDays) * 86400
	return p.Start + (now-p.Start)/step*step
}

// PeriodEnd is when that period ends (0 = with the plan).
func (p PortPlan) PeriodEnd(now int64) int64 {
	if p.ResetDays <= 0 {
		return 0
	}
	return p.PeriodStart(now) + int64(p.ResetDays)*86400
}

// Backups lists the forward's backup tunnels, first choice first.
func (f Forward) Backups() []string {
	if f.Backup == "" {
		return nil
	}
	return append([]string{f.Backup}, f.MoreBackups...)
}

// SetBackups stores the backup tunnels, first choice first.
func (f *Forward) SetBackups(names []string) {
	f.Backup, f.MoreBackups = "", nil
	if len(names) > 0 {
		f.Backup = names[0]
		f.MoreBackups = slices.Clone(names[1:])
	}
}

// Paths lists every tunnel the forward can run on: Tunnel, then its backups.
func (f Forward) Paths() []string {
	return append([]string{f.Tunnel}, f.Backups()...)
}

// Uses reports whether the forward can run on the named tunnel.
func (f Forward) Uses(tunnel string) bool {
	return slices.Contains(f.Paths(), tunnel)
}

// Forward modes.
const (
	ForwardNAT         = "nat"
	ForwardTransparent = "transparent"
	ForwardProxy       = "proxy"
	ForwardRelay       = "relay"
	ForwardSocks       = "socks"
)

// ModeOf returns the forward's mode with the default filled in.
func (f Forward) ModeOf() string {
	if f.Mode == "" {
		return ForwardNAT
	}
	return f.Mode
}

// RelaysOn reports whether f, a nat, transparent or proxy forward, runs as
// a relay while it is on t: a connection tunnel has no inner address to
// DNAT to, so a forward that moved to one as its backup carries each TCP
// connection on a stream of the tunnel's sessions instead (UDP waits for a
// tunnel with an interface). See AsRelay.
func (f Forward) RelaysOn(t Tunnel) bool {
	m := f.ModeOf()
	return t.IsStream() && (m == ForwardNAT || m == ForwardTransparent || m == ForwardProxy)
}

// AsRelay is f as the relay forward it runs as on a connection tunnel: TCP
// only, with the PROXY header of a proxy forward (a nat or transparent one
// sends none, so the service sees the far node's loopback, or its public
// address when Public).
func (f Forward) AsRelay() Forward {
	r := f
	r.Mode, r.Proto, r.ProxyVersion = ForwardRelay, "tcp", 0
	if f.ModeOf() == ForwardProxy {
		r.ProxyVersion = f.ProxyVersion
		if r.ProxyVersion == 0 {
			r.ProxyVersion = 2
		}
	}
	return r
}

// RelayOnStream reports whether f's far node must accept relay connections
// for it over t: a relay or socks forward, or one that relays on t when it
// moves there (TCP only).
func (f Forward) RelayOnStream(t Tunnel) bool {
	m := f.ModeOf()
	return m == ForwardRelay || m == ForwardSocks || (f.RelaysOn(t) && f.Proto != "udp")
}

// ValidForwardMode checks a mode and PROXY protocol version for proto.
func ValidForwardMode(mode string, version int, proto string) error {
	switch mode {
	case "", ForwardNAT, ForwardTransparent:
	case ForwardProxy:
		if version != 0 && version != 1 && version != 2 {
			return fmt.Errorf("PROXY protocol version must be 1 or 2")
		}
		if version == 1 && proto != "tcp" {
			return fmt.Errorf("PROXY protocol v1 only works with TCP; use v2 for UDP")
		}
	case ForwardRelay:
		if version != 0 && version != 1 && version != 2 {
			return fmt.Errorf("PROXY protocol version must be 0 (none), 1 or 2")
		}
		if proto != "tcp" {
			return fmt.Errorf("relay mode carries TCP only; forward UDP ports in another mode")
		}
	case ForwardSocks:
		if proto != "tcp" {
			return fmt.Errorf("a SOCKS/HTTP proxy listens on TCP only")
		}
	default:
		return fmt.Errorf("bad forward mode %q (nat, transparent, proxy, relay, socks)", mode)
	}
	return nil
}

var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,9}$`)

// ValidName enforces names that fit Linux interface names as "nt-<name>"
// (the instance's prefix, at most 3 characters, and lanes ".N").
func ValidName(s string) error {
	if !nameRe.MatchString(s) {
		return fmt.Errorf("invalid name %q: use 1-10 chars of a-z, 0-9, '-'", s)
	}
	return nil
}

func (s *State) Tunnel(name string) (*Tunnel, bool) {
	for i := range s.Tunnels {
		if s.Tunnels[i].Name == name {
			return &s.Tunnels[i], true
		}
	}
	return nil, false
}

func (s *State) Peer(name string) (*Peer, bool) {
	for i := range s.Peers {
		if s.Peers[i].Name == name {
			return &s.Peers[i], true
		}
	}
	return nil, false
}

// ForPeer builds the managed state a peer should run: every local tunnel and
// forward that involves it.
func (s *State) ForPeer(peer string) ([]Tunnel, []Forward) {
	var ts []Tunnel
	for _, t := range s.Tunnels {
		if _, ok := t.SideOf(peer); ok {
			ts = append(ts, t)
		}
	}
	touches := map[string]bool{}
	for _, t := range ts {
		touches[t.Name] = true
	}
	var fs []Forward
	for _, f := range s.Forwards {
		// The far end of a transparent forward must know about it to route
		// replies back through the tunnel, and of a relay forward to accept
		// its connections (a socks one too).
		if f.Node == peer {
			fs = append(fs, f)
		} else if (f.ModeOf() == ForwardTransparent || f.ModeOf() == ForwardRelay || f.ModeOf() == ForwardSocks || s.fallsBackToStream(f)) && slices.ContainsFunc(f.Paths(), func(n string) bool { return touches[n] }) {
			// A sold port's plan is for the node it listens on alone.
			f.Plan = nil
			fs = append(fs, f)
		}
	}
	if f, ok := s.fetchForward(peer); ok {
		fs = append(fs, f)
	}
	return ts, fs
}

// fallsBackToStream reports whether f relays on one of its backups (see
// Forward.RelaysOn): its far node accepts those connections.
func (s *State) fallsBackToStream(f Forward) bool {
	for _, n := range f.Backups() {
		if t, ok := s.Tunnel(n); ok && f.RelayOnStream(*t) && f.RelaysOn(*t) {
			return true
		}
	}
	return false
}

// PeersOf lists the peers a tunnel touches (the side that isn't Self).
func (s *State) PeersOf(t Tunnel) []string {
	var out []string
	for _, sd := range t.Sides {
		if sd.Node != s.Self {
			if _, ok := s.Peer(sd.Node); ok {
				out = append(out, sd.Node)
			}
		}
	}
	return out
}

// Effective returns all tunnels and forwards this node must run, local and
// managed. Use IsSelf to find this node's side of each tunnel.
func (s *State) Effective() (ts []Tunnel, fs []Forward) {
	ts, fs, _ = s.effective()
	return ts, fs
}

// ReturnPaths lists this node's tunnels that carry transparent forwards from
// the other side: replies to those clients must go back through the tunnel.
func (s *State) ReturnPaths() []string {
	fs := s.AllForwards()
	ts, _ := s.Effective()
	seen := map[string]bool{}
	var out []string
	for _, f := range fs {
		if f.ModeOf() != ForwardTransparent || s.IsSelf(f.Node) {
			continue
		}
		// The far side may move the forward to a backup at any time, so all
		// its tunnels need a return path.
		for _, name := range f.Paths() {
			if seen[name] {
				continue
			}
			for _, t := range ts {
				if t.Name == name {
					seen[name] = true
					out = append(out, name)
				}
			}
		}
	}
	return out
}

// IsSelf reports whether a node name in a definition refers to this node,
// either by our own name or by a name one of our masters gave us.
func (s *State) IsSelf(node string) bool {
	if node == s.Self {
		return true
	}
	for _, m := range s.Masters() {
		if node == m.Self {
			return true
		}
	}
	return false
}

// Speed profiles.
const (
	// ProfileLean keeps queues short and uses few connections: lowest
	// latency and the least CPU, for light or interactive traffic.
	ProfileLean = "lean"
	// ProfileMax spreads the tunnel's work over every CPU core and uses the
	// most connections: the highest throughput for heavy traffic.
	ProfileMax = "max"
)

// ValidProfile reports whether p names a profile ("" is balanced).
func ValidProfile(p string) bool {
	return p == "" || p == "balanced" || p == ProfileLean || p == ProfileMax
}

// Flag is the peer's country for its flag: the one set here, else the one
// it reports ("" = unknown).
func (p Peer) Flag() string {
	if p.CountrySet != "" {
		return p.CountrySet
	}
	return p.Country
}

// Flag is this server's country for its flag.
func (s *State) Flag() string {
	if s.CountrySet != "" {
		return s.CountrySet
	}
	return s.Country
}
