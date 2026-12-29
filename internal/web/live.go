package web

import (
	"context"
	"crypto/subtle"
	"fmt"
	"neotunnel/internal/neoexit"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strings"
	"time"

	"neotunnel/internal/bench"
	"neotunnel/internal/clients"
	"neotunnel/internal/config"
	"neotunnel/internal/engine"
	"neotunnel/internal/events"
	"neotunnel/internal/failover"
	"neotunnel/internal/firewall"
	"neotunnel/internal/fleet"
	"neotunnel/internal/forward"
	"neotunnel/internal/guard"
	"neotunnel/internal/health"
	"neotunnel/internal/identity"
	"neotunnel/internal/instance"
	"neotunnel/internal/manage"
	"neotunnel/internal/metrics"
	"neotunnel/internal/mikrotik"
	"neotunnel/internal/pmtu"
	"neotunnel/internal/safe"
	"neotunnel/internal/scout"
	"neotunnel/internal/smart"
	"neotunnel/internal/sysctl"
	"neotunnel/internal/sysinfo"
	"neotunnel/internal/traffic"
	"neotunnel/internal/version"
)

// Live is the Backend for a real node.
type Live struct {
	ID      *identity.Identity
	Started time.Time
	// Problems returns the daemon's latest reconcile errors.
	Problems func() []string
	// Traffic is the daemon's traffic accounting (nil: totals unavailable).
	Store *traffic.Store
	// History is the record behind the panel's graphs (nil: no graphs).
	History *metrics.Store
	// Health is the daemon's per-tunnel ping/loss tracker.
	Health *health.Tracker
	// Reconcile asks the daemon to apply the state now.
	Reconcile func()
	// Safe confirms safe changes with peers and reverts them.
	Safe safe.Hooks
}

// Safely runs change as a safe one: the tunnels and forwards from before it
// are kept, and the daemon puts them back on both servers unless the panel
// keeps the change and the peers confirm it within safe.Wait.
func (l *Live) Safely(what string, change func() (manage.Change, error)) (manage.Change, *SafeView, error) {
	st, err := manage.Node()
	if err != nil {
		return manage.Change{}, nil, err
	}
	p, err := safe.Begin(st, what, time.Now())
	if err != nil {
		return manage.Change{}, nil, err
	}
	ch, err := change()
	if err != nil {
		safe.Cancel(p.ID)
		return ch, nil, err
	}
	var peers []string
	for _, s := range ch.Peers {
		peers = append(peers, s.Peer)
	}
	safe.SetPeers(p.ID, peers)
	p.Peers = peers
	return ch, safeView(&p), nil
}

// SafeStatus is the change waiting for confirmation and how the last one ended.
func (l *Live) SafeStatus() (*SafeView, *safe.Outcome) { return safeView(safe.Current()), safe.Last() }

// KeepSafe is the panel's confirmation of a safe change; the daemon then
// confirms with the peers, at once if they answer.
func (l *Live) KeepSafe(id string) (*safe.Outcome, error) {
	if err := safe.Keep(id); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return safe.Tick(ctx, time.Now(), l.Safe), nil
}

// UndoSafe reverts a safe change now.
func (l *Live) UndoSafe(id string) (*safe.Outcome, error) { return safe.RevertNow(id, l.Safe) }

func safeView(p *safe.Pending) *SafeView {
	if p == nil {
		return nil
	}
	return &SafeView{ID: p.ID, What: p.What, Deadline: p.Deadline.UnixMilli(), Peers: p.Peers, Kept: p.Kept, Acked: p.Acked}
}

func (l *Live) Overview() (Overview, error) {
	st, err := manage.Node()
	if err != nil {
		return Overview{}, err
	}
	ov := Overview{
		Node: NodeInfo{
			Name: st.Self, Label: st.Label, Address: st.Address, Address6: engine.PublicIPv6(), AESNI: sysinfo.AESNI(), Version: version.Version, Arch: version.Arch(),
			Key:      identity.Fingerprint(l.ID.PublicString()),
			Detected: manage.OtherAddress(st), Follows: st.AddressLocal,
			Country: st.Flag(), CountryAuto: st.Country, CountrySet: st.CountrySet != "",
		},
		Revision: st.Revision,
		Modes:    manage.Modes(),
		Ciphers:  config.Ciphers(),
		Defaults: st.D(),
		NextName: manage.FreeName(st),
		Install:  "curl -fsSL " + version.InstallURL + " | sudo bash" + instanceInstallArgs(),
		Instance: InstanceInfo(),
		Repo:     version.RepoURL,
		Channel:  version.Channel,
		Time:     time.Now().UnixMilli(),
	}
	readSystem(&ov.Node)
	ov.Node.NeoExit = neoexit.Local()
	if l.History != nil {
		if p := l.History.Pressure(); p.At > 0 {
			ov.Node.Pressure = &p
		}
	}
	if cc, _ := sysctl.Get("net.ipv4.tcp_congestion_control"); cc == "bbr" {
		ov.Node.BBR = true
	}
	ov.Pools = poolViews(st)
	ov.Masters = manage.Masters(st, time.Now())
	if len(ov.Masters) > 0 {
		ov.Master = &ov.Masters[0]
	}
	ov.ForgetDays = st.ForgetDays()
	for _, g := range st.Gone {
		ov.Gone = append(ov.Gone, GoneView{Name: g.Peer.Name, Address: g.Peer.Address, Since: g.Since.Unix(), Command: instance.Current().Command + " master forget " + st.Self})
	}
	if p := st.Panel; p != nil {
		ov.Panel = PanelInfo{URL: PanelURL(st), Port: p.Port, User: p.User}
	}
	if l.Problems != nil {
		ov.Errors = l.Problems()
	}
	var sums map[string]traffic.Summary
	if l.Store != nil {
		sums = l.Store.Summaries(time.Now())
		if s, ok := sums[traffic.NIC]; ok {
			ov.Node.NIC, ov.Node.NICToday, ov.Node.NICMonth = engine.PublicIface(), s.Today, s.Month
			ov.Node.NICSpeed, ov.Node.NICDriver = engine.IfaceSpeed(ov.Node.NIC)
		}
	}
	var hs map[string]health.State
	if l.Health != nil {
		hs = l.Health.Snapshot()
	}
	ov.Tunnels = tunnelViews(st, sums, hs)
	ov.Smart = smartViews(st)
	ov.Peers = peerViews(st)
	ov.Forwards = forwardViews(st, sums)
	ov.Commands = commands(st)
	ov.Safe, ov.SafeLast = l.SafeStatus()
	return ov, nil
}

func tunnelViews(st *config.State, sums map[string]traffic.Summary, hs map[string]health.State) []TunnelView {
	ts, _ := st.Effective()
	_, renderErrs := engine.Render(st, engine.RouteSource)
	carriers := map[string]bool{}
	for _, t := range ts {
		if t.Over != "" {
			carriers[t.Over] = true
		}
	}
	out := []TunnelView{}
	for _, t := range ts {
		me := 0
		if st.IsSelf(t.Sides[1].Node) {
			me = 1
		}
		far := t.Sides[1-me]
		v := TunnelView{
			Name: t.Name, Label: t.Label, Kind: string(t.Kind), Mode: t.Mode, Over: t.Over, Carrier: carriers[t.Name],
			Peer: far.Node, FarIP: far.Endpoint, Port: t.Port,
			Limits: manage.LimitsOf(t), Blocked: engine.Blocked(t.Name), AutoEncrypt: t.AutoEncrypt,
		}
		if ki, err := config.LookupKind(t.Kind); err == nil {
			v.Layer = ki.Layer
		}
		v.Settings, v.BasePort = manage.SettingsOf(st, t.Name)
		stack := manage.Stack(st, t.Name)
		for _, n := range stack {
			bt, ok := tunnelByName(ts, n)
			if !ok {
				continue
			}
			ls := engine.TunnelState(n)
			v.Stack = append(v.Stack, LayerView{Name: n, Kind: string(bt.Kind), MTU: ls.MTU, Up: ls.Up})
			if bt.Kind == config.KindObfs {
				v.Obfs = true
			}
			if bt.Over == "" {
				// The public address of the server at the bottom of the stack.
				v.FarIP = bt.Sides[1-me].Endpoint
				switch {
				case bt.Encrypt != "":
					v.Encrypt = bt.Encrypt
				case bt.Kind == config.KindWireGuard:
					v.Encrypt = "wireguard"
				case bt.Kind == config.KindObfs:
					v.Encrypt = "xchacha20-poly1305"
					if bt.ObfsAES {
						v.Encrypt = "aes-gcm-128"
					}
				}
				if a, err := netip.ParseAddr(v.FarIP); err == nil {
					v.PathMTU = pmtu.Cached(a)
				}
			}
		}
		if t.Kind == config.KindWireGuard {
			v.WGKey, _ = engine.WireGuardPublicKey(t, me)
		}
		if t.Kind == config.KindVXLAN || t.Kind == config.KindGENEVE {
			v.VNI = t.VNI
		}
		if t.IsStream() {
			sv := &StreamView{Listens: me == t.Listener(), Ports: t.StreamPorts(), Want: t.StreamConns(), SNI: t.SNI}
			if d, ok := engine.StreamDetail(t.Name); ok {
				sv.Sessions, sv.Conns = d.Sessions, d.Streams
			}
			v.Stream = sv
		} else {
			v.RelayPorts = t.RelayPorts
		}
		if t.MasterName != "" {
			v.Managed = true
			v.Peer = t.MasterName
		}
		if p, ok := config.Inner(t.Net4, me); ok {
			v.Here4 = p.String()
			q, _ := config.Inner(t.Net4, 1-me)
			v.There4 = q.Addr().String()
		}
		if p, ok := config.Inner(t.Net6, me); ok {
			v.Here6 = p.String()
			q, _ := config.Inner(t.Net6, 1-me)
			v.There6 = q.Addr().String()
		}
		ls := engine.TunnelState(t.Name)
		v.Up, v.MTU, v.Rx, v.Tx = ls.Up, ls.MTU, ls.RxBytes, ls.TxBytes
		if h, ok := hs[t.Name]; ok && h.Probes > 0 {
			v.Health = &HealthView{Ping: h.AvgMs, Loss: h.Loss, Passes: h.Passes, Last: h.Last, Probes: h.Probes, Grade: h.Grade, Action: h.Action, ActionAt: h.ActionAt}
		}
		if s, ok := sums[t.Name]; ok {
			v.Total, v.Today, v.Month, v.Tests = s.Total, s.Today, s.Month, s.Tests
		}
		if under, err := netip.ParseAddr(v.FarIP); err == nil {
			v.Overhead = stackOverhead(ts, stack, under.Is6(), true)
			v.Wire = wire(v.Today, v.Overhead)
		}
		for _, e := range renderErrs {
			if containsTunnel(e.Error(), t.Name) {
				v.Error = e.Error()
			}
		}
		out = append(out, v)
	}
	return out
}

func tunnelByName(ts []config.Tunnel, name string) (config.Tunnel, bool) {
	for _, t := range ts {
		if t.Name == name {
			return t, true
		}
	}
	return config.Tunnel{}, false
}

func containsTunnel(msg, name string) bool {
	return strings.HasPrefix(msg, "tunnel "+name+":")
}

func peerViews(st *config.State) []PeerView {
	out := []PeerView{}
	for _, p := range st.Peers {
		v := PeerView{
			Name: p.Name, Label: p.Label, Address: p.Address, Address6: p.Address6, AESNI: p.AESNI, Paired: p.Paired(),
			InSync: p.Paired() && p.AppliedRevision == st.Revision, Applied: p.AppliedRevision,
			Version: p.Version, Arch: p.Arch, NeoExit: neoexit.Peer(p.Name).Status, Dropped: p.Dropped,
			Country: p.Flag(), CountryAuto: p.Country, CountrySet: p.CountrySet != "", Smart: p.SmartTunnels,
		}
		if !p.LastSeen.IsZero() {
			v.LastSeen = p.LastSeen.Unix()
		}
		for _, t := range st.Tunnels {
			if _, ok := t.SideOf(p.Name); ok && t.Mode != "" {
				v.Tunnels++
			}
		}
		out = append(out, v)
	}
	return out
}

// poolViews lists the address pools with how many tunnels came from each.
func poolViews(st *config.State) []PoolView {
	out := []PoolView{}
	for _, p := range st.AllPools() {
		v := PoolView{AddressPool: p, Builtin: config.BuiltinPool(p.Name)}
		for _, t := range st.Tunnels {
			from := (t.Pool4 != "" && t.Pool4 == p.Net4) || (t.Pool6 != "" && t.Pool6 == p.Net6)
			if p.Name == config.DefaultPool {
				from = t.Pool4 == "" && t.Pool6 == ""
			}
			if from && t.Mode != "" {
				v.Tunnels++
			}
		}
		out = append(out, v)
	}
	return out
}

func forwardViews(st *config.State, sums map[string]traffic.Summary) []ForwardView {
	ts, fs := st.Effective()
	paths := failover.Load()
	out := []ForwardView{}
	for _, f := range st.SortForwards(fs) {
		v := ForwardView{Tunnel: f.Tunnel, Proto: f.Proto, Ports: f.Ports, To: f.To, Public: st.Address,
			Mode: f.ModeOf(), ProxyV: f.ProxyVersion, Listen: f.Listen, Auth: f.Auth, Backup: f.Backup, Backups: f.Backups(), Best: f.Best, ToPublic: f.Public, Active: failover.Route([]config.Forward{f}, ts, paths)[0].Tunnel}
		if p := paths[failover.Key(f)]; p != nil && f.Backup != "" {
			v.Since, v.Switches = p.Since, p.Switches
		}
		if v.Mode == config.ForwardProxy && v.ProxyV == 0 {
			v.ProxyV = 2
		}
		s, counted := sums[traffic.Port+f.Proto+"/"+f.Ports]
		if counted {
			v.Rx, v.Tx, v.Today, v.Month, v.Counted, v.LastMonth = s.Total.Rx, s.Total.Tx, s.Today, s.Month, s.Since, s.LastMonth
		}
		if p := f.Plan; p != nil {
			now := time.Now().Unix()
			v.Plan, v.Closed = p, forward.Closed(f.PortKey())
			v.PeriodFrom, v.PeriodEnd = p.PeriodStart(now), p.PeriodEnd(now)
			if counted && s.PeriodFrom == v.PeriodFrom {
				v.Period = s.Period
			}
		}
		if t, ok := tunnelByName(ts, f.Tunnel); ok {
			me := 0
			if st.IsSelf(t.Sides[1].Node) {
				me = 1
			}
			v.Peer = t.Sides[1-me].Node
			n := t.Net4
			if n == "" {
				n = t.Net6
			}
			if a, ok := config.Inner(n, 1-me); ok {
				v.Target = a.Addr().String()
			}
			switch v.Mode {
			case config.ForwardRelay:
				v.Target = "127.0.0.1" // the far node connects to its own loopback
			case config.ForwardSocks:
				v.Target = "" // wherever the program asks
			}
			if f.Public && v.Mode != config.ForwardSocks {
				v.Target = publicOf(ts, t, me)
			}
		}
		out = append(out, v)
	}
	return out
}

// commands lists the CLI equivalents of what the panel does, filled with
// this node's real names and addresses.
func commands(st *config.State) []CommandGroup {
	here := st.Self
	g := []CommandGroup{{
		Title: "روی همین سرور (" + here + ")",
		Commands: []Command{
			{"وضعیت کلی تانل‌ها و سرورها", "sudo neotunnel status", here},
			{"منوی تعاملی", "sudo neotunnel", here},
			{"ترافیک زنده و مجموع مصرف هر تانل", "sudo neotunnel traffic", here},
			{"آدرس و نام کاربری پنل", "sudo neotunnel panel info", here},
			{"تغییر رمز پنل", "sudo neotunnel panel password", here},
			{"بهینه‌سازی شبکه (BBR)", "sudo neotunnel boost", here},
			{"ارسال دوباره‌ی تنظیمات به همه‌ی سرورها", "sudo neotunnel peer sync", here},
			{"ارتقای سرورها به نسخه‌ی همین سرور", "sudo neotunnel peer upgrade", here},
			{"به‌روزرسانی NeoTunnel به آخرین نسخه", "sudo neotunnel update", here},
			{"حذف کامل NeoTunnel از این سرور", "sudo neotunnel uninstall", here},
		},
	}}
	for _, p := range st.Peers {
		cg := CommandGroup{Title: "سرور " + p.Name + " (" + p.Address + ")"}
		cg.Commands = append(cg.Commands,
			Command{"تانل 6to4 تا این سرور با فوروارد پورت 443", fmt.Sprintf("sudo neotunnel quick %s --address %s --forward 443", p.Name, p.Address), here},
			Command{"تانل 6to4 روی پورت UDP دلخواه (مثلاً 3000)", fmt.Sprintf("sudo neotunnel quick %s --port 3000", p.Name), here},
			Command{"تانل رمزنگاری‌شده (IPsec)", fmt.Sprintf("sudo neotunnel quick %s --encrypt aes-gcm-128", p.Name), here},
			Command{"تانل مبهم‌شده روی UDP (NeoObfs)", fmt.Sprintf("sudo neotunnel quick %s --obfs --port 8443", p.Name), here},
			Command{"فوروارد 443 با رد کردن IP واقعی کاربر", fmt.Sprintf("sudo neotunnel quick %s --forward 443 --forward-mode transparent", p.Name), here},
			Command{"مقایسه‌ی سرعت همه‌ی انواع تانل تا این سرور", "sudo neotunnel bench " + p.Name, here},
			Command{"دستور نصب/همگام‌سازی برای اجرا روی " + p.Name, "sudo neotunnel peer connect " + p.Name, here},
		)
		for _, t := range st.Tunnels {
			if _, ok := t.SideOf(p.Name); ok && t.Mode != "" {
				cg.Commands = append(cg.Commands,
					Command{"تست سرعت تانل " + t.Name, "sudo neotunnel test " + t.Name, here},
					Command{"پیدا کردن بهترین MTU تانل " + t.Name, "sudo neotunnel mtu " + t.Name + " --apply", here})
			}
		}
		g = append(g, cg)
	}
	// A named instance's commands run its own program.
	if in := instance.Current(); in.Named() {
		for i := range g {
			for j := range g[i].Commands {
				c := &g[i].Commands[j]
				if rest, ok := strings.CutPrefix(c.Run, "sudo neotunnel"); ok {
					c.Run = "sudo " + in.Command + rest
				}
			}
		}
	}
	return g
}

func (l *Live) AddPeer(name, address string) (fleet.Setup, error) {
	if err := manage.AddPeer(name, address); err != nil {
		return fleet.Setup{}, err
	}
	return manage.Setup(name)
}

func (l *Live) RemovePeer(name string) (manage.Change, error) { return manage.RemovePeer(name) }

func (l *Live) ForgetMaster(name string) (manage.Change, error) {
	_, ch, err := manage.ForgetMaster(name)
	return ch, err
}
func (l *Live) KeepMaster(name string, keep bool) error { return manage.KeepMaster(name, keep) }
func (l *Live) SetForgetDays(days int) error            { return manage.SetForgetDays(days) }
func (l *Live) DismissGone(name string) error           { return manage.DismissGone(name) }
func (l *Live) DropTunnel(name string) (manage.Change, error) {
	_, ch, err := manage.DropManaged(name)
	return ch, err
}
func (l *Live) RestoreTunnels(peer string, names []string) error {
	return manage.RestoreDropped(peer, names)
}

func (l *Live) PeerSetup(name string) (fleet.Setup, error) { return manage.Setup(name) }

func (l *Live) SyncPeers(names []string) []manage.PeerSync {
	st, err := manage.Node()
	if err != nil {
		return []manage.PeerSync{{Error: err.Error()}}
	}
	if len(names) == 0 {
		for _, p := range st.Peers {
			names = append(names, p.Name)
		}
	}
	return manage.Sync(st, names)
}

func (l *Live) UpgradePeer(ctx context.Context, name string) (string, error) {
	st, err := manage.Node()
	if err != nil {
		return "", err
	}
	v, err := fleet.Upgrade(ctx, l.ID, st, name)
	if err == nil {
		// Right away rather than at the next watch: what the new version can
		// do (NeoObfs on AES) is known from the status the upgrade just read.
		manage.UseObfsAES(name)
	}
	return v, err
}

func (l *Live) CreateTunnel(req manage.TunnelRequest) (manage.Change, error) {
	_, ch, err := manage.CreateTunnel(req)
	return ch, err
}

func (l *Live) UpdateTunnel(name string, set manage.Settings, port uint16) (manage.Change, error) {
	return manage.UpdateTunnel(name, set, port)
}

func (l *Live) SetLimits(name string, lim manage.Limits) (manage.Change, error) {
	ch, err := manage.SetLimits(name, lim)
	if err == nil && l.Reconcile != nil {
		l.Reconcile()
	}
	return ch, err
}

func (l *Live) CreateSmart(ctx context.Context, req manage.SmartRequest, log func(string), partial func(bench.Result)) ([]bench.Result, error) {
	g, results, _, err := manage.CreateSmart(ctx, l.ID, req, log, partial)
	if err != nil {
		return results, err
	}
	log(fmt.Sprintf("smart tunnel %s: %s active, reserves %s", g.Name, g.Members[0], strings.Join(g.Members[1:], ", ")))
	return results, nil
}

func (l *Live) RemoveSmart(name string) (manage.Change, error) { return manage.RemoveSmart(name) }

func (l *Live) SetSmart(name string, set manage.SmartSettings) (manage.Change, error) {
	return manage.SetSmart(name, set)
}

func (l *Live) SmartTakeForwards(name string, refs []manage.ForwardRef) (manage.Change, error) {
	return manage.SmartTakeForwards(name, refs)
}

func (l *Live) SmartSuggest(name string, accept bool) (manage.Change, error) {
	return manage.SmartSuggest(name, accept)
}

func (l *Live) SmartOrder(name string, members []string, pinned string) (manage.Change, error) {
	return manage.SmartOrder(name, members, pinned)
}

// SmartHistory reads a group's history from this server's files.
func (l *Live) SmartHistory(name, rng string) (SmartHistory, error) {
	st, err := config.Load()
	if err != nil {
		return SmartHistory{}, err
	}
	if !st.IsSmart(name) {
		return SmartHistory{}, fmt.Errorf("no smart tunnel named %q", name)
	}
	span := 24 * time.Hour
	if rng == "7d" {
		span = 7 * 24 * time.Hour
	} else {
		rng = "24h"
	}
	since := time.Now().Add(-span)
	ps := smart.ReadHistory(name, since)
	sws := []smart.Switch{}
	if s := smart.Load()[name]; s != nil {
		for _, w := range s.Switches {
			if w.At > since.Unix() {
				sws = append(sws, w)
			}
		}
	}
	h := SmartHistory{Range: rng, Step: int(smart.HistoryStep.Seconds()), Summary: smart.Summarize(ps, sws, since), Switches: sws}
	if rng == "7d" && smart.HistoryStep < 30*time.Minute {
		ps, h.Step = smart.Downsample(ps, 30*time.Minute), 1800
	}
	if ps == nil {
		ps = []smart.Point{}
	}
	h.Points = ps
	return h, nil
}

func smartViews(st *config.State) []SmartView {
	ss := smart.Load()
	out := []SmartView{}
	for _, g := range st.SmartGroups() {
		side, _ := g.SideOf(st.Self)
		mine, _ := g.Addr(side)
		far, _ := g.Addr(1 - side)
		v := SmartView{Name: g.Name, Label: g.Label, Peer: g.Nodes[1-side], Master: g.MasterName, Profile: g.ProfileOf(),
			Members: g.Members, Active: ss.ActiveOf(g), Pinned: g.Pinned, Manual: g.Manual, Reserves: g.ReservesOf(),
			Candidates: g.Candidates, Addr: mine.String(), FarAddr: far.String()}
		if v.Members == nil {
			v.Members = []string{}
		}
		v.Owned, v.Settings, v.Dup = g.Owned(st.Self), manage.SmartSettingsOf(g), g.DupOf()
		s := ss[g.Name]
		if s != nil {
			v.Since, v.Switches = s.Since, s.Switches
			v.Home, v.Suggest, v.Down, v.Tested = s.Home, s.Suggest, s.Down, s.LastTest
			now := time.Now().Unix()
			for t, until := range s.Banned {
				if until > now {
					if v.Banned == nil {
						v.Banned = map[string]int64{}
					}
					v.Banned[t] = until
				}
			}
		}
		v.Stats = []SmartMember{}
		for _, m := range g.Members {
			x := smart.Live.Stats(m)
			sm := SmartMember{Name: m, Test: g.Made[m], Role: "reserve", Answers: x.Answers(time.Now()), Probed: x.Sent > 0,
				PingMs: float64(x.Avg.Microseconds()) / 1000, P95Ms: float64(x.P95.Microseconds()) / 1000, Loss: x.Loss()}
			if m == v.Active {
				sm.Role = "active"
			}
			if s != nil {
				if ms, ok := s.Measured[m]; ok {
					sm.Up, sm.Down = ms.UpBps, ms.DownBps
				}
			}
			v.Stats = append(v.Stats, sm)
		}
		out = append(out, v)
	}
	return out
}

func (l *Live) RemoveTunnel(name string) (manage.Change, error) {
	_, ch, err := manage.RemoveTunnel(name)
	return ch, err
}

func (l *Live) AddForward(req manage.ForwardRequest) (manage.Change, error) {
	return manage.AddForward(req)
}

func (l *Live) UpdateForward(req manage.ForwardRequest) (manage.Change, error) {
	return manage.UpdateForward(req)
}

func (l *Live) RemoveForward(tunnel, ports string) (manage.Change, error) {
	return manage.RemoveForward(tunnel, ports)
}

func (l *Live) SetPortPlan(tunnel, ports string, p *config.PortPlan, restart bool) (manage.Change, error) {
	ch, err := manage.SetPortPlan(tunnel, ports, p, restart)
	if err == nil && l.Reconcile != nil {
		l.Reconcile() // the daemon opens or closes the port at once
	}
	return ch, err
}

func (l *Live) RenewPort(tunnel, ports string, days int, reset bool) (manage.Change, error) {
	ch, err := manage.RenewPort(tunnel, ports, days, reset)
	if err == nil && l.Reconcile != nil {
		l.Reconcile()
	}
	return ch, err
}

func (l *Live) MTR(ctx context.Context, name string, rounds int) (manage.MTRReport, error) {
	return manage.MTR(ctx, l.ID, name, rounds)
}

func (l *Live) Scout(ctx context.Context, target string, opts scout.RunOptions, h manage.ScoutHooks) (scout.RunResult, error) {
	return manage.Scout(ctx, l.ID, target, opts, h)
}

func (l *Live) Neoscout() *manage.Neoscout { return manage.FindNeoscout() }

func (l *Live) PortClients(key string) (clients.Report, error) {
	st, err := config.Load()
	if err != nil {
		return clients.Report{}, err
	}
	_, fs := st.Effective()
	for _, f := range fs {
		if f.PortKey() == key {
			r := clients.Of(map[string]clients.Port{key: clients.PortOf(f.Proto, f.Ports, forward.Expand)})[key]
			ir, _ := guard.IR()
			for i, c := range r.Clients {
				if a, err := netip.ParseAddr(c.IP); err == nil {
					r.Clients[i].IR = slices.ContainsFunc(ir, func(p netip.Prefix) bool { return p.Contains(a) })
				}
			}
			return r, nil
		}
	}
	return clients.Report{}, fmt.Errorf("no forward of %s on this server", key)
}

func (l *Live) PortHistory(key string) (PortHistory, error) {
	if l.Store == nil {
		return PortHistory{}, fmt.Errorf("traffic accounting runs in the service")
	}
	sum, days, ok := l.Store.History(traffic.Port+key, time.Now())
	if !ok {
		return PortHistory{}, fmt.Errorf("no traffic recorded for port %s yet", key)
	}
	sum.Series = nil // the graphs have it
	return PortHistory{Key: key, Summary: sum, Days: days}, nil
}

func (l *Live) SetNode(name, address string) (manage.Change, error) {
	return manage.SetNode(name, address)
}

func (l *Live) SetPeerAddress(peer, address string) (manage.Change, error) {
	_, ch, err := manage.MovePeerAddress(peer, address)
	return ch, err
}

func (l *Live) SetLabel(kind, name, label string) (manage.Change, error) {
	switch kind {
	case "tunnel":
		return manage.SetTunnelLabel(name, label)
	case "server":
		return manage.Change{}, manage.SetPeerLabel(name, label)
	case "self":
		return manage.Change{}, manage.SetSelfLabel(label)
	case "server-country":
		return manage.Change{}, manage.SetCountry(name, label)
	case "self-country":
		return manage.Change{}, manage.SetCountry("", label)
	}
	return manage.Change{}, fmt.Errorf("unknown kind %q", kind)
}

func (l *Live) SetDefaults(d config.Defaults) error { return manage.SetDefaults(d) }

func (l *Live) Login(user, pass string) bool {
	st, err := config.Load()
	if err != nil || st.Panel == nil {
		return false
	}
	// Always run bcrypt so timing doesn't reveal valid user names.
	ok := checkPassword(st.Panel.PassHash, pass)
	return ok && subtle.ConstantTimeCompare([]byte(user), []byte(st.Panel.User)) == 1
}

func (l *Live) ChangePassword(current, next string) error {
	hash, err := HashPassword(next)
	if err != nil {
		return err
	}
	_, err = config.Update(func(s *config.State) error {
		if s.Panel == nil || !checkPassword(s.Panel.PassHash, current) {
			return fmt.Errorf("current password is wrong")
		}
		s.Panel.PassHash = hash
		return nil
	})
	return err
}

func (l *Live) SetUser(user string) error {
	user = strings.TrimSpace(user)
	if len(user) < 3 || len(user) > 32 || strings.ContainsAny(user, " \t:/") {
		return fmt.Errorf("username must be 3-32 characters without spaces")
	}
	_, err := config.Update(func(s *config.State) error {
		if s.Panel == nil {
			return fmt.Errorf("panel is not set up")
		}
		s.Panel.User = user
		return nil
	})
	return err
}

func (l *Live) SetPanelPort(port int) (string, error) {
	if !PortFree(port) {
		return "", fmt.Errorf("port %d is in use or reserved", port)
	}
	st, err := config.Update(func(s *config.State) error {
		if s.Panel == nil {
			return fmt.Errorf("panel is not set up")
		}
		s.Panel.Port = port
		return nil
	})
	if err != nil {
		return "", err
	}
	return PanelURL(st), nil
}

func (l *Live) TestTunnel(ctx context.Context, name string, so SpeedOptions, progress func(string), live func(string, float64)) ([]bench.Result, error) {
	st, err := manage.Node()
	if err != nil {
		return nil, err
	}
	o := bench.DefaultOptions()
	so.apply(&o)
	o.Live = live
	r, err := bench.TestTunnel(ctx, l.ID, st, name, o, progress)
	if err != nil {
		return nil, err
	}
	return []bench.Result{r}, nil
}

func (l *Live) TryTraffic(ctx context.Context, name string) (bench.Result, error) {
	st, err := manage.Node()
	if err != nil {
		return bench.Result{}, err
	}
	return bench.Traffic(ctx, l.ID, st, name)
}

func (l *Live) Bench(ctx context.Context, peer string, only []string, so SpeedOptions, progress func(string), live func(string, float64), partial func(bench.Result)) ([]bench.Result, error) {
	st, err := manage.Node()
	if err != nil {
		return nil, err
	}
	p, ok := st.Peer(peer)
	if !ok {
		return nil, fmt.Errorf("unknown server %q", peer)
	}
	if !p.Paired() {
		return nil, fmt.Errorf("server %s is not connected yet: run its setup command first", peer)
	}
	if _, err := netip.ParseAddr(st.Address); err != nil {
		return nil, fmt.Errorf("this server's public address is unknown; set it in settings")
	}
	want := map[string]bool{}
	for _, o := range only {
		want[o] = true
	}
	o := bench.DefaultOptions()
	so.apply(&o)
	o.Live = live
	r := &bench.Runner{ID: l.ID, State: st, Peer: *p, Opts: o, Progress: progress}
	var cands []bench.Candidate
	for _, c := range bench.Candidates(st.Self, p.Name, st.Address, p.Address) {
		if len(want) == 0 || want[c.Name] {
			cands = append(cands, c)
		}
	}
	// Show every candidate as pending right away; the direct path goes first
	// as the reference.
	if partial != nil {
		for _, c := range cands {
			partial(bench.Result{Name: c.Name, Title: c.Title, Mode: c.Mode, Port: c.Port, Status: bench.StatusPending})
		}
	}
	var results []bench.Result
	if len(want) == 0 || want["direct"] {
		if partial != nil {
			partial(bench.Result{Name: "direct", Title: "Direct (no tunnel)", Status: bench.StatusMeasuring})
		}
		d := r.Baseline(ctx)
		d.Status = bench.StatusDone
		if d.Err != "" {
			d.Status = bench.StatusFailed
		}
		if partial != nil {
			partial(d)
		}
		results = append(results, d)
	}
	results = append(results, r.Compare(ctx, cands, partial)...)
	bench.Rank(results)
	return results, ctx.Err()
}

// ProbeMTU measures the path under a tunnel's stack, remembers the result
// (tunnels with MTU probing follow it) and works out the best MTU.
func (l *Live) ProbeMTU(ctx context.Context, name string) (MTUReport, error) {
	st, err := manage.Node()
	if err != nil {
		return MTUReport{}, err
	}
	return MeasureMTU(ctx, st, name, l.Reconcile)
}

// MeasureMTU is shared with the CLI.
func MeasureMTU(ctx context.Context, st *config.State, name string, changed func()) (MTUReport, error) {
	stack := manage.Stack(st, name)
	ts, _ := st.Effective()
	bottom, ok := tunnelByName(ts, stack[0])
	if !ok {
		return MTUReport{}, fmt.Errorf("unknown tunnel %q", name)
	}
	me := 0
	if st.IsSelf(bottom.Sides[1].Node) {
		me = 1
	}
	remote, err := netip.ParseAddr(bottom.Sides[1-me].Endpoint)
	if err != nil {
		return MTUReport{}, fmt.Errorf("tunnel %s has no public far end to measure", name)
	}
	m, err := pmtu.Probe(ctx, remote, nil)
	if err != nil {
		return MTUReport{}, err
	}
	if pmtu.Save(remote, m) && changed != nil {
		changed()
	}
	if bottom.Kind == config.KindObfs && bottom.Carrier == config.CarrierFakeTCP {
		if c := pmtu.CachedTCP(remote.Unmap()); c > 0 {
			m = c
		}
	}
	// Tunnels follow the measurement unless their MTU was set by hand.
	top, _ := tunnelByName(ts, name)
	rep := MTUReport{Remote: remote.String(), PathMTU: m, Current: engine.State(engine.Ifname(name)).MTU, Probing: top.MTU == 0,
		Overhead: stackOverhead(ts, stack, remote.Is6(), false)}
	rep.Best = m - rep.Overhead
	return rep, nil
}

func (l *Live) Traffic() map[string]traffic.Summary {
	if l.Store == nil {
		return map[string]traffic.Summary{}
	}
	return l.Store.Summaries(time.Now())
}

// Metrics returns the graphs history of keys (all when empty) over a range.
func (l *Live) Metrics(rng string, keys []string) (metrics.View, error) {
	if l.History == nil {
		return metrics.View{}, fmt.Errorf("graphs history is kept by the service")
	}
	return l.History.Query(rng, keys, time.Now()), nil
}

func (l *Live) ResetTraffic(tunnel string) error {
	if l.Store == nil {
		return fmt.Errorf("traffic accounting runs in the service")
	}
	l.Store.Reset(tunnel, time.Now())
	return l.Store.Save()
}

func (l *Live) System() (SystemInfo, error) {
	var si SystemInfo
	keys := make([]string, 0, len(sysctl.Boost))
	for k := range sysctl.Boost {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	si.Boosted = true
	for _, k := range keys {
		have, _ := sysctl.Get(k)
		have = strings.Join(strings.Fields(have), " ")
		si.Sysctl = append(si.Sysctl, SysctlView{Key: k, Want: sysctl.Boost[k], Have: have})
		if have != sysctl.Boost[k] {
			si.Boosted = false
		}
	}
	if b, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil {
		si.Kernel = strings.TrimSpace(string(b))
	}
	_, err := exec.LookPath("nft")
	si.Nft = err == nil
	si.Ufw = firewall.Active()
	return si, nil
}

func (l *Live) Boost() error { return sysctl.ApplyBoost() }

// stackOverhead is what every layer of a stack (bottom first) adds to a
// packet. Worst case for MTU sizing; with average padding for traffic
// estimates.
func stackOverhead(ts []config.Tunnel, stack []string, under6, avgPad bool) int {
	o := 0
	for _, n := range stack {
		t, _ := tunnelByName(ts, n)
		ki, err := config.LookupKind(t.Kind)
		if err != nil {
			continue
		}
		o += ki.OverheadFor(under6 && t.Over == "", t.Port != 0 && t.Over == "")
		if t.Kind == config.KindObfs {
			if avgPad {
				o += t.Padding / 2
			} else {
				o += t.Padding
			}
		}
		if t.Encrypt != "" && t.Kind == config.KindTCP {
			o += config.TCPTagOverhead
		} else if t.Encrypt != "" {
			o += config.ESPOverhead
		}
	}
	return o
}

// wire estimates the bytes a tunnel's traffic takes on the network,
// encapsulation included: payload plus the per-packet overhead.
func wire(p traffic.Pair, overhead int) uint64 {
	return p.Rx + p.Tx + (p.RxP+p.TxP)*uint64(overhead)
}

// Check tells within seconds whether a tunnel would connect, before it is
// created: the same stack is brought up on both ends under temporary names
// and probed. With all set it checks every kind at once instead.
func (l *Live) Check(ctx context.Context, req manage.TunnelRequest, all bool, speed *SpeedOptions) ([]bench.Result, error) {
	st, err := manage.Node()
	if err != nil {
		return nil, err
	}
	if req.Peer == "" {
		return nil, fmt.Errorf("a quick check needs NeoTunnel on the far end")
	}
	p, ok := st.Peer(req.Peer)
	if !ok {
		return nil, fmt.Errorf("unknown server %q", req.Peer)
	}
	if !p.Paired() {
		return nil, fmt.Errorf("server %s is not connected yet", req.Peer)
	}
	// The wizard's speed per profile is the speed test itself, with its
	// connections and length: a shorter run on fewer connections came out
	// far below what the tunnel carries on a long, lossy path.
	opts := bench.DefaultOptions()
	if speed != nil {
		speed.apply(&opts)
	}
	r := &bench.Runner{ID: l.ID, State: st, Peer: *p, Opts: opts, CheckOnly: speed == nil || all}
	if all {
		return r.Compare(ctx, bench.Candidates(st.Self, p.Name, st.Address, p.Address), nil), nil
	}
	if req.Obfs || req.Mode == "obfs" {
		// NeoObfs runs in the daemon, not as a temporary kernel tunnel.
		return []bench.Result{{Name: "check", Mode: req.Mode, Status: "skipped",
			Err: "NeoObfs is checked once created: use the tunnel's speed test"}}, nil
	}
	// A connection tunnel is checked like the others, as a temporary one in
	// both daemons, the same side listening, and measured over its sessions.
	req.Name, req.Forward = "nwz", ""
	_, defs, err := manage.PlanTunnel(st, req)
	if err != nil {
		return nil, err
	}
	for i := range defs {
		t := &defs[i]
		ki, _ := config.LookupKind(t.Kind)
		if ki.Carry4 {
			t.Net4 = fmt.Sprintf(instance.Current().CheckNet4, i+1)
		}
		if ki.Carry6 {
			t.Net6 = fmt.Sprintf(instance.Current().CheckNet6, i+1)
		}
		t.Key, t.VNI = instance.Current().MarkCheck<<16+uint32(i), instance.Current().MarkCheck<<8+uint32(i)
		if t.NeedsSecret() && t.Secret == "" {
			t.Secret = config.NewSecret()
		}
	}
	c := bench.Candidate{Name: "check", Title: req.Mode, Mode: req.Mode, Port: defs[0].Port, Tunnels: defs}
	return r.Compare(ctx, []bench.Candidate{c}, nil), nil
}

// MikroTik returns the RouterOS commands for a router at a tunnel's far end.
func (l *Live) MikroTik(name string) (string, error) {
	st, err := manage.Node()
	if err != nil {
		return "", err
	}
	return mikrotik.Commands(st, name)
}

// RestartTunnel takes a tunnel and the layers under it down and up again,
// on this node and on the far server, without changing any setting.
func (l *Live) RestartTunnel(ctx context.Context, name string) error {
	err := manage.RestartTunnel(ctx, l.ID, name)
	e := events.Event{Tunnel: name, Kind: events.Restart}
	if err != nil {
		e.Detail = err.Error()
	}
	events.Add(e)
	return err
}

func (l *Live) RandomPort(proto string) (uint16, error) {
	st, err := manage.Node()
	if err != nil {
		return 0, err
	}
	return manage.RandomPort(st, proto)
}

// publicOf is the public address of side side of t, from t or the tunnel
// it runs over.
func publicOf(ts []config.Tunnel, t config.Tunnel, side int) string {
	for hops := 0; hops < 8; hops++ {
		if ep := t.Sides[1-side].Endpoint; ep != "" {
			return ep
		}
		next, ok := tunnelByName(ts, t.Over)
		if t.Over == "" || !ok {
			break
		}
		t = next
	}
	return ""
}

// InstanceView tells which NeoTunnel instance a panel belongs to, and the
// names it owns on the server.
type InstanceView struct {
	Name     string `json:"name"` // "" = the default instance
	Unit     string `json:"unit"`
	Command  string `json:"command"`
	IfPrefix string `json:"if_prefix"`
	Tables   string `json:"nft_prefix"`
	PortMin  int    `json:"port_min"`
	PortMax  int    `json:"port_max"`
}

// InstanceInfo is this panel's instance.
func InstanceInfo() InstanceView {
	in := instance.Current()
	return InstanceView{Name: in.Name, Unit: in.Unit, Command: in.Command, IfPrefix: in.IfPrefix, Tables: in.NftPrefix, PortMin: in.PortMin, PortMax: in.PortMax}
}

// instanceInstallArgs makes the installer install this instance ("" for
// the default instance).
func instanceInstallArgs() string {
	if in := instance.Current(); in.Named() {
		return " -s -- --instance " + in.Name
	}
	return ""
}
