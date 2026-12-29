package web

import (
	"context"
	"neotunnel/internal/neoexit"
	"time"

	"neotunnel/internal/bench"
	"neotunnel/internal/clients"
	"neotunnel/internal/config"
	"neotunnel/internal/failover"
	"neotunnel/internal/fleet"
	"neotunnel/internal/manage"
	"neotunnel/internal/metrics"
	"neotunnel/internal/safe"
	"neotunnel/internal/scout"
	"neotunnel/internal/smart"
	"neotunnel/internal/traffic"
)

// Backend is everything the panel can read and do. Live implements it on the
// real node; a demo implementation serves the UI with sample data.
type Backend interface {
	Overview() (Overview, error)
	AddPeer(name, address string) (fleet.Setup, error)
	RemovePeer(name string) (manage.Change, error)
	// ForgetMaster forgets a server that manages this one, with its
	// tunnels here; KeepMaster stops (or allows again) forgetting it for
	// being silent, SetForgetDays sets after how long (0 = never).
	ForgetMaster(name string) (manage.Change, error)
	KeepMaster(name string, keep bool) error
	SetForgetDays(days int) error
	// DismissGone stops waiting to clean up a removed server.
	DismissGone(name string) error
	// DropTunnel removes a main server's tunnel on this server only;
	// RestoreTunnels lets those a peer removed so run there again.
	DropTunnel(name string) (manage.Change, error)
	RestoreTunnels(peer string, names []string) error
	// NeoExit on this server (manage.ExitSelf) and the peers: which has
	// it, installing and removing it, and requests to its local API.
	NeoExitServers() []manage.ExitServer
	NeoExitInstall(ctx context.Context, server, version string) (neoexit.Installed, error)
	NeoExitUninstall(ctx context.Context, server string) error
	NeoExitCall(ctx context.Context, server, method, path string, body []byte) (int, []byte, error)
	PeerSetup(name string) (fleet.Setup, error)
	SyncPeers(names []string) []manage.PeerSync
	UpgradePeer(ctx context.Context, name string) (string, error)
	CreateTunnel(req manage.TunnelRequest) (manage.Change, error)
	UpdateTunnel(name string, set manage.Settings, port uint16) (manage.Change, error)
	SetLimits(name string, l manage.Limits) (manage.Change, error)
	// RestartTunnel takes a tunnel down and up on both servers, settings unchanged.
	RestartTunnel(ctx context.Context, name string) error
	// MikroTik returns the RouterOS commands for a router at the far end.
	MikroTik(name string) (string, error)
	// RandomPort picks a free random port for a tunnel (proto tcp or udp).
	RandomPort(proto string) (uint16, error)
	RemoveTunnel(name string) (manage.Change, error)
	CreateSmart(ctx context.Context, req manage.SmartRequest, log func(string), partial func(bench.Result)) ([]bench.Result, error)
	RemoveSmart(name string) (manage.Change, error)
	SmartOrder(name string, members []string, pinned string) (manage.Change, error)
	SetSmart(name string, set manage.SmartSettings) (manage.Change, error)
	// SmartTakeForwards moves other tunnels' forwards onto a smart tunnel.
	SmartTakeForwards(name string, refs []manage.ForwardRef) (manage.Change, error)
	SmartSuggest(name string, accept bool) (manage.Change, error)
	// SmartHistory is a smart tunnel's last day ("24h") or week ("7d").
	SmartHistory(name, rng string) (SmartHistory, error)
	AddForward(req manage.ForwardRequest) (manage.Change, error)
	UpdateForward(req manage.ForwardRequest) (manage.Change, error)
	RemoveForward(tunnel, ports string) (manage.Change, error)
	// SetPortPlan sells a port (see config.PortPlan; nil stops selling it),
	// RenewPort moves its end on (and with reset, starts a new period), and
	// PortHistory is its traffic day by day, as far back as kept.
	SetPortPlan(tunnel, ports string, p *config.PortPlan, restart bool) (manage.Change, error)
	RenewPort(tunnel, ports string, days int, reset bool) (manage.Change, error)
	PortHistory(key string) (PortHistory, error)
	// PortClients is who uses a port: addresses with connections open now
	// and those of the last day (see package clients).
	PortClients(key string) (clients.Report, error)
	SetNode(name, address string) (manage.Change, error)
	// SetLabel changes a display name: of a "tunnel", a "server" (peer) or
	// "self" (this server; name is ignored). IDs stay as they are.
	SetLabel(kind, name, label string) (manage.Change, error)
	SetDefaults(d config.Defaults) error
	TestTunnel(ctx context.Context, name string, o SpeedOptions, progress func(string), live func(string, float64)) ([]bench.Result, error)
	// TryTraffic sends real data through a tunnel just made, for a few
	// seconds each way, waiting for it to come up.
	TryTraffic(ctx context.Context, name string) (bench.Result, error)
	Bench(ctx context.Context, peer string, only []string, o SpeedOptions, progress func(string), live func(string, float64), partial func(bench.Result)) ([]bench.Result, error)
	// Check brings a would-be tunnel up for a few seconds and reports whether
	// traffic passes (all: every kind at once).
	// With speed set it also measures bandwidth, the way the speed test does.
	Check(ctx context.Context, req manage.TunnelRequest, all bool, speed *SpeedOptions) ([]bench.Result, error)
	// MTR traces the path under a tunnel from both of its servers.
	MTR(ctx context.Context, name string, rounds int) (manage.MTRReport, error)
	// Scout tests which shapes of traffic reach a server (a peer's name or
	// an IP), each way. When no agent there can answer, the hooks get the
	// command to run on it, and the run waits for it.
	Scout(ctx context.Context, target string, opts scout.RunOptions, h manage.ScoutHooks) (scout.RunResult, error)
	// Neoscout is the standalone tester installed on this server, or nil.
	Neoscout() *manage.Neoscout
	// ProbeMTU measures the path MTU under a tunnel and remembers it.
	ProbeMTU(ctx context.Context, name string) (MTUReport, error)
	Traffic() map[string]traffic.Summary
	// Metrics is the graphs history: keys (all when empty) over a range
	// (1h, 6h, 24h, 7d, 30d, 90d or all).
	Metrics(rng string, keys []string) (metrics.View, error)
	ResetTraffic(tunnel string) error
	System() (SystemInfo, error)
	Boost() error
	// Backup is this server's backup file (see backup.go); InspectBackup
	// tells what restoring one would do, and Restore does it (the daemon
	// restarts afterwards).
	Backup() ([]byte, error)
	InspectBackup(data []byte) (BackupPreview, error)
	Restore(data []byte, address string) (RestoreResult, error)
	// SetPeerAddress changes a destination server's public IP, and its side
	// of the tunnels (see manage.MovePeerAddress).
	SetPeerAddress(peer, address string) (manage.Change, error)

	// Downloads through a tunnel (see config.Fetch).
	FetchSettings() (FetchView, error)
	SetFetch(f config.Fetch) (manage.Change, error)
	TestFetch(ctx context.Context, host string) FetchTest

	// The panel's domain and certificate (see cert.go). PanelCert also
	// checks where domain points ("" = the current one).
	PanelCert(domain string) (CertView, error)
	IssueCert(ctx context.Context, domain string) (CertView, error)
	SetCustomCert(domain, certPEM, keyPEM string) (CertView, error)
	RemoveCert() error

	Login(user, pass string) bool
	ChangePassword(current, next string) error
	SetUser(user string) error
	// SetPanelPort saves a new panel port and returns the new URL; the panel
	// restarts on it right after responding.
	SetPanelPort(port int) (string, error)

	// Safely runs change as a safe one (see package safe): reverted on both
	// servers unless kept with KeepSafe in time.
	Safely(what string, change func() (manage.Change, error)) (manage.Change, *SafeView, error)
	// SafeStatus is the safe change waiting for confirmation, if any, and
	// how the last one ended.
	SafeStatus() (*SafeView, *safe.Outcome)
	// KeepSafe confirms a safe change from the panel; the outcome is set
	// once the peers confirmed too.
	KeepSafe(id string) (*safe.Outcome, error)
	UndoSafe(id string) (*safe.Outcome, error)
}

// SpeedOptions are a speed test's length per direction and number of
// connections, as chosen in the panel; zero means the default.
type SpeedOptions struct {
	Seconds int `json:"seconds"`
	Streams int `json:"streams"`
}

// apply sets the chosen values on o, within what the probe server allows.
func (s SpeedOptions) apply(o *bench.Options) {
	if s.Seconds > 0 {
		o.Duration = time.Duration(min(max(s.Seconds, 3), 30)) * time.Second
	}
	if s.Streams > 0 {
		o.Streams = min(s.Streams, 32)
	}
}

// length is how long the test runs each way.
func (s SpeedOptions) length() time.Duration {
	o := bench.DefaultOptions()
	s.apply(&o)
	return o.Duration
}

// SafeView is a safe change waiting for confirmation, as the panel sees it.
type SafeView struct {
	ID       string   `json:"id"`
	What     string   `json:"what"`
	Deadline int64    `json:"deadline"` // unix ms
	Peers    []string `json:"peers,omitempty"`
	Kept     bool     `json:"kept,omitempty"`
	Acked    []string `json:"acked,omitempty"`
}

type Overview struct {
	Node NodeInfo `json:"node"`
	// Master is the first server that manages this one (older panels read
	// it); Masters are all of them.
	Master  *MasterInfo  `json:"master,omitempty"`
	Masters []MasterInfo `json:"masters,omitempty"`
	// ForgetDays is after how many silent days a master is forgotten
	// here (0 = never); Gone the removed servers still to be told.
	ForgetDays int             `json:"forget_days"`
	Gone       []GoneView      `json:"gone,omitempty"`
	Revision   uint64          `json:"revision"`
	Tunnels    []TunnelView    `json:"tunnels"`
	Smart      []SmartView     `json:"smart"`
	Peers      []PeerView      `json:"peers"`
	Forwards   []ForwardView   `json:"forwards"`
	Modes      []manage.Mode   `json:"modes"`
	Ciphers    []config.Cipher `json:"ciphers"`
	Defaults   config.Defaults `json:"defaults"`
	Pools      []PoolView      `json:"pools"`
	NextName   string          `json:"next_name"` // what a new tunnel without a name is called
	Errors     []string        `json:"errors,omitempty"`
	Panel      PanelInfo       `json:"panel"`
	Commands   []CommandGroup  `json:"commands"`
	Safe       *SafeView       `json:"safe,omitempty"`      // a safe change waiting for confirmation
	SafeLast   *safe.Outcome   `json:"safe_last,omitempty"` // how the last one ended
	Install    string          `json:"install"`             // one-line installer for a new server
	// Instance is which NeoTunnel instance this panel belongs to.
	Instance InstanceView `json:"instance"`
	Repo     string       `json:"repo"`
	Channel  string       `json:"channel"`
	Time     int64        `json:"time"` // unix ms, for rate calculation
}

type NodeInfo struct {
	Name  string `json:"name"`
	Label string `json:"label,omitempty"`
	// Country is this server's flag (see PeerView.Country).
	Country     string `json:"country,omitempty"`
	CountryAuto string `json:"country_auto,omitempty"`
	CountrySet  bool   `json:"country_set,omitempty"`
	Address     string `json:"address"`
	Address6    string `json:"address6,omitempty"`
	// Detected is the public IP the server's traffic leaves from when it
	// isn't Address (see manage.OtherAddress); Follows: the daemon moves
	// Address and the tunnels to a new IP by itself (it is on this
	// server's interface).
	Detected string     `json:"detected,omitempty"`
	Follows  bool       `json:"follows,omitempty"`
	AESNI    bool       `json:"aes_ni"`
	Version  string     `json:"version"`
	Arch     string     `json:"arch"`
	Key      string     `json:"key"`
	Uptime   int64      `json:"uptime_s"`
	Load     [3]float64 `json:"load"`
	CPUs     int        `json:"cpus"`
	MemTotal uint64     `json:"mem_total"`
	MemUsed  uint64     `json:"mem_used"`
	BBR      bool       `json:"bbr"`
	// NIC is the public interface: what the datacenter counts. Rx is the
	// incoming traffic, usually the billed direction.
	NIC string `json:"nic,omitempty"`
	// NICSpeed is the card's port speed in Mbit/s (0 = the driver doesn't
	// say, as virtual cards often don't); NICDriver names the driver.
	NICSpeed  int          `json:"nic_speed,omitempty"`
	NICDriver string       `json:"nic_driver,omitempty"`
	NICToday  traffic.Pair `json:"nic_today"`
	NICMonth  traffic.Pair `json:"nic_month"`
	// Pressure is where the CPU went in the daemon's last round: packet
	// work, packets dropped for lack of CPU, and the busiest programs.
	Pressure *metrics.Pressure `json:"pressure,omitempty"`
	// NeoExit is the NeoExit program on this server (nil = not running).
	NeoExit *neoexit.Status `json:"neoexit,omitempty"`
}

// PoolView is an address pool in the panel.
type PoolView struct {
	config.AddressPool
	Builtin bool `json:"builtin,omitempty"` // ready-made: can't be changed or removed
	Tunnels int  `json:"tunnels"`           // tunnels that took their addresses from it
}

// MasterInfo is a server that manages this one, with how long it has
// been silent.
type MasterInfo = manage.MasterInfo

// GoneView is a removed server not yet told to drop this server's tunnels.
type GoneView struct {
	Name    string `json:"name"`
	Address string `json:"address"`
	Since   int64  `json:"since"`   // unix s
	Command string `json:"command"` // what removes them there by hand
}

// SmartView is a smart tunnel (config.Smart) with its live state.
type SmartView struct {
	Name       string         `json:"name"`
	Label      string         `json:"label,omitempty"`
	Peer       string         `json:"peer"` // the far server
	Master     string         `json:"master,omitempty"`
	Profile    string         `json:"profile"`
	Members    []string       `json:"members"`
	Active     string         `json:"active"`
	Since      int64          `json:"since,omitempty"`
	Pinned     string         `json:"pinned,omitempty"`
	Manual     bool           `json:"manual,omitempty"`
	Reserves   int            `json:"reserves"`
	Candidates []string       `json:"candidates,omitempty"`
	Addr       string         `json:"addr"`     // this end's fixed address
	FarAddr    string         `json:"far_addr"` // the far end's
	Switches   []smart.Switch `json:"switches,omitempty"`
	// Owned: this server made the group (it changes it; the far one only
	// follows).
	Owned bool   `json:"owned"`
	Home  string `json:"home,omitempty"`
	// Suggest is a member the tests found better, for a hand-made order:
	// "member|why".
	Suggest string `json:"suggest,omitempty"`
	// Down is since when no member answers (unix s, 0 = one does).
	Down     int64                `json:"down,omitempty"`
	Settings manage.SmartSettings `json:"settings"`
	Stats    []SmartMember        `json:"stats"`
	// Banned are protocols kept out for now, with until when (unix s).
	Banned map[string]int64 `json:"banned,omitempty"`
	// Tested is when the reserves were last tested (unix s).
	Tested int64 `json:"tested,omitempty"`
	// Dup: small UDP packets go over a reserve too (config.Smart.Dup).
	Dup bool `json:"dup,omitempty"`
}

// SmartHistory is a stretch of a smart tunnel's history: its points (a
// week's merged into half hours), the switches in it, and a summary.
type SmartHistory struct {
	Range    string         `json:"range"`
	Step     int            `json:"step"` // seconds between points
	Points   []smart.Point  `json:"points"`
	Switches []smart.Switch `json:"switches"`
	Summary  smart.Summary  `json:"summary"`
}

// SmartMember is a member of a smart tunnel as its probes and tests see it.
type SmartMember struct {
	Name    string  `json:"name"`
	Test    string  `json:"test,omitempty"` // what it was made from
	Role    string  `json:"role"`           // active, reserve
	Answers bool    `json:"answers"`
	Probed  bool    `json:"probed"`
	PingMs  float64 `json:"ping_ms"` // average of the last minutes
	P95Ms   float64 `json:"p95_ms"`
	Loss    float64 `json:"loss"`
	// The last speed test (bit/s, 0 = none).
	Up   float64 `json:"up,omitempty"`
	Down float64 `json:"down,omitempty"`
}

type TunnelView struct {
	Name    string `json:"name"`
	Label   string `json:"label,omitempty"`
	Kind    string `json:"kind"`
	Mode    string `json:"mode,omitempty"`
	Layer   int    `json:"layer"`
	Over    string `json:"over,omitempty"`
	Carrier bool   `json:"carrier"` // another tunnel runs over this one
	Peer    string `json:"peer,omitempty"`
	FarIP   string `json:"far_ip"`
	Port    uint16 `json:"port,omitempty"`
	Here4   string `json:"here4,omitempty"`
	There4  string `json:"there4,omitempty"`
	Here6   string `json:"here6,omitempty"`
	There6  string `json:"there6,omitempty"`
	MTU     int    `json:"mtu"`
	Up      bool   `json:"up"`
	Rx      uint64 `json:"rx"`
	Tx      uint64 `json:"tx"`
	Managed bool   `json:"managed"` // defined by our master, read-only here
	Error   string `json:"error,omitempty"`

	// Health is the live ping/loss through the tunnel (nil until probed).
	Health *HealthView `json:"health,omitempty"`
	// Stack lists the layers under the tunnel, bottom first (e.g. obfs, sit).
	Stack    []LayerView     `json:"stack,omitempty"`
	Settings manage.Settings `json:"settings"`
	BasePort uint16          `json:"base_port,omitempty"` // UDP port of the bottom layer
	Obfs     bool            `json:"obfs,omitempty"`
	Encrypt  string          `json:"encrypt,omitempty"` // IPsec or the kind's own encryption
	// AutoEncrypt: the daemon picks Encrypt by what passes (see Settings.Encrypt).
	AutoEncrypt bool   `json:"auto_encrypt,omitempty"`
	PathMTU     int    `json:"path_mtu,omitempty"` // measured, when probing
	WGKey       string `json:"wg_key,omitempty"`   // our WireGuard public key
	VNI         uint32 `json:"vni,omitempty"`
	// RelayPorts are the ports the tunnel's relay forwards reach the far
	// server on, tried in order (none: the fixed 7712 of older versions).
	RelayPorts []uint16 `json:"relay_ports,omitempty"`
	// Stream is a connection tunnel's live state (nil for other tunnels).
	Stream *StreamView  `json:"stream,omitempty"`
	Total  traffic.Pair `json:"total"`
	Today  traffic.Pair `json:"today"`
	Month  traffic.Pair `json:"month"`
	Tests  traffic.Pair `json:"tests"`      // speed tests, not in the totals
	Wire   uint64       `json:"wire_today"` // today's bytes on the network, overhead included
	// Limits are the on/off switch, speed limit and monthly quota; Blocked
	// means the quota ran out and the tunnel is down until next month.
	Limits   manage.Limits `json:"limits"`
	Blocked  bool          `json:"blocked,omitempty"`
	Overhead int           `json:"overhead"` // bytes each packet gains on the wire
}

// LayerView is one tunnel of a stack.
type LayerView struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	MTU  int    `json:"mtu"`
	Up   bool   `json:"up"`
}

// MTUReport is the result of a path MTU measurement.
type MTUReport struct {
	Remote   string `json:"remote"`
	PathMTU  int    `json:"path_mtu"`
	Overhead int    `json:"overhead"` // every layer of the stack, encryption included
	Best     int    `json:"best"`     // the MTU the tunnel should have
	Current  int    `json:"current"`
	Probing  bool   `json:"probing"` // the tunnel follows measurements automatically
}

// SystemInfo describes the host's network tuning.
type SystemInfo struct {
	Sysctl  []SysctlView `json:"sysctl"`
	Boosted bool         `json:"boosted"`
	Kernel  string       `json:"kernel"`
	Nft     bool         `json:"nft"`
	Ufw     bool         `json:"ufw"`
}

type SysctlView struct {
	Key  string `json:"key"`
	Want string `json:"want"`
	Have string `json:"have"`
}

type PeerView struct {
	Name     string `json:"name"`
	Label    string `json:"label,omitempty"`
	Address  string `json:"address"`
	Address6 string `json:"address6,omitempty"`
	AESNI    *bool  `json:"aes_ni,omitempty"`
	Paired   bool   `json:"paired"`
	// Smart: the server's version runs smart tunnels.
	Smart    bool   `json:"smart,omitempty"`
	InSync   bool   `json:"in_sync"`
	Applied  uint64 `json:"applied"`
	Version  string `json:"version,omitempty"`
	Arch     string `json:"arch,omitempty"`
	LastSeen int64  `json:"last_seen,omitempty"` // unix s
	Tunnels  int    `json:"tunnels"`
	// Dropped are this server's tunnels the peer removed by hand.
	Dropped []string `json:"dropped,omitempty"`
	// NeoExit is what the peer last said about its NeoExit.
	NeoExit *neoexit.Status `json:"neoexit,omitempty"`
	// Country is the flag shown: the one set here (CountrySet), else the
	// one the server reports (CountryAuto).
	Country     string `json:"country,omitempty"`
	CountryAuto string `json:"country_auto,omitempty"`
	CountrySet  bool   `json:"country_set,omitempty"`
}

type ForwardView struct {
	Tunnel string `json:"tunnel"`
	Peer   string `json:"peer,omitempty"`
	Proto  string `json:"proto"`
	Ports  string `json:"ports"`
	To     uint16 `json:"to,omitempty"`
	Target string `json:"target"` // far inner address
	Public string `json:"public"` // this node's public address
	Mode   string `json:"mode"`
	ProxyV int    `json:"proxy_version,omitempty"`
	// Listen and Auth of a socks forward (a proxy on this server).
	Listen string `json:"listen,omitempty"`
	Auth   string `json:"auth,omitempty"`
	// Traffic of this port, the client's own bytes before the tunnel wraps
	// them. Rx/Tx are absolute totals; the panel diffs them into a rate.
	Rx    uint64       `json:"rx"`
	Tx    uint64       `json:"tx"`
	Today traffic.Pair `json:"today"`
	Month traffic.Pair `json:"month"`
	// Counted is when this port's totals start (unix seconds).
	Counted int64 `json:"counted_since,omitempty"`
	// Backups are the tunnels the forward moves to when Tunnel fails, first
	// choice first (Backup is the first of them, as older panels read it),
	// Active the one it runs on now, Since when it last moved and Switches
	// its recent moves, oldest first.
	Backup   string            `json:"backup,omitempty"`
	Backups  []string          `json:"backups,omitempty"`
	Best     bool              `json:"best,omitempty"`
	ToPublic bool              `json:"to_public,omitempty"` // delivered at the far server's public address
	Active   string            `json:"active"`
	Since    int64             `json:"since,omitempty"`
	Switches []failover.Switch `json:"switches,omitempty"`
	// LastMonth is the calendar month before this one.
	LastMonth traffic.Pair `json:"last_month"`
	// Plan is the port's sale (nil = not sold); Closed why it takes no
	// traffic now ("" = open), and Period its traffic since PeriodFrom,
	// the start of the plan's period, which ends at PeriodEnd (0 = with
	// the plan).
	Plan       *config.PortPlan `json:"plan,omitempty"`
	Closed     string           `json:"closed,omitempty"`
	Period     traffic.Pair     `json:"period"`
	PeriodFrom int64            `json:"period_from,omitempty"`
	PeriodEnd  int64            `json:"period_end,omitempty"`
}

// PortHistory is a port's traffic day by day (local dates, oldest first),
// with its summary.
type PortHistory struct {
	Key     string          `json:"key"`
	Summary traffic.Summary `json:"summary"`
	Days    []traffic.Day   `json:"days"`
}

type PanelInfo struct {
	URL  string `json:"url"`
	Port int    `json:"port"`
	User string `json:"user"`
}

// CommandGroup is a set of ready-to-run shell commands shown in the panel,
// filled with this node's real names and addresses.
type CommandGroup struct {
	Title    string    `json:"title"`
	Commands []Command `json:"commands"`
}

type Command struct {
	Label string `json:"label"`
	Run   string `json:"run"`
	Where string `json:"where"` // which server to run it on
}

// HealthView is a tunnel's live ping and loss, from traffic the daemon
// sends through it (so "passes" means packets really get across).
type HealthView struct {
	Ping   float64 `json:"ping_ms"`
	Loss   float64 `json:"loss"`
	Passes bool    `json:"passes"`
	Last   int64   `json:"last"`
	// Probes is how many probes the figures come from; the panel trusts
	// them from 3 on.
	Probes int `json:"probes"`
	// Grade is ok, degraded, bad or down (see package health).
	Grade string `json:"grade,omitempty"`
	// Action is the daemon's last automatic step for the tunnel, at
	// ActionAt (unix).
	Action   string `json:"action,omitempty"`
	ActionAt int64  `json:"action_at,omitempty"`
}

// StreamView is a connection tunnel's side: who listens, on which ports,
// and its sessions and open user connections now.
type StreamView struct {
	Listens  bool     `json:"listens"` // this server listens; the far one connects
	Ports    []uint16 `json:"ports"`
	Sessions int      `json:"sessions"`
	Conns    int      `json:"conns"`
	Want     int      `json:"want"` // sessions it keeps open
	SNI      string   `json:"sni,omitempty"`
}
