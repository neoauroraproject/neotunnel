// Package manage holds every change a user can make — peers, tunnels,
// forwards — shared by the CLI and the web panel. Each change is saved,
// applied on this node and pushed to the peers it touches; peers that can't
// be reached get a setup command instead.
package manage

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"neotunnel/internal/agent"
	"neotunnel/internal/config"
	"neotunnel/internal/engine"
	"neotunnel/internal/fleet"
	"neotunnel/internal/forward"
	"neotunnel/internal/identity"
	"neotunnel/internal/instance"
	"neotunnel/internal/portowner"
	"neotunnel/internal/service"
	"neotunnel/internal/traffic"
)

// PeerSync is the outcome of pushing a change to one peer.
type PeerSync struct {
	Peer     string       `json:"peer"`
	OK       bool         `json:"ok"`
	Revision uint64       `json:"revision,omitempty"`
	Warnings []string     `json:"warnings,omitempty"`
	Error    string       `json:"error,omitempty"`
	Setup    *fleet.Setup `json:"setup,omitempty"` // what to run on the peer when unreachable
}

// Change reports how a change landed on this node and its peers.
type Change struct {
	Errors []string   `json:"errors,omitempty"` // problems applying on this node
	Peers  []PeerSync `json:"peers,omitempty"`
	// Cleanup is set when a removed server couldn't be told to drop our
	// tunnels: what to run on it.
	Cleanup *Cleanup `json:"cleanup,omitempty"`
}

// Cleanup is how a removed server that couldn't be reached drops the
// tunnels this server set up there: by itself, whenever it answers within
// config.GoneKeep, or at once with Command run on it.
type Cleanup struct {
	Peer    string `json:"peer"`
	Command string `json:"command"`
	Error   string `json:"error"`
}

// Commit saves fn's change (bumping the revision), applies it here and pushes
// it to peers.
func Commit(peers []string, fn func(*config.State) error) (*config.State, Change, error) {
	return commit(peers, fn, "")
}

// commit is Commit; rollback names the history entry a rollback goes back
// to ("" = not a rollback).
func commit(peers []string, fn func(*config.State) error, rollback string) (*config.State, Change, error) {
	var was config.Network
	var diffs []config.Diff
	st, err := config.Update(func(s *config.State) error {
		// Peers whose own configuration this change leaves alone stay in
		// sync: the revision is global, but they have nothing new to apply.
		before := map[string]string{}
		for _, p := range s.Peers {
			if p.AppliedRevision == s.Revision {
				before[p.Name] = peerConfig(s, p.Name)
			}
		}
		// What the network was, for the history; a copy, since fn may
		// change the slices in place.
		b, _ := json.Marshal(config.NetworkOf(s))
		json.Unmarshal(b, &was)
		if err := fn(s); err != nil {
			return err
		}
		diffs = config.Diffs(was, config.NetworkOf(s))
		s.Revision++
		for i := range s.Peers {
			p := &s.Peers[i]
			if was, ok := before[p.Name]; ok && was == peerConfig(s, p.Name) {
				p.AppliedRevision = s.Revision
			}
		}
		return nil
	})
	if err != nil {
		return nil, Change{}, err
	}
	if _, err := config.Record(was, st.Revision, diffs, rollback); err != nil {
		log.Printf("history: %v", err)
	}
	var ch Change
	for _, e := range engine.Apply(st).Errors {
		ch.Errors = append(ch.Errors, e.Error())
	}
	if !engine.InDaemon() {
		// NeoObfs and EoIP tunnels and PROXY protocol relays live in the daemon.
		service.Reload()
	}
	ch.Peers = Sync(st, peers)
	return st, ch, nil
}

// Sync pushes the current configuration to peers.
func Sync(st *config.State, peers []string) []PeerSync {
	if len(peers) == 0 {
		return nil
	}
	id, err := identity.LoadOrCreate()
	if err != nil {
		return []PeerSync{{Error: err.Error()}}
	}
	var out []PeerSync
	seen := map[string]bool{}
	for _, p := range peers {
		if seen[p] {
			continue
		}
		seen[p] = true
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		resp, err := fleet.Push(ctx, id, st, p)
		cancel()
		r := PeerSync{Peer: p, OK: err == nil, Revision: resp.Revision, Warnings: resp.Errors}
		if err != nil {
			r.Error = err.Error()
			if s, serr := fleet.MakeSetup(id, p); serr == nil {
				r.Setup = &s
			}
		}
		out = append(out, r)
	}
	return out
}

// Node initializes this node's name and public address on first use.
func Node() (*config.State, error) {
	st, err := config.Load()
	if err != nil {
		return nil, err
	}
	if st.Self != "" && st.Address != "" && st.AgentPort != 0 {
		return st, nil
	}
	return config.Update(func(s *config.State) error {
		if s.Self == "" {
			s.Self = DefaultNodeName()
		}
		if s.Address == "" {
			s.Address = fleet.DetectAddress("")
		}
		// Setup links name this port, so it is picked before the first one
		// (the service listens on whatever is saved here).
		config.EnsureAgentPort(s, config.TCPPortFree)
		return nil
	})
}

var (
	nodeNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	cleanRe    = regexp.MustCompile(`[^a-z0-9-]+`)
)

func ValidNodeName(n string) error {
	if !nodeNameRe.MatchString(n) {
		return fmt.Errorf("invalid name %q: use a-z, 0-9 and '-' (max 32)", n)
	}
	return nil
}

func DefaultNodeName() string {
	h, _ := os.Hostname()
	n := strings.Trim(cleanRe.ReplaceAllString(strings.ToLower(h), "-"), "-")
	if len(n) > 32 {
		n = n[:32]
	}
	if n == "" {
		n = "node"
	}
	return n
}

// AddPeer registers a server this node will manage.
func AddPeer(name, address string) error {
	if err := ValidNodeName(name); err != nil {
		return err
	}
	if _, err := netip.ParseAddr(address); err != nil {
		return fmt.Errorf("address must be an IP: %w", err)
	}
	_, err := config.Update(func(s *config.State) error {
		if name == s.Self {
			return fmt.Errorf("%q is this server's own name", name)
		}
		if _, ok := s.Peer(name); ok {
			return fmt.Errorf("server %q already exists", name)
		}
		for _, p := range s.Peers {
			if p.Address == address {
				return fmt.Errorf("server %s already uses %s", p.Name, address)
			}
		}
		// Added back: it must not be told later to forget us.
		for _, g := range s.Gone {
			if g.Peer.Name == name || g.Peer.Address == address {
				s.DropGone(g.Peer.PublicKey)
			}
		}
		s.Peers = append(s.Peers, config.Peer{Name: name, Address: address, AgentPort: agent.DefaultPort})
		return nil
	})
	return err
}

// RemovePeer forgets a peer and removes this node's tunnels to it, there
// first: the peer is told to drop them. One that can't be reached now is
// told whenever it answers within config.GoneKeep; Change.Cleanup has the
// command that does it there at once.
func RemovePeer(name string) (Change, error) {
	st, err := Node()
	if err != nil {
		return Change{}, err
	}
	p, ok := st.Peer(name)
	if !ok {
		return Change{}, fmt.Errorf("unknown server %q", name)
	}
	peer := *p
	var left error
	if peer.Paired() {
		if id, err := identity.LoadOrCreate(); err != nil {
			left = err
		} else {
			left = fleet.Leave(context.Background(), id, peer)
		}
	}
	_, ch, err := Commit(nil, func(s *config.State) error {
		if _, ok := s.Peer(name); !ok {
			return fmt.Errorf("unknown server %q", name)
		}
		if peer.Paired() && left != nil {
			s.AddGone(peer, time.Now())
		}
		var ps []config.Peer
		for _, p := range s.Peers {
			if p.Name != name {
				ps = append(ps, p)
			}
		}
		s.Peers = ps
		var drop []string
		for _, t := range s.Tunnels {
			if _, ok := t.SideOf(name); ok {
				drop = append(drop, t.Name)
			}
		}
		removeTunnels(s, drop)
		var gs []string
		for _, g := range s.Smart {
			if _, ok := g.SideOf(name); ok {
				gs = append(gs, g.Name)
			}
		}
		removeSmart(s, gs)
		return nil
	})
	if err == nil && peer.Paired() && left != nil {
		ch.Cleanup = &Cleanup{Peer: name, Command: instance.Current().Command + " master forget " + st.Self, Error: left.Error()}
	}
	return ch, err
}

// Setup returns the commands that bring a peer to this node's configuration.
func Setup(peer string) (fleet.Setup, error) {
	if _, err := Node(); err != nil {
		return fleet.Setup{}, err
	}
	id, err := identity.LoadOrCreate()
	if err != nil {
		return fleet.Setup{}, err
	}
	return fleet.MakeSetup(id, peer)
}

// ForwardRequest forwards ports on this node through a tunnel.
type ForwardRequest struct {
	Tunnel       string `json:"tunnel"`
	Ports        string `json:"ports"`
	Proto        string `json:"proto,omitempty"` // tcp, udp, both (default)
	To           uint16 `json:"to,omitempty"`
	Mode         string `json:"mode,omitempty"` // nat (default), transparent, proxy, relay
	ProxyVersion int    `json:"proxy_version,omitempty"`
	// Backups are other tunnels to the same far server the forward moves to,
	// in this order, while Tunnel doesn't pass traffic. Backup is the same as
	// a list, separated by commas, for callers that don't give Backups.
	Backups []string `json:"backups,omitempty"`
	Backup  string   `json:"backup,omitempty"`
	// Best runs the forward on whichever of its tunnels has the best loss
	// and ping (see config.Forward).
	Best bool `json:"best,omitempty"`
	// Public delivers it at the far server's public address (see
	// config.Forward).
	Public bool `json:"public,omitempty"`
	// Listen and Auth are a socks forward's address ("" = 127.0.0.1) and
	// "user:password" ("" = none; required off loopback).
	Listen string `json:"listen,omitempty"`
	Auth   string `json:"auth,omitempty"`
	// WasTunnel and WasPorts name the forward UpdateForward changes when
	// its tunnel or ports change ("" = the same as Tunnel and Ports).
	WasTunnel string `json:"was_tunnel,omitempty"`
	WasPorts  string `json:"was_ports,omitempty"`
}

func (r *ForwardRequest) check(st *config.State) error {
	if _, err := forward.ParsePorts(r.Ports); err != nil {
		return err
	}
	for _, port := range forward.Expand(r.Ports) {
		for _, p := range st.AgentPorts() {
			if port == p {
				return fmt.Errorf("port %d is reserved for neotunnel agent", p)
			}
		}
	}
	if r.Mode == "" {
		r.Mode = st.D().ForwardMode
	}
	if r.Proto == "" {
		r.Proto = "both"
		if r.Mode == config.ForwardRelay || r.Mode == config.ForwardSocks {
			r.Proto = "tcp"
		}
	}
	if err := config.ValidForwardMode(r.Mode, r.ProxyVersion, r.Proto); err != nil {
		return err
	}
	if g, ok := st.SmartGroup(r.Tunnel); ok {
		return checkSmartForward(st, r, *g)
	}
	t, ok := st.Tunnel(r.Tunnel)
	if !ok {
		return fmt.Errorf("unknown tunnel %q", r.Tunnel)
	}
	if t.IsStream() && r.Mode != config.ForwardRelay && r.Mode != config.ForwardSocks {
		return fmt.Errorf("%s is a connection tunnel: it carries relay and proxy forwards only (no inner address for nat)", t.Name)
	}
	if r.Mode == config.ForwardTransparent && t.Sides[1].Node == "" {
		return fmt.Errorf("transparent forwarding needs NeoTunnel on the far end to route replies back")
	}
	if r.Mode == config.ForwardRelay && t.Sides[1].Node == "" {
		return fmt.Errorf("relay mode needs NeoTunnel on the far end to accept the connections")
	}
	if r.Mode == config.ForwardSocks {
		if err := checkSocks(r, *t); err != nil {
			return err
		}
	} else {
		r.Listen, r.Auth = "", ""
	}
	if (r.Mode == config.ForwardProxy || r.Mode == config.ForwardRelay) && len(forward.Expand(r.Ports)) > forward.MaxRelayPorts {
		return fmt.Errorf("proxy mode supports up to %d ports per forward", forward.MaxRelayPorts)
	}
	if r.Mode != config.ForwardSocks {
		if err := checkOwnPorts(st, *r, *t); err != nil {
			return err
		}
	}
	// A tunnel to another NeoTunnel server on one of the ports moves off
	// it afterwards (afterForward); one to a router can't.
	if err := routerPortHit(st, r.Proto, r.Ports); err != nil {
		return err
	}
	if err := checkListeners(st, *r, *t); err != nil {
		return err
	}
	if r.Mode == config.ForwardSocks {
		r.Public = false // a proxy's connections go to the internet
	}
	if r.Public {
		if err := checkPublic(st, r.Mode, *t); err != nil {
			return err
		}
	}
	if len(r.Backups) == 0 && r.Backup != "" {
		r.Backups = strings.Split(r.Backup, ",")
	}
	for i, b := range r.Backups {
		r.Backups[i] = strings.TrimSpace(b)
		if slices.Contains(r.Backups[:i], r.Backups[i]) {
			return fmt.Errorf("backup tunnel %s is listed twice", r.Backups[i])
		}
		if err := checkBackup(st, *t, r.Backups[i]); err != nil {
			return err
		}
		if b, _ := st.Tunnel(r.Backups[i]); b.IsStream() {
			if err := checkStreamBackup(st, *r, *b); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkStreamBackup checks connection tunnel b as a backup of the forward
// r: a nat, transparent or proxy forward relays its TCP on b while it is
// there (see config.Forward.RelaysOn), which needs a far server that takes
// those connections and ports clear of b's own.
func checkStreamBackup(st *config.State, r ForwardRequest, b config.Tunnel) error {
	switch r.Mode {
	case config.ForwardRelay, config.ForwardSocks:
		return nil
	case "", config.ForwardNAT, config.ForwardTransparent, config.ForwardProxy:
	default:
		return fmt.Errorf("backup %s is a connection tunnel: it can't carry %s forwards", b.Name, r.Mode)
	}
	if r.Proto == "udp" {
		return fmt.Errorf("backup %s is a connection tunnel, which carries TCP only: it can't back up a UDP forward", b.Name)
	}
	if n := len(forward.Expand(r.Ports)); n > forward.MaxRelayPorts {
		return fmt.Errorf("backup %s is a connection tunnel: on it the forward runs as a relay, which listens on up to %d ports (this one has %d)", b.Name, forward.MaxRelayPorts, n)
	}
	if far := farOf(st, b); far != "" {
		if p, ok := st.Peer(far); ok && p.Paired() && !p.StreamFallback {
			return fmt.Errorf("%s runs an older NeoTunnel that takes only relay forwards over a connection tunnel; update it first, or use relay mode", far)
		}
	}
	return checkOwnPorts(st, r, b)
}

// checkOwnPorts keeps a forward off the ports NeoTunnel itself listens on
// for its tunnel: the relay listener of either end, and a connection
// tunnel's sessions on the side that listens. A forward to one of them on
// the far end reaches that listener instead of the service there, and one
// on this server's side can't listen.
func checkOwnPorts(st *config.State, r ForwardRequest, t config.Tunnel) error {
	if t.Sides[1].Node == "" {
		return nil // nothing of NeoTunnel listens at a router's end
	}
	me := 0
	if st.IsSelf(t.Sides[1].Node) {
		me = 1
	}
	own := func(side int) []uint16 {
		if t.IsStream() {
			if t.Listener() == side {
				return t.StreamPorts()
			}
			return nil
		}
		return t.RelayPorts // either end may be a relay's exit
	}
	local, far := own(me), own(1-me)
	for _, n := range forward.Expand(r.Ports) {
		p := uint16(n)
		to := p
		if r.To != 0 {
			to = r.To
		}
		if slices.Contains(local, p) {
			return fmt.Errorf("port %d is where tunnel %s itself listens on this server; choose another port for the forward", p, t.Name)
		}
		if slices.Contains(far, to) {
			return fmt.Errorf("port %d is where tunnel %s itself listens on %s: the forward would reach the tunnel, not your service there; choose another target port", to, t.Name, t.Sides[1-me].Node)
		}
	}
	return nil
}

// checkListeners stops a forward that listens on this server itself (relay,
// proxy and socks modes, and any forward over a connection tunnel) on a
// port another program here already listens on: its listener could not
// start. A port one of this server's forwards has already is NeoTunnel's
// own listener, not another program's.
func checkListeners(st *config.State, r ForwardRequest, t config.Tunnel) error {
	m := r.Mode
	if m != config.ForwardRelay && m != config.ForwardSocks && m != config.ForwardProxy && !t.IsStream() {
		return nil
	}
	held := map[string]bool{}
	for _, k := range st.OtherListeners() {
		held[k] = true
	}
	ours := map[int]bool{}
	for _, f := range st.Forwards {
		if f.Node == st.Self {
			for p := range expand(f.Ports) {
				ours[p] = true
			}
		}
	}
	protos := []string{"tcp"}
	if m == config.ForwardProxy && r.Proto != "tcp" {
		protos = []string{"tcp", "udp"}
		if r.Proto == "udp" {
			protos = []string{"udp"}
		}
	}
	for p := range expand(r.Ports) {
		if ours[p] {
			continue
		}
		for _, pr := range protos {
			k := config.PortKey(pr, uint16(p))
			if !held[k] && !held[k+config.LoopbackSuffix] {
				continue
			}
			who := portowner.Describe(pr, uint16(p))
			if who == "" {
				who = "another program"
			}
			return fmt.Errorf("%s port %d on this server is already used by %s: in %s mode this server itself listens on the port (the far server only connects to its own), so stop that program here or forward another port",
				strings.ToUpper(pr), p, who, m)
		}
	}
	return nil
}

// checkPublic checks a forward in mode over t that goes to the far server's
// public address. Relays connect to it there; other modes route it through
// the tunnel by a mark, which a few kinds would put on their own outer
// packets too (see forward.Public).
func checkPublic(st *config.State, mode string, t config.Tunnel) error {
	switch mode {
	case config.ForwardTransparent:
		return fmt.Errorf("a transparent forward can't go to the far server's public address; use nat, proxy or relay")
	case config.ForwardRelay:
		return nil
	}
	if t.IsStream() {
		return nil // only relays run on it
	}
	for cur, hops := t, 0; hops < 8; hops++ {
		if k := cur.Kind; k == config.KindVXLAN || k == config.KindGENEVE || k == config.KindL2TPv3 {
			return fmt.Errorf("a forward to the far server's public address can't run over %s; use relay mode, or another kind of tunnel", k)
		}
		next, ok := st.Tunnel(cur.Over)
		if cur.Over == "" || !ok {
			break
		}
		cur = *next
	}
	return nil
}

// checkSocks checks a SOCKS/HTTP proxy: one port, NeoTunnel on the far end
// (its connections leave from there), and a password unless only programs
// on this server can reach it.
func checkSocks(r *ForwardRequest, t config.Tunnel) error {
	if len(forward.Expand(r.Ports)) != 1 {
		return fmt.Errorf("a proxy listens on one port")
	}
	if t.Sides[1].Node == "" {
		return fmt.Errorf("a proxy needs NeoTunnel on the far end: its connections leave from there")
	}
	if r.Listen != "" {
		a, err := netip.ParseAddr(r.Listen)
		if err != nil {
			return fmt.Errorf("listen address %q is not an IP address", r.Listen)
		}
		if a == netip.AddrFrom4([4]byte{127, 0, 0, 1}) {
			r.Listen = ""
		} else if r.Auth == "" && !a.IsLoopback() {
			return fmt.Errorf("a proxy others can reach needs a user and password (user:password)")
		}
	}
	if r.Auth != "" {
		if u, p, ok := strings.Cut(r.Auth, ":"); !ok || u == "" || p == "" || len(u) > 255 || len(p) > 255 {
			return fmt.Errorf("auth must be user:password")
		}
	}
	return nil
}

// checkBackup checks that backup can stand in for tunnel t: another tunnel
// between this server and the same far server.
func checkBackup(st *config.State, t config.Tunnel, backup string) error {
	b, ok := st.Tunnel(backup)
	if !ok {
		return fmt.Errorf("unknown backup tunnel %q", backup)
	}
	if b.Name == t.Name {
		return fmt.Errorf("the backup must be another tunnel than %s", t.Name)
	}
	if _, ok := b.SideOf(st.Self); !ok {
		return fmt.Errorf("backup tunnel %s does not start on this server", backup)
	}
	if farOf(st, *b) != farOf(st, t) {
		return fmt.Errorf("backup tunnel %s goes to %s, not to %s like %s", backup, farOf(st, *b), farOf(st, t), t.Name)
	}
	return nil
}

// farOf names the tunnel's far server: its node, or its address when it
// doesn't run NeoTunnel.
func farOf(st *config.State, t config.Tunnel) string {
	me, _ := t.SideOf(st.Self)
	if far := t.Sides[1-me]; far.Node != "" {
		return far.Node
	}
	return t.Sides[1-me].Endpoint
}

// AddForward forwards ports on this node through a tunnel. The tunnel's far
// end is updated too: a transparent forward needs its return path there.
func AddForward(r ForwardRequest) (Change, error) {
	st, err := Node()
	if err != nil {
		return Change{}, err
	}
	if err := r.check(st); err != nil {
		return Change{}, err
	}
	_, ch, err := Commit(pathPeers(st, r.Tunnel), func(s *config.State) error {
		if _, ok := s.SmartGroup(r.Tunnel); !ok {
			t, ok := s.Tunnel(r.Tunnel)
			if !ok {
				return fmt.Errorf("unknown tunnel %q", r.Tunnel)
			}
			relaySecret(s, t, r.Mode)
		}
		for _, n := range r.Backups {
			if b, ok := s.Tunnel(n); ok {
				relaySecret(s, b, r.Mode)
			}
		}
		if err := portsFree(s, r.Ports, r.Proto, ""); err != nil {
			return err
		}
		f := config.Forward{Node: s.Self, Tunnel: r.Tunnel, Proto: r.Proto, Ports: r.Ports,
			To: r.To, Mode: r.Mode, ProxyVersion: r.ProxyVersion, Listen: r.Listen, Auth: r.Auth, Best: r.Best, Public: r.Public}
		f.SetBackups(r.Backups)
		s.Forwards = append(s.Forwards, f)
		return nil
	})
	if err == nil {
		afterForward(&ch)
	}
	return ch, err
}

// UpdateForward changes the forward of WasPorts on WasTunnel: its ports,
// tunnel, how it reaches the far end (mode, PROXY protocol version, target
// port, protocol), backup and, for a proxy, its address and password.
func UpdateForward(r ForwardRequest) (Change, error) {
	st, err := Node()
	if err != nil {
		return Change{}, err
	}
	r.Ports = strings.TrimSpace(r.Ports)
	if r.WasTunnel == "" {
		r.WasTunnel = r.Tunnel
	}
	if r.WasPorts == "" {
		r.WasPorts = r.Ports
	}
	if err := r.check(st); err != nil {
		return Change{}, err
	}
	peers := pathPeers(st, r.Tunnel)
	if was, ok := st.Tunnel(r.WasTunnel); ok && r.WasTunnel != r.Tunnel {
		// The old far end drops what it kept for the forward (its return path).
		for _, p := range st.PeersOf(*was) {
			if !slices.Contains(peers, p) {
				peers = append(peers, p)
			}
		}
	}
	var wasKey, nowKey string
	_, ch, err := Commit(peers, func(s *config.State) error {
		for i, f := range s.Forwards {
			if f.Node == s.Self && f.Tunnel == r.WasTunnel && f.Ports == r.WasPorts {
				if t, ok := s.Tunnel(r.Tunnel); ok {
					relaySecret(s, t, r.Mode)
				}
				for _, n := range r.Backups {
					if b, ok := s.Tunnel(n); ok {
						relaySecret(s, b, r.Mode)
					}
				}
				was := f.PortKey()
				wasKey = was
				f.Tunnel, f.Ports = r.Tunnel, r.Ports
				f.Proto, f.To, f.Mode, f.ProxyVersion = r.Proto, r.To, r.Mode, r.ProxyVersion
				f.SetBackups(r.Backups)
				f.Listen, f.Auth, f.Best, f.Public = r.Listen, r.Auth, r.Best, r.Public
				s.Forwards[i] = f
				nowKey = f.PortKey()
				// The port keeps its place in the list under its new key.
				if at := slices.Index(s.PortOrder, was); at >= 0 {
					s.PortOrder[at] = f.PortKey()
				}
				return portsFreeExcept(s, i)
			}
		}
		return fmt.Errorf("no forward of %s on %s", r.WasPorts, r.WasTunnel)
	})
	if err == nil {
		afterForward(&ch)
	}
	if err == nil && wasKey != "" && wasKey != nowKey {
		// The port's traffic, and a buyer's quota period, go with it.
		if err := traffic.RequestRename(traffic.Port+wasKey, traffic.Port+nowKey); err != nil {
			log.Printf("keep the traffic of port %s: %v", wasKey, err)
		}
	}
	return ch, err
}

// relaySecret gives a tunnel the secret its relay forwards' keys come from
// (tunnels that encrypt nothing have none).
// It also gives the tunnel relay ports of its own when the far server's
// version takes them, so its relay doesn't go to the fixed 7712.
func relaySecret(s *config.State, t *config.Tunnel, mode string) {
	if mode != config.ForwardRelay && mode != config.ForwardSocks {
		return
	}
	if t.Secret == "" {
		t.Secret = config.NewSecret()
	}
	if !t.IsStream() && takesRelayPorts(s, *t) {
		s.EnsureRelayPorts(t)
	}
}

// takesRelayPorts reports whether t's far server listens on a tunnel's own
// relay ports (a version that has them).
func takesRelayPorts(s *config.State, t config.Tunnel) bool {
	me, ok := t.SideOf(s.Self)
	if !ok {
		return false
	}
	p, ok := s.Peer(t.Sides[1-me].Node)
	return ok && p.StreamTunnels
}

// EnsureRelayPorts moves the relays of this server's tunnels off the fixed
// port 7712: each tunnel whose relay or proxy forwards use it, and whose
// far server's version can, gets random ports of its own. It returns the
// tunnels it changed (none: nothing was saved).
func EnsureRelayPorts() ([]string, Change, error) {
	st, err := Node()
	if err != nil {
		return nil, Change{}, err
	}
	need := func(s *config.State) []int {
		used := map[string]bool{}
		for _, f := range s.Forwards {
			if f.Node == s.Self && (f.ModeOf() == config.ForwardRelay || f.ModeOf() == config.ForwardSocks) {
				for _, n := range f.Paths() {
					used[n] = true
				}
			}
		}
		if f, ok := s.FetchActive(); ok {
			used[f.Tunnel] = true
		}
		var out []int
		for i, t := range s.Tunnels {
			if used[t.Name] && !t.IsStream() && t.Secret != "" && len(t.RelayPorts) == 0 && takesRelayPorts(s, t) {
				out = append(out, i)
			}
		}
		return out
	}
	idx := need(st)
	if len(idx) == 0 {
		return nil, Change{}, nil
	}
	var peers, names []string
	for _, i := range idx {
		peers = append(peers, st.PeersOf(st.Tunnels[i])...)
	}
	_, ch, err := Commit(peers, func(s *config.State) error {
		names = nil
		for _, i := range need(s) {
			if s.EnsureRelayPorts(&s.Tunnels[i]) {
				names = append(names, s.Tunnels[i].Name)
			}
		}
		return nil
	})
	return names, ch, err
}

// portsFreeExcept checks forward i against the others on this node.
func portsFreeExcept(s *config.State, i int) error {
	f := s.Forwards[i]
	others := append(append([]config.Forward(nil), s.Forwards[:i]...), s.Forwards[i+1:]...)
	saved := s.Forwards
	s.Forwards = others
	err := portsFree(s, f.Ports, f.Proto, "")
	s.Forwards = saved
	return err
}

// RemoveForward deletes the forward of ports on tunnel.
func RemoveForward(tunnel, ports string) (Change, error) {
	st, err := Node()
	if err != nil {
		return Change{}, err
	}
	_, ch, err := Commit(pathPeers(st, tunnel), func(s *config.State) error {
		var fs []config.Forward
		found := false
		for _, f := range s.Forwards {
			if f.Node == s.Self && f.Tunnel == tunnel && f.Ports == ports {
				found = true
				continue
			}
			fs = append(fs, f)
		}
		if !found {
			return fmt.Errorf("no forward of %s on %s", ports, tunnel)
		}
		s.Forwards = fs
		return nil
	})
	return ch, err
}

// SetDefaults saves the options new tunnels and forwards start with.
func SetDefaults(d config.Defaults) error {
	if d.Encrypt != "" && d.Encrypt != config.EncryptAuto {
		if _, err := config.LookupCipher(d.Encrypt); err != nil {
			return err
		}
	}
	if d.Padding < 0 || d.Padding > 255 {
		return fmt.Errorf("padding must be 0-255 bytes")
	}
	if d.AutoWait < 0 || d.AutoWait > 1440 {
		return fmt.Errorf("the wait on each encryption step must be 1-1440 minutes")
	}
	if err := config.ValidForwardMode(d.ForwardMode, 0, "both"); err != nil {
		return err
	}
	_, err := config.Update(func(s *config.State) error {
		if d.Pool == config.DefaultPool {
			d.Pool = ""
		}
		if _, ok := s.LookupPool(d.Pool); d.Pool != "" && !ok {
			return fmt.Errorf("unknown address pool %q", d.Pool)
		}
		s.Defaults = &d
		return nil
	})
	return err
}

// portsFree rejects forwarding a port twice on this node.
func portsFree(s *config.State, ports, proto, skipTunnel string) error {
	want := expand(ports)
	for _, f := range s.Forwards {
		if f.Node != s.Self || f.Tunnel == skipTunnel || !protoOverlap(f.Proto, proto) {
			continue
		}
		for p := range expand(f.Ports) {
			if want[p] {
				return fmt.Errorf("port %d is already forwarded to %s", p, f.Tunnel)
			}
		}
	}
	// Another NeoTunnel instance on this server forwarding the port would
	// take its packets (or lose them to this one).
	for _, o := range siblingStates() {
		for _, f := range o.st.Forwards {
			if f.Node != o.st.Self || !protoOverlap(f.Proto, proto) {
				continue
			}
			for p := range expand(f.Ports) {
				if want[p] {
					return fmt.Errorf("port %d is already forwarded by %s", p, o.what)
				}
			}
		}
		if o.st.Panel != nil && want[o.st.Panel.Port] {
			return fmt.Errorf("port %d is the panel of %s", o.st.Panel.Port, o.what)
		}
	}
	return nil
}

type sibling struct {
	what string
	st   *config.State
}

// siblingStates are the other NeoTunnel instances on this server (none
// on a server with only the default instance), read-only.
func siblingStates() []sibling {
	var out []sibling
	for _, in := range instance.Siblings() {
		st, err := config.LoadDir(in.Dir)
		if err != nil {
			continue
		}
		what := "the default NeoTunnel (neotunnel)"
		if in.Named() {
			what = "NeoTunnel instance " + in.Name + " (" + in.Command + ")"
		}
		out = append(out, sibling{what, st})
	}
	return out
}

func protoOverlap(a, b string) bool {
	return a == b || a == "both" || b == "both" || a == "" || b == ""
}

func expand(ports string) map[int]bool {
	out := map[int]bool{}
	for _, f := range strings.Split(ports, ",") {
		var lo, hi int
		if n, _ := fmt.Sscanf(strings.TrimSpace(f), "%d-%d", &lo, &hi); n == 2 {
			for p := lo; p <= hi && p-lo < 65536; p++ {
				out[p] = true
			}
		} else if n == 1 {
			out[lo] = true
		}
	}
	return out
}

// peerConfig is what a peer receives, for telling whether a change concerns it.
func peerConfig(s *config.State, peer string) string {
	ts, fs := s.ForPeer(peer)
	b, _ := json.Marshal(struct {
		T []config.Tunnel
		F []config.Forward
		S []config.Smart
	}{ts, fs, s.ForPeerSmart(peer)})
	return string(b)
}
