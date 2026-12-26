package manage

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"neotunnel/internal/bench"
	"neotunnel/internal/config"
	"neotunnel/internal/events"
	"neotunnel/internal/forward"
	"neotunnel/internal/identity"
	"neotunnel/internal/smart"
)

// SmartRequest makes a smart tunnel to a server.
type SmartRequest struct {
	Name     string   `json:"name"`
	Label    string   `json:"label,omitempty"`
	Peer     string   `json:"peer"`
	Profile  string   `json:"profile,omitempty"`
	Reserves int      `json:"reserves,omitempty"`
	Allow    []string `json:"allow,omitempty"`
	Deny     []string `json:"deny,omitempty"`
	// Quick only checks that each protocol passes, without a speed test:
	// the shortest ping wins.
	Quick bool `json:"quick,omitempty"`
	// Forward, Proto: ports forwarded on the new group (optional).
	Forward string `json:"forward,omitempty"`
	Proto   string `json:"proto,omitempty"`
	// Move brings forwards of other tunnels to the same server over to it.
	Move []ForwardRef `json:"move,omitempty"`
}

// SmartOptions is the first test of a smart tunnel: shorter than a full
// speed test, since it only has to rank the protocols.
func SmartOptions() bench.Options {
	o := bench.DefaultOptions()
	o.Pings, o.Duration, o.Streams = 30, 4*time.Second, 4
	return o
}

// pathPeers are the servers a forward on the tunnel or smart tunnel named
// name must be pushed to: a tunnel's far end; none for a smart tunnel, whose
// nat and proxy forwards its far end has nothing to do for.
func pathPeers(st *config.State, name string) []string {
	if t, ok := st.Tunnel(name); ok {
		return st.PeersOf(*t)
	}
	return nil
}

func checkSmartForward(st *config.State, r *ForwardRequest, g config.Smart) error {
	if r.Mode != config.ForwardNAT && r.Mode != config.ForwardProxy {
		return fmt.Errorf("a smart tunnel carries nat and proxy forwards for now")
	}
	if len(r.Backups) > 0 || r.Backup != "" || r.Best || r.Public {
		return fmt.Errorf("a smart tunnel picks its member itself: no backups, best path or public address on its forwards")
	}
	r.Listen, r.Auth = "", ""
	if r.Mode == config.ForwardProxy && len(forward.Expand(r.Ports)) > forward.MaxRelayPorts {
		return fmt.Errorf("proxy mode supports up to %d ports per forward", forward.MaxRelayPorts)
	}
	for _, m := range g.Members {
		if t, ok := st.Tunnel(m); ok {
			if err := checkOwnPorts(st, *r, *t); err != nil {
				return err
			}
		}
	}
	return routerPortHit(st, r.Proto, r.Ports)
}

// validSmartName checks a new group's name: an interface name like a
// tunnel's, used by no tunnel or group.
func validSmartName(st *config.State, name string) error {
	if err := config.ValidName(name); err != nil {
		return err
	}
	if usedNames(st)[name] {
		return fmt.Errorf("%q is already the name of a tunnel or smart tunnel", name)
	}
	return nil
}

// memberName is a free name for a group's member: the group's name (cut
// to fit a stack's layers) and a number.
func memberName(st *config.State, group string, taken map[string]bool) string {
	base := group
	if len(base) > 6 {
		base = strings.TrimRight(base[:6], "-")
	}
	used := usedNames(st)
	for i := 1; ; i++ {
		n := fmt.Sprintf("%s-%d", base, i)
		if !used[n] && !used[n+"-6"] && !used[n+"-o"] && !used[n+"-w"] && !taken[n] {
			return n
		}
	}
}

// SmartTests are the first tests a group of g's choices runs against peer.
func SmartTests(st *config.State, g config.Smart, p config.Peer) []bench.Candidate {
	var out []bench.Candidate
	for _, c := range bench.Candidates(st.Self, p.Name, st.Address, p.Address) {
		if smart.Allowed(g, c.Name) && c.Tunnels[len(c.Tunnels)-1].Net4 != "" {
			out = append(out, c)
		}
	}
	return out
}

// CreateSmart tests the protocols to req.Peer, makes the best one the
// group's active member and the next ones (the first from another family)
// its reserves, all at once, and the group with its fixed addresses.
// report gets every test result as it changes.
func CreateSmart(ctx context.Context, id *identity.Identity, req SmartRequest, progress func(string), report func(bench.Result)) (config.Smart, []bench.Result, Change, error) {
	st, err := Node()
	if err != nil {
		return config.Smart{}, nil, Change{}, err
	}
	req.Name = strings.TrimSpace(req.Name)
	if err := validSmartName(st, req.Name); err != nil {
		return config.Smart{}, nil, Change{}, err
	}
	if !config.ValidSmartProfile(req.Profile) {
		return config.Smart{}, nil, Change{}, fmt.Errorf("profile must be balanced, speed or gaming")
	}
	if req.Reserves < 0 || req.Reserves > config.MaxReserves {
		return config.Smart{}, nil, Change{}, fmt.Errorf("a smart tunnel keeps 1 or %d reserves", config.MaxReserves)
	}
	p, ok := st.Peer(req.Peer)
	if !ok {
		return config.Smart{}, nil, Change{}, fmt.Errorf("unknown server %q", req.Peer)
	}
	if !p.Paired() {
		return config.Smart{}, nil, Change{}, fmt.Errorf("server %s is not connected yet: run its setup command first", req.Peer)
	}
	if !p.SmartTunnels {
		return config.Smart{}, nil, Change{}, fmt.Errorf("%s runs an older NeoTunnel without smart tunnels; update it first", req.Peer)
	}
	if _, err := netip.ParseAddr(st.Address); err != nil {
		return config.Smart{}, nil, Change{}, fmt.Errorf("this server's public address is unknown; set it in settings")
	}
	var fwd ForwardRequest
	if req.Forward != "" {
		fwd = ForwardRequest{Tunnel: req.Name, Ports: req.Forward, Proto: req.Proto, Mode: config.ForwardNAT}
		if _, err := forward.ParsePorts(fwd.Ports); err != nil {
			return config.Smart{}, nil, Change{}, err
		}
		if fwd.Proto == "" {
			fwd.Proto = "both"
		}
		if err := portsFree(st, fwd.Ports, fwd.Proto, ""); err != nil {
			return config.Smart{}, nil, Change{}, err
		}
	}
	g := config.Smart{Name: req.Name, Label: strings.TrimSpace(req.Label), Nodes: [2]string{st.Self, p.Name},
		Profile: req.Profile, Reserves: req.Reserves, Allow: req.Allow, Deny: req.Deny}
	if g.Profile == config.SmartBalanced {
		g.Profile = ""
	}
	if _, err := smartMoves(st, g, req.Move); err != nil {
		return config.Smart{}, nil, Change{}, err // before minutes of tests
	}
	tests := SmartTests(st, g, *p)
	if len(tests) == 0 {
		return config.Smart{}, nil, Change{}, fmt.Errorf("no protocol left to test: check the allowed and denied ones")
	}
	r := &bench.Runner{ID: id, State: st, Peer: *p, Opts: SmartOptions(), Progress: progress, CheckOnly: req.Quick}
	results := r.Compare(ctx, tests, report)
	if err := ctx.Err(); err != nil {
		return config.Smart{}, results, Change{}, err
	}
	var passed []smart.Measured
	var why []string
	for _, res := range results {
		if res.Err != "" || (res.Status != bench.StatusDone && res.Status != bench.StatusPassed) {
			why = append(why, fmt.Sprintf("%s: %s", res.Name, strings.TrimSpace(res.Err)))
			continue
		}
		passed = append(passed, smart.Measured{Name: res.Name, Mode: res.Mode, Port: res.Port,
			PingMs: float64(res.Latency.Avg.Microseconds()) / 1000, JitterMs: float64(res.Latency.Jitter.Microseconds()) / 1000,
			Loss: res.Latency.Loss(), UpBps: res.Up, DownBps: res.Down})
	}
	if len(passed) == 0 {
		return config.Smart{}, results, Change{}, fmt.Errorf("no protocol passes between this server and %s (%s)", p.Name, strings.Join(why, "; "))
	}
	members, cands := smart.Pick(g.ProfileOf(), passed, g.ReservesOf())
	var skipped []string
	st, ch, err := Commit([]string{p.Name}, func(s *config.State) error {
		if err := validSmartName(s, g.Name); err != nil {
			return err
		}
		g := g
		skipped = nil
		taken := map[string]bool{}
		// In order of preference; one the kernel can't run next to a tunnel
		// already there (keyless SIT or IPIP between the same two servers,
		// which the test measured through that tunnel) gives its place to
		// the next.
		for _, m := range append(slices.Clone(members), cands...) {
			if len(g.Members) == 1+g.ReservesOf() {
				g.Candidates = append(g.Candidates, m.Name)
				continue
			}
			name, err := addMember(s, &g, *p, m.Name, m.Mode, taken)
			if err != nil {
				skipped = append(skipped, fmt.Sprintf("%s: %v", m.Name, err))
				continue
			}
			taken[name] = true
		}
		if len(g.Members) == 0 {
			return fmt.Errorf("no protocol that passed can be made next to the tunnels already there (%s)", strings.Join(skipped, "; "))
		}
		if err := s.AllocateSmart(&g); err != nil {
			return err
		}
		s.Smart = append(s.Smart, g)
		if err := moveForwards(s, g, req.Move); err != nil {
			return err
		}
		if req.Forward != "" {
			if err := portsFree(s, fwd.Ports, fwd.Proto, ""); err != nil {
				return err
			}
			s.Forwards = append(s.Forwards, config.Forward{Node: s.Self, Tunnel: g.Name, Proto: fwd.Proto, Ports: fwd.Ports})
		}
		return nil
	})
	if err != nil {
		return config.Smart{}, results, Change{}, err
	}
	if len(req.Move) > 0 {
		afterForward(&ch)
	}
	made, _ := st.SmartGroup(g.Name)
	ss := smart.Load()
	gs := ss.Get(made.Name)
	for _, m := range passed {
		gs.Measured = setMeasured(gs.Measured, m.Name, m)
		for member, test := range made.Made {
			if test == m.Name {
				gs.Measured = setMeasured(gs.Measured, member, m)
			}
		}
	}
	if err := smart.Save(ss); err != nil && progress != nil {
		progress("smart: " + err.Error())
	}
	for _, sk := range skipped {
		if progress != nil {
			progress("not made: " + sk)
		}
	}
	events.Add(events.Event{Tunnel: made.Name, Kind: events.Created, Detail: "smart: " + strings.Join(made.Members, ", ")})
	return *made, results, ch, nil
}

// RemoveSmart removes a smart tunnel with its members and its forwards, on
// both ends.
func RemoveSmart(name string) (Change, error) {
	st, err := Node()
	if err != nil {
		return Change{}, err
	}
	g, ok := st.SmartGroup(name)
	if !ok {
		if st.IsSmart(name) {
			return Change{}, fmt.Errorf("smart tunnel %q is managed by its main server; change it there", name)
		}
		return Change{}, fmt.Errorf("unknown smart tunnel %q", name)
	}
	_, ch, err := Commit([]string{g.Nodes[1]}, func(s *config.State) error {
		removeSmart(s, []string{name})
		return nil
	})
	return ch, err
}

// removeSmart drops the groups named, their members (with the layers
// under them) and the forwards on them.
func removeSmart(s *config.State, names []string) {
	var drop []string
	for _, n := range names {
		g, ok := s.SmartGroup(n)
		if !ok {
			continue
		}
		for _, m := range g.Members {
			drop = append(drop, Dependents(s, m)...)
			for t, ok := s.Tunnel(m); ok && t.Over != ""; t, ok = s.Tunnel(t.Over) {
				drop = append(drop, t.Over)
			}
		}
	}
	removeTunnels(s, drop)
	s.Smart = slices.DeleteFunc(s.Smart, func(g config.Smart) bool { return slices.Contains(names, g.Name) })
	s.Forwards = slices.DeleteFunc(s.Forwards, func(f config.Forward) bool { return slices.Contains(names, f.Tunnel) })
}

// SmartOrder sets a group's members in the order of preference (all of
// them), and the member it is pinned to ("" = none). A hand-made order
// stays: later tests only suggest another.
func SmartOrder(name string, members []string, pinned string) (Change, error) {
	st, err := Node()
	if err != nil {
		return Change{}, err
	}
	g, ok := st.SmartGroup(name)
	if !ok {
		return Change{}, fmt.Errorf("unknown smart tunnel %q", name)
	}
	if members != nil {
		a, b := slices.Clone(members), slices.Clone(g.Members)
		slices.Sort(a)
		slices.Sort(b)
		if !slices.Equal(a, b) {
			return Change{}, fmt.Errorf("give every member of %s once: %s", name, strings.Join(g.Members, ", "))
		}
	}
	if pinned != "" && !slices.Contains(g.Members, pinned) {
		return Change{}, fmt.Errorf("%s is not a member of %s", pinned, name)
	}
	_, ch, err := Commit([]string{g.Nodes[1]}, func(s *config.State) error {
		g, ok := s.SmartGroup(name)
		if !ok {
			return fmt.Errorf("unknown smart tunnel %q", name)
		}
		if members != nil {
			g.Members, g.Manual = members, true
		}
		g.Pinned = pinned
		return nil
	})
	return ch, err
}

func setMeasured(ms map[string]smart.Measured, key string, m smart.Measured) map[string]smart.Measured {
	if ms == nil {
		ms = map[string]smart.Measured{}
	}
	ms[key] = m
	return ms
}

// addMember plans a member of g made from test (mode builds it) and adds
// its tunnels to s.
func addMember(s *config.State, g *config.Smart, p config.Peer, test, mode string, taken map[string]bool) (string, error) {
	treq := TunnelRequest{Peer: p.Name, Mode: mode, Name: memberName(s, g.Name, taken)}
	treq.Encrypt = config.EncryptAuto // plain until the path needs more; kinds with a cipher of their own keep it
	switch test {
	case "6to4-udp", "l2tpv3-udp":
		// On UDP (FOU for 6to4), on a port of its own.
		treq.Port = FreePort(s, config.KindWireGuard, p.Name)
	case "obfs-tcp":
		treq.Carrier = config.CarrierFakeTCP
	case "obfs-dns":
		treq.Carrier = config.CarrierDNS
	case "wireguard":
		// Not WireGuard's own port, the first one networks block: the test
		// that chose it ran on a high port too, and must hold for this one.
		treq.Port = smartPort(s, p.Name)
	}
	treq.Settings.normalize()
	name, defs, err := PlanTunnel(s, treq)
	if err != nil {
		return "", err
	}
	for i := range defs {
		if err := s.Allocate(&defs[i]); err != nil {
			return "", err
		}
		s.Tunnels = append(s.Tunnels, defs[i])
	}
	g.Members = append(g.Members, name)
	if g.Made == nil {
		g.Made = map[string]string{}
	}
	g.Made[name] = test
	return name, nil
}

// smartPort is a random free UDP port at both ends (0 = let the tunnel take
// its kind's default).
func smartPort(s *config.State, peer string) uint16 {
	to := config.Tunnel{Sides: [2]config.Side{{Node: s.Self}, {Node: peer}}}
	taken := takenPorts(s, peer)
	for range 50 {
		p, err := RandomPort(s, "udp")
		if err != nil {
			return 0
		}
		if !s.PeerTakes(to, p, false) && !config.Taken(taken, to, config.PortKey("udp", p)) {
			return p
		}
	}
	return 0
}

// testModes maps the tests between this server and p to the modes that
// build them.
func testModes(st *config.State, p config.Peer) map[string]string {
	out := map[string]string{}
	for _, c := range bench.Candidates(st.Self, p.Name, st.Address, p.Address) {
		out[c.Name] = c.Mode
	}
	return out
}

// SmartPool is what a group can make a new member from, best first: its
// candidates, then the other tests it allows that no member runs, leaving
// out those banned.
func SmartPool(st *config.State, g config.Smart, banned func(test string) bool) []string {
	p, ok := st.Peer(g.Nodes[1])
	if !ok {
		return nil
	}
	have := map[string]bool{}
	for _, t := range g.Made {
		have[t] = true
	}
	var out []string
	add := func(t string) {
		if !have[t] && !banned(t) && smart.Allowed(g, t) {
			have[t] = true
			out = append(out, t)
		}
	}
	for _, t := range g.Candidates {
		add(t)
	}
	for _, c := range SmartTests(st, g, *p) {
		add(c.Name)
	}
	return out
}

// SmartAddMembers makes up to most new members of a group from tests (see
// SmartPool), trying them in order, and returns their names. A test that
// can't be made next to the tunnels there is skipped for the next. ok is
// whether the far server took the change (without it the members can't
// work).
func SmartAddMembers(group string, tests []string, most int) (names []string, ok bool, err error) {
	st, err := Node()
	if err != nil {
		return nil, false, err
	}
	g, found := st.SmartGroup(group)
	if !found {
		return nil, false, fmt.Errorf("unknown smart tunnel %q", group)
	}
	p, found := st.Peer(g.Nodes[1])
	if !found {
		return nil, false, fmt.Errorf("unknown server %q", g.Nodes[1])
	}
	modes := testModes(st, *p)
	_, ch, err := Commit([]string{p.Name}, func(s *config.State) error {
		g, found := s.SmartGroup(group)
		if !found {
			return fmt.Errorf("unknown smart tunnel %q", group)
		}
		names = nil
		taken := map[string]bool{}
		for _, t := range tests {
			if len(names) == most {
				break
			}
			mode, found := modes[t]
			if !found {
				continue
			}
			name, err := addMember(s, g, *p, t, mode, taken)
			if err != nil {
				continue
			}
			taken[name] = true
			names = append(names, name)
			g.Candidates = slices.DeleteFunc(g.Candidates, func(c string) bool { return c == t })
		}
		if len(names) == 0 {
			return fmt.Errorf("none of %s can be made next to the tunnels there", strings.Join(tests, ", "))
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	ok = len(ch.Peers) > 0 && ch.Peers[0].OK
	for _, n := range names {
		events.Add(events.Event{Tunnel: group, Kind: events.Created, Detail: "smart member " + n, Auto: true})
	}
	return names, ok, nil
}

// SmartDropMembers removes members from a group, with their tunnels; their
// tests go back to the end of its candidates.
func SmartDropMembers(group string, members []string) error {
	st, err := Node()
	if err != nil {
		return err
	}
	g, found := st.SmartGroup(group)
	if !found {
		return fmt.Errorf("unknown smart tunnel %q", group)
	}
	_, _, err = Commit([]string{g.Nodes[1]}, func(s *config.State) error {
		g, found := s.SmartGroup(group)
		if !found {
			return fmt.Errorf("unknown smart tunnel %q", group)
		}
		var drop []string
		for _, m := range members {
			if !slices.Contains(g.Members, m) {
				continue
			}
			if len(g.Members) == 1 {
				break // the last member stays
			}
			drop = append(drop, Dependents(s, m)...)
			for t, ok := s.Tunnel(m); ok && t.Over != ""; t, ok = s.Tunnel(t.Over) {
				drop = append(drop, t.Over)
			}
			g.Members = slices.DeleteFunc(g.Members, func(x string) bool { return x == m })
			if g.Pinned == m {
				g.Pinned = ""
			}
			if t := g.Made[m]; t != "" {
				if !slices.Contains(g.Candidates, t) {
					g.Candidates = append(g.Candidates, t)
				}
				delete(g.Made, m)
			}
		}
		removeTunnels(s, drop)
		return nil
	})
	return err
}

// SmartSettings are a group's choices besides its members.
type SmartSettings struct {
	Label     string   `json:"label"`
	Profile   string   `json:"profile"`
	Reserves  int      `json:"reserves"`
	Sense     string   `json:"sense"`
	BackAfter int      `json:"back_after"` // seconds, 0 = default
	Stick     bool     `json:"stick"`
	TestEvery int      `json:"test_every"` // hours, 0 = default, -1 = never
	TestMB    int      `json:"test_mb"`    // 0 = default
	Allow     []string `json:"allow"`
	Deny      []string `json:"deny"`
	// Dup: config.DupOn, config.DupOff or "" (the profile's default).
	Dup string `json:"dup"`
	// Manual false hands the order back to the tests.
	Manual bool `json:"manual"`
}

// SmartSettingsOf is a group's settings.
func SmartSettingsOf(g config.Smart) SmartSettings {
	return SmartSettings{Label: g.Label, Profile: g.ProfileOf(), Reserves: g.ReservesOf(), Sense: g.Sense,
		BackAfter: g.BackAfter, Stick: g.Stick, TestEvery: g.TestEvery, TestMB: g.TestMB, Allow: g.Allow, Deny: g.Deny, Manual: g.Manual, Dup: g.Dup}
}

// SetSmart changes a group's settings; its daemon makes or drops reserves
// to match.
func SetSmart(name string, set SmartSettings) (Change, error) {
	switch {
	case !config.ValidSmartProfile(set.Profile):
		return Change{}, fmt.Errorf("profile must be balanced, speed or gaming")
	case set.Reserves < 1 || set.Reserves > config.MaxReserves:
		return Change{}, fmt.Errorf("a smart tunnel keeps 1 or %d reserves", config.MaxReserves)
	case !config.ValidSense(set.Sense):
		return Change{}, fmt.Errorf("sensitivity must be fast, normal or careful")
	case set.BackAfter < 0 || set.BackAfter > 3600:
		return Change{}, fmt.Errorf("the wait before going back is 0 to 3600 seconds")
	case set.TestEvery < -1 || set.TestEvery > 48:
		return Change{}, fmt.Errorf("tests run every 1 to 48 hours, or never (-1)")
	case set.TestMB < 0 || set.TestMB > 100000:
		return Change{}, fmt.Errorf("the daily test cap is up to 100000 MB")
	case !config.ValidDup(set.Dup):
		return Change{}, fmt.Errorf("dup must be on, off or empty")
	}
	st, err := Node()
	if err != nil {
		return Change{}, err
	}
	g, ok := st.SmartGroup(name)
	if !ok {
		if st.IsSmart(name) {
			return Change{}, fmt.Errorf("smart tunnel %q is managed by its main server; change it there", name)
		}
		return Change{}, fmt.Errorf("unknown smart tunnel %q", name)
	}
	_, ch, err := Commit([]string{g.Nodes[1]}, func(s *config.State) error {
		g, ok := s.SmartGroup(name)
		if !ok {
			return fmt.Errorf("unknown smart tunnel %q", name)
		}
		g.Label, g.Profile, g.Reserves, g.Sense = strings.TrimSpace(set.Label), set.Profile, set.Reserves, set.Sense
		if g.Profile == config.SmartBalanced {
			g.Profile = ""
		}
		if g.Sense == config.SenseNormal {
			g.Sense = ""
		}
		g.BackAfter, g.Stick, g.TestEvery, g.TestMB = set.BackAfter, set.Stick, set.TestEvery, set.TestMB
		g.Allow, g.Deny, g.Dup = set.Allow, set.Deny, set.Dup
		if !set.Manual {
			g.Manual = false
		}
		return nil
	})
	return ch, err
}

// SmartSuggest takes up (accept) or turns down the member the tests
// suggest for a group in a hand-made order: taken up, it goes first.
func SmartSuggest(name string, accept bool) (Change, error) {
	st, err := Node()
	if err != nil {
		return Change{}, err
	}
	g, ok := st.SmartGroup(name)
	if !ok {
		return Change{}, fmt.Errorf("unknown smart tunnel %q", name)
	}
	var m string
	if s := smart.Load()[name]; s != nil {
		m, _ = smart.SuggestOf(s.Suggest)
	}
	smart.Dismiss(name)
	if !accept || m == "" || !slices.Contains(g.Members, m) {
		return Change{}, nil
	}
	order := []string{m}
	for _, x := range g.Members {
		if x != m {
			order = append(order, x)
		}
	}
	return SmartOrder(name, order, g.Pinned)
}
