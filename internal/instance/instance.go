// Package instance is the one place that names everything a NeoTunnel
// instance owns on a server: its state directory, systemd unit, program,
// interface names, nftables tables, routing rules and marks, ports and
// files.
//
// The default instance ("", what NeoTunnel always was) keeps every name it
// ever had. A named instance (--instance NAME, or NEOTUNNEL_INSTANCE=NAME)
// runs beside it on the same server with names of its own, none of which
// the default instance (or NeoFast's agent) uses, so neither ever touches
// the other's tunnels, rules or ports:
//
//	                  default              neofast
//	state             /etc/neotunnel       /etc/neotunnel-neofast
//	unit              neotunnel.service    neotunnel-neofast.service
//	interfaces        nt-*, ntx-*          nf-*, nfx-*
//	nft tables        neotunnel*           neotunnel_neofast*
//	ip rules          7695-7700            7795-7800
//	marks / tables    0x4e54..0x4e57xxxx   0x4e60..0x4e63xxxx
//
// The instance is decided once, before anything else runs (package init
// reads the command line and the environment), so every package-level
// name derived from it is right from the start. A named instance records
// its identity in instance.json in its state directory; the daemon and
// every command read it from there, so they always agree.
package instance

import (
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Env names the instance when no --instance flag is given.
const Env = "NEOTUNNEL_INSTANCE"

// Flag is the global command-line flag naming the instance.
const Flag = "instance"

// IdentityFile is the file in a named instance's state directory that
// records its identity.
const IdentityFile = "instance.json"

// Instance is every per-instance identifier. The zero Name is the default
// instance.
type Instance struct {
	Name string `json:"name"` // "" = the default instance
	// Slot numbers the named instance's ranges (0 = default; neofast = 1).
	Slot int `json:"slot"`

	Dir     string `json:"dir"`      // state directory
	RunDir  string `json:"run_dir"`  // runtime files (/run/...)
	Unit    string `json:"unit"`     // systemd unit, without ".service"
	Binary  string `json:"binary"`   // where install.sh puts the program
	Command string `json:"command"`  // what to type to run this instance's CLI
	LogTag  string `json:"log_tag"`  // journal identifier
	Process string `json:"process"`  // the daemon's process name (comm, 15 chars)
	Sysctl  string `json:"sysctl"`   // boost's sysctl.d file
	Modules string `json:"modules"`  // modules-load.d file
	Update  string `json:"update"`   // panel update log
	KeySalt string `json:"key_salt"` // GRE key / VNI derivation salt

	IfPrefix    string `json:"if_prefix"`    // tunnel interfaces
	BenchPrefix string `json:"bench_prefix"` // temporary test tunnels
	// Interface aliases that tag what the instance owns.
	AliasPersistent string `json:"alias_persistent"`
	AliasBench      string `json:"alias_bench"`
	AliasUser       string `json:"alias_user"`

	NftPrefix string `json:"nft_prefix"` // nftables tables: NftPrefix[_suffix]

	// ip rule priorities (see engine/public_linux.go, returns_linux.go).
	PrioPublic int `json:"prio_public"`
	PrioOuter  int `json:"prio_outer"`
	PrioMain   int `json:"prio_main"`
	PrioReturn int `json:"prio_return"`

	// Mark classes (top 16 bits of a fwmark, which is also the routing
	// table id): return paths, transparent forwards, public forwards,
	// test tunnels' keys.
	MarkClass       uint32 `json:"mark_class"`       // returns: MarkClass<<16 | hash
	MarkTransparent uint32 `json:"mark_transparent"` // the one transparent mark
	MarkPublic      uint32 `json:"mark_public"`      // publics: MarkPublic | hash
	MarkCheck       uint32 `json:"mark_check"`       // keys of the wizard's checks
	FetchMark       uint32 `json:"fetch_mark"`       // the downloads listener's own sockets
	BenchKeyBase    uint32 `json:"bench_key_base"`   // speed tests' GRE keys
	BenchVNIBase    uint32 `json:"bench_vni_base"`   // speed tests' VNIs

	LaneProto      int    `json:"lane_proto"`       // route protocol of lane routes
	IPsecPolicyPri int    `json:"ipsec_policy_pri"` // xfrm policy priority
	SPIBase        uint32 `json:"spi_base"`         // ESP SPIs: SPIBase | 24 bits

	// Fixed ports.
	LegacyAgentPort int `json:"legacy_agent_port"`
	ProbePort       int `json:"probe_port"`
	RelayPort       int `json:"relay_port"`
	FetchPort       int `json:"fetch_port"`
	BenchPort       int `json:"bench_port"` // first of 6 test ports
	// Random ports (agent, panel, relays, connection tunnels): [PortMin, PortMax).
	PortMin int `json:"port_min"`
	PortMax int `json:"port_max"`
	// Where new tunnels' ports start, by kind.
	WGPort   int `json:"wg_port"`
	ObfsPort int `json:"obfs_port"`
	TCPPort  int `json:"tcp_port"`

	// Inner address pools.
	Pool4   string `json:"pool4"`
	Pool172 string `json:"pool_172"`
	Pool192 string `json:"pool_192"`
	Pool100 string `json:"pool_100"`
	// Inner subnets of speed tests and of the wizard's checks: formats
	// taking the test's number.
	BenchNet4 string `json:"bench_net4"`
	BenchNet6 string `json:"bench_net6"`
	CheckNet4 string `json:"check_net4"`
	CheckNet6 string `json:"check_net6"`
	// SmartPool4 is where smart tunnels' fixed addresses come from: a /30
	// per group, that stays while its members change (see config.Smart).
	SmartPool4 string `json:"smart_pool4"`
}

// Named reports whether this is a named (not the default) instance.
func (i *Instance) Named() bool { return i.Name != "" }

// Table is the nftables table name for suffix ("" = the main table).
func (i *Instance) Table(suffix string) string {
	if suffix == "" {
		return i.NftPrefix
	}
	return i.NftPrefix + "_" + suffix
}

// Tables are every nftables table the instance may create.
func (i *Instance) Tables() []string {
	var out []string
	for _, s := range TableSuffixes {
		out = append(out, i.Table(s))
	}
	return out
}

// TableSuffixes are the instance's nftables tables after its prefix.
var TableSuffixes = []string{"", "fetch", "ipsec", "raw", "seen", "plans", "guard", "dup"}

// IfGlob and BenchGlob are the nftables wildcards of the instance's
// interfaces ("nt-*").
func (i *Instance) IfGlob() string    { return i.IfPrefix + "*" }
func (i *Instance) BenchGlob() string { return i.BenchPrefix + "*" }

// OwnsIfname reports whether an interface name is in the instance's space.
func (i *Instance) OwnsIfname(n string) bool {
	return strings.HasPrefix(n, i.IfPrefix) || strings.HasPrefix(n, i.BenchPrefix)
}

// Priorities are the instance's ip rule priorities, lowest first.
func (i *Instance) Priorities() []int {
	return []int{i.PrioPublic, i.PrioOuter, i.PrioMain, i.PrioReturn}
}

// OwnsMark reports whether a fwmark (or routing table id) is one of the
// instance's.
func (i *Instance) OwnsMark(m uint32) bool {
	c := m >> 16
	return c >= i.MarkClass && c <= i.MarkCheck
}

// UnitPath is the systemd unit file.
func (i *Instance) UnitPath() string { return "/etc/systemd/system/" + i.Unit + ".service" }

// FixedPorts are the ports the instance's daemon may listen on whatever
// its configuration says (the legacy agent port only on old nodes).
func (i *Instance) FixedPorts() []int {
	out := []int{i.ProbePort, i.RelayPort, i.FetchPort}
	for p := i.BenchPort; p < i.BenchPort+6; p++ {
		out = append(out, p)
	}
	return out
}

// Default is the default instance: exactly the names NeoTunnel always had.
func Default() *Instance {
	return &Instance{
		Dir: "/etc/neotunnel", RunDir: "/run/neotunnel", Unit: "neotunnel",
		Binary: "/usr/local/bin/neotunnel", Command: "neotunnel", LogTag: "neotunnel", Process: "neotunnel",
		Sysctl: "/etc/sysctl.d/90-neotunnel.conf", Modules: "/etc/modules-load.d/neotunnel.conf",
		Update: "/var/log/neotunnel-update.log", KeySalt: "neotunnel/",
		IfPrefix: "nt-", BenchPrefix: "ntx-",
		AliasPersistent: "neotunnel:", AliasBench: "neotunnel-bench:", AliasUser: "neotunnel-user:",
		NftPrefix:  "neotunnel",
		PrioPublic: 7695, PrioOuter: 7698, PrioMain: 7699, PrioReturn: 7700,
		MarkClass: 0x4e54, MarkTransparent: 0x4e550001, MarkPublic: 0x4e560000, MarkCheck: 0x4e57,
		FetchMark: 0x4e54f001, BenchKeyBase: 0x4e540000, BenchVNIBase: 0x4e5400,
		LaneProto: 77, IPsecPolicyPri: 0x4e54, SPIBase: 0x4e000000,
		LegacyAgentPort: 7710, ProbePort: 7711, RelayPort: 7712, FetchPort: 7713, BenchPort: 40417,
		PortMin: 20000, PortMax: 60000,
		WGPort: 51820, ObfsPort: 30443, TCPPort: 31443,
		Pool4: "10.77.0.0/16", Pool172: "172.27.0.0/16", Pool192: "192.168.77.0/24", Pool100: "100.77.0.0/16",
		BenchNet4: "10.78.%d.0/30", BenchNet6: "fd4e:5400:%x::/64", CheckNet4: "10.79.%d.0/30", CheckNet6: "fd4e:5700:%x::/64",
		SmartPool4: "10.76.0.0/16",
	}
}

// MaxSlot is the highest slot a named instance can have.
const MaxSlot = 39

var nameRe = regexp.MustCompile(`^[a-z][a-z0-9]{0,11}$`)

// ValidName checks a named instance's name: 1-12 of a-z and 0-9, starting
// with a letter, so every name made from it stays a valid unit, file,
// table and alias name.
func ValidName(name string) error {
	if !nameRe.MatchString(name) || name == "default" {
		return fmt.Errorf("invalid instance name %q: use 1-12 characters a-z and 0-9, starting with a letter (not \"default\")", name)
	}
	return nil
}

var prefixRe = regexp.MustCompile(`^[a-z][a-z0-9]?-$`)

// reservedStems are interface name starts that other software uses: a
// prefix there would make the instance take their interfaces for its own.
var reservedStems = []string{"lo", "en", "et", "wl", "ww", "br", "do", "ve", "vx", "wg", "tu", "ta", "gr", "ip", "si", "l2", "ge", "bo", "vl", "ib", "ov", "ca", "fl", "cn", "ku", "sl", "ha", "dumm", "nlmon", "ifb", "gre", "erspan"}

// ValidPrefix checks an interface prefix for a named instance: 2-3
// characters ending in '-' ("nf-"), so a tunnel name of up to 10
// characters, its lanes and its test interface fit Linux's 15, and not
// overlapping the default instance's nt- and ntx-.
func ValidPrefix(p string) error {
	if !prefixRe.MatchString(p) {
		return fmt.Errorf("invalid interface prefix %q: 1-2 characters a-z/0-9 and a '-' (like nf-)", p)
	}
	stem := strings.TrimSuffix(p, "-")
	for _, r := range reservedStems {
		if strings.HasPrefix(stem, r) || strings.HasPrefix(r, stem) && len(stem) >= 2 {
			return fmt.Errorf("interface prefix %q looks like other software's interfaces (%s...)", p, r)
		}
	}
	d := Default()
	mine := []string{p, benchPrefix(p)}
	for _, a := range mine {
		for _, b := range []string{d.IfPrefix, d.BenchPrefix} {
			if strings.HasPrefix(a, b) || strings.HasPrefix(b, a) {
				return fmt.Errorf("interface prefix %q overlaps the default instance's %s", p, b)
			}
		}
	}
	return nil
}

func benchPrefix(p string) string { return strings.TrimSuffix(p, "-") + "x-" }

// SlotFor is the slot a named instance gets unless its identity records
// another: neofast is 1, others 2..MaxSlot from their name.
func SlotFor(name string) int {
	if name == "neofast" {
		return 1
	}
	h := fnv.New32a()
	h.Write([]byte(name))
	return 2 + int(h.Sum32()%uint32(MaxSlot-1))
}

// DefaultPrefix is the interface prefix a named instance gets unless told
// otherwise: nf- for neofast, n<letter>- for the others.
func DefaultPrefix(name string, slot int) string {
	if name == "neofast" {
		return "nf-"
	}
	const letters = "abcdeghijkmopqrsuvwyz" // no f (neofast), l (nlmon), n, t (nt-), x
	// 21 letters after n, then after m: every slot its own prefix.
	stem := "n"
	if slot/len(letters) > 0 {
		stem = "m"
	}
	return stem + string(letters[slot%len(letters)]) + "-"
}

// Identity is what a named instance records about itself.
type Identity struct {
	Name     string `json:"name"`
	Slot     int    `json:"slot"`
	IfPrefix string `json:"if_prefix"`
}

// Derive computes every identifier of an instance. name "" is the default
// instance (prefix and slot are then ignored); for a named one, prefix ""
// and slot 0 take the defaults for the name.
func Derive(name, prefix string, slot int) (*Instance, error) {
	if name == "" {
		return Default(), nil
	}
	if err := ValidName(name); err != nil {
		return nil, err
	}
	if slot == 0 {
		slot = SlotFor(name)
	}
	if slot < 1 || slot > MaxSlot {
		return nil, fmt.Errorf("instance slot %d out of range 1-%d", slot, MaxSlot)
	}
	if prefix == "" {
		prefix = DefaultPrefix(name, slot)
	}
	if err := ValidPrefix(prefix); err != nil {
		return nil, err
	}
	d := Default()
	unit := "neotunnel-" + name
	class := uint32(0x4e60 + 4*(slot-1))
	bin := "/usr/local/bin/" + unit
	proc := filepath.Base(bin)
	if len(proc) > 15 {
		proc = proc[:15]
	}
	off := 100 * slot
	return &Instance{
		Name: name, Slot: slot,
		Dir: "/etc/" + unit, RunDir: "/run/" + unit, Unit: unit,
		Binary: bin, Command: unit, LogTag: unit, Process: proc,
		Sysctl: "/etc/sysctl.d/90-" + unit + ".conf", Modules: "/etc/modules-load.d/" + unit + ".conf",
		Update: "/var/log/" + unit + "-update.log", KeySalt: "neotunnel/" + name + "/",
		IfPrefix: prefix, BenchPrefix: benchPrefix(prefix),
		// "neotunnel@name:" never starts with any default alias.
		AliasPersistent: "neotunnel@" + name + ":", AliasBench: "neotunnel@" + name + "-bench:", AliasUser: "neotunnel@" + name + "-user:",
		NftPrefix:  "neotunnel_" + name,
		PrioPublic: d.PrioPublic + off, PrioOuter: d.PrioOuter + off, PrioMain: d.PrioMain + off, PrioReturn: d.PrioReturn + off,
		MarkClass: class, MarkTransparent: (class+1)<<16 | 1, MarkPublic: (class + 2) << 16, MarkCheck: class + 3,
		FetchMark: class<<16 | 0xf001, BenchKeyBase: class << 16, BenchVNIBase: class << 8,
		LaneProto: 210 + slot, IPsecPolicyPri: d.IPsecPolicyPri + 0x10*slot,
		// From the NAME's usual slot, not the slot in use: both ends of an
		// IPsec link derive the same SPIs, and two servers may give the same
		// instance different slots (a slot is moved when its ports are taken).
		SPIBase:         uint32(0x4e+SlotFor(name)) << 24,
		LegacyAgentPort: d.LegacyAgentPort + off, ProbePort: d.ProbePort + off, RelayPort: d.RelayPort + off,
		FetchPort: d.FetchPort + off, BenchPort: d.BenchPort + off,
		// Above the kernel's ephemeral range (32768-60999) and the default
		// instance's 20000-60000.
		PortMin: 61000, PortMax: 65000,
		WGPort: 61820, ObfsPort: 62443, TCPPort: 63443,
		// The default instance has 10.77 (tunnels), 10.78 (tests), 10.79
		// (checks); NeoFast's clients 10.66.
		Pool4:     fmt.Sprintf("10.%d.0.0/16", 80+slot),
		Pool172:   pool172(slot),
		Pool192:   fmt.Sprintf("192.168.%d.0/24", 77+slot),
		Pool100:   fmt.Sprintf("100.%d.0.0/16", 77+slot),
		BenchNet4: fmt.Sprintf("10.%d.%%d.0/30", 130+slot),
		BenchNet6: fmt.Sprintf("fd4e:%02x00:%%x::/64", class&0xff),
		CheckNet4: fmt.Sprintf("10.%d.%%d.0/30", 180+slot),
		CheckNet6: fmt.Sprintf("fd4e:%02x00:%%x::/64", (class+3)&0xff),
		// A quarter of one of 10.120-129, which nothing else takes.
		SmartPool4: fmt.Sprintf("10.%d.%d.0/18", 120+slot/4, (slot%4)*64),
	}, nil
}

// pool172 is a named instance's 172 pool: 172.28.0.0/16 for neofast's
// slot 1, a /20 of 172.29-31 for every other slot, so no two slots (nor
// the default instance's 172.27) share one.
func pool172(slot int) string {
	if slot == 1 {
		return "172.28.0.0/16"
	}
	i := slot - 2
	return fmt.Sprintf("172.%d.%d.0/20", 29+i/16, (i%16)*16)
}

// Identity is what to record for i.
func (i *Instance) Identity() Identity {
	return Identity{Name: i.Name, Slot: i.Slot, IfPrefix: i.IfPrefix}
}

// ReadIdentity reads a named instance's identity from dir (nil when none
// was recorded yet).
func ReadIdentity(dir string) (*Identity, error) {
	b, err := os.ReadFile(filepath.Join(dir, IdentityFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var id Identity
	if err := json.Unmarshal(b, &id); err != nil {
		return nil, fmt.Errorf("parse %s: %w", filepath.Join(dir, IdentityFile), err)
	}
	return &id, nil
}

// Save records i's identity in dir (its state directory, or the one
// NEOTUNNEL_DIR names). The default instance has none.
func (i *Instance) Save(dir string) error {
	if !i.Named() {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(i.Identity(), "", "  ")
	tmp := filepath.Join(dir, "."+IdentityFile+".tmp")
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, IdentityFile))
}

// Load derives a named instance from the identity recorded in dir, or from
// its name alone when none is recorded yet.
func Load(name, dir string) (*Instance, error) {
	if name == "" {
		return Default(), nil
	}
	if err := ValidName(name); err != nil {
		return nil, err
	}
	id, err := ReadIdentity(dir)
	if err != nil {
		return nil, err
	}
	if id == nil {
		return Derive(name, "", 0)
	}
	if id.Name != name {
		return nil, fmt.Errorf("%s belongs to instance %q, not %q", dir, id.Name, name)
	}
	return Derive(name, id.IfPrefix, id.Slot)
}

// Pools are the instance's built-in inner address pools, by name.
func (i *Instance) Pools() [][2]string {
	return [][2]string{{"default", i.Pool4}, {"172", i.Pool172}, {"192", i.Pool192}, {"100", i.Pool100}}
}

// Overlaps reports what of i's names another instance o also uses (empty
// when they can run side by side).
func (i *Instance) Overlaps(o *Instance) []string {
	var out []string
	add := func(f string, a ...any) { out = append(out, fmt.Sprintf(f, a...)) }
	if i.Dir == o.Dir {
		add("state directory %s", i.Dir)
	}
	if i.Unit == o.Unit {
		add("unit %s", i.Unit)
	}
	for _, a := range []string{i.IfPrefix, i.BenchPrefix} {
		for _, b := range []string{o.IfPrefix, o.BenchPrefix} {
			if strings.HasPrefix(a, b) || strings.HasPrefix(b, a) {
				add("interface prefix %s / %s", a, b)
			}
		}
	}
	for _, t := range i.Tables() {
		for _, u := range o.Tables() {
			if t == u {
				add("nft table %s", t)
			}
		}
	}
	for _, p := range i.Priorities() {
		for _, q := range o.Priorities() {
			if p == q {
				add("ip rule priority %d", p)
			}
		}
	}
	if i.MarkClass <= o.MarkCheck && o.MarkClass <= i.MarkCheck {
		add("fwmark range 0x%04x-0x%04x", i.MarkClass, i.MarkCheck)
	}
	if i.LaneProto == o.LaneProto {
		add("route protocol %d", i.LaneProto)
	}
	if i.IPsecPolicyPri == o.IPsecPolicyPri {
		add("IPsec policy priority %d", i.IPsecPolicyPri)
	}
	if i.SPIBase == o.SPIBase {
		add("IPsec SPI range 0x%08x", i.SPIBase)
	}
	fixed := map[int]bool{}
	for _, p := range o.FixedPorts() {
		fixed[p] = true
	}
	for _, p := range i.FixedPorts() {
		if fixed[p] {
			add("port %d", p)
		}
	}
	for _, a := range i.Pools() {
		pa := netip.MustParsePrefix(a[1])
		for _, b := range o.Pools() {
			if pa.Overlaps(netip.MustParsePrefix(b[1])) {
				add("address pool %s", a[1])
			}
		}
	}
	return out
}

// NeoFast's agent owns these (see NeoFast's pkg/proto): an instance must
// never use them.
const (
	NeoFastPrioFirst = 7400
	NeoFastPrioLast  = 7499
	NeoFastMarkClass = 0x4e46
)

// ClashesNeoFast lists what of i's names NeoFast's agent uses.
func (i *Instance) ClashesNeoFast() []string {
	var out []string
	for _, p := range i.Priorities() {
		if p >= NeoFastPrioFirst && p <= NeoFastPrioLast {
			out = append(out, fmt.Sprintf("ip rule priority %d", p))
		}
	}
	if NeoFastMarkClass >= i.MarkClass && NeoFastMarkClass <= i.MarkCheck {
		out = append(out, "fwmark class 0x4e46")
	}
	for _, t := range i.Tables() {
		if t == "neofast" {
			out = append(out, "nft table neofast")
		}
	}
	return out
}
