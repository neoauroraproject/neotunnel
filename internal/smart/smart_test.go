package smart

import (
	"strings"
	"testing"
	"time"

	"neotunnel/internal/config"
)

func names(ms []Measured) []string {
	var out []string
	for _, m := range ms {
		out = append(out, m.Name)
	}
	return out
}

func TestPickDiversity(t *testing.T) {
	ms := []Measured{
		{Name: "gre", Mode: "gre", PingMs: 40, UpBps: 900e6, DownBps: 900e6},
		{Name: "ipip", Mode: "ipip", PingMs: 40, UpBps: 880e6, DownBps: 880e6},
		{Name: "6to4", Mode: "6to4", PingMs: 40, UpBps: 870e6, DownBps: 870e6},
		{Name: "wireguard", Mode: "wireguard", PingMs: 41, UpBps: 600e6, DownBps: 600e6},
	}
	members, cands := Pick(config.SmartBalanced, ms, 1)
	if got := names(members); len(got) != 2 || got[0] != "gre" || got[1] != "wireguard" {
		t.Fatalf("members = %v, want gre then wireguard (another family)", got)
	}
	if got := names(cands); len(got) != 2 || got[0] != "ipip" || got[1] != "6to4" {
		t.Fatalf("candidates = %v, want ipip, 6to4", got)
	}
	// Another family far behind: the next in line instead.
	ms[3].UpBps, ms[3].DownBps = 100e6, 100e6
	members, _ = Pick(config.SmartBalanced, ms, 1)
	if got := names(members); got[1] != "ipip" {
		t.Fatalf("members = %v, want ipip second when wireguard is far slower", got)
	}
	// Two reserves: the diverse one, then the best left.
	ms[3].UpBps, ms[3].DownBps = 600e6, 600e6
	members, _ = Pick(config.SmartBalanced, ms, 2)
	if got := names(members); len(got) != 3 || got[2] != "ipip" {
		t.Fatalf("members = %v, want gre, wireguard, ipip", got)
	}
}

func TestPickProfiles(t *testing.T) {
	ms := []Measured{
		{Name: "gre", PingMs: 60, JitterMs: 8, UpBps: 900e6, DownBps: 900e6},
		{Name: "wireguard", PingMs: 35, JitterMs: 1, UpBps: 300e6, DownBps: 300e6},
		{Name: "ipip", PingMs: 30, JitterMs: 1, Loss: 4, UpBps: 950e6, DownBps: 950e6},
	}
	if m, _ := Pick(config.SmartGaming, ms, 1); m[0].Name != "wireguard" {
		t.Fatalf("gaming picked %s, want the low-ping, loss-free wireguard", m[0].Name)
	}
	if m, _ := Pick(config.SmartSpeed, ms, 1); m[0].Name != "gre" {
		t.Fatalf("speed picked %s, want gre (ipip loses packets)", m[0].Name)
	}
	// Connectivity only: the shortest ping wins.
	quick := []Measured{{Name: "gre", PingMs: 50}, {Name: "ipip", PingMs: 20}}
	if m, _ := Pick(config.SmartBalanced, quick, 1); m[0].Name != "ipip" {
		t.Fatalf("quick check picked %s, want ipip", m[0].Name)
	}
}

func TestAllowed(t *testing.T) {
	g := config.Smart{}
	if !Allowed(g, "gre") || !Allowed(g, "vxlan") || !Allowed(g, "obfs") || Allowed(g, "tcpmux") {
		t.Fatal("default tests: gre, vxlan and obfs yes, tcpmux no")
	}
	g.Deny = []string{"gre"}
	if Allowed(g, "gre") {
		t.Fatal("denied gre allowed")
	}
	g = config.Smart{Allow: []string{"vxlan"}}
	if !Allowed(g, "vxlan") || Allowed(g, "gre") {
		t.Fatal("allow list not followed")
	}
}

// sim runs a group's probes and decisions second by second.
type sim struct {
	t   *testing.T
	g   config.Smart
	s   *Status
	p   *Probes
	now time.Time
	up  map[string]bool
	rtt map[string]time.Duration
	act string
}

func newSim(t *testing.T, g config.Smart) *sim {
	x := &sim{t: t, g: g, s: &Status{}, p: NewProbes(), now: time.Unix(1_000_000, 0),
		up: map[string]bool{}, rtt: map[string]time.Duration{}, act: g.Members[0]}
	for _, m := range g.Members {
		x.up[m], x.rtt[m] = true, 40*time.Millisecond
	}
	return x
}

// run advances d, probing as the daemon does, and returns the moves made.
func (x *sim) run(d time.Duration) []Decision {
	var out []Decision
	r := RatesOf(x.g)
	step := 100 * time.Millisecond
	for end := x.now.Add(d); x.now.Before(end); x.now = x.now.Add(step) {
		for _, m := range x.g.Members {
			every := r.Reserve
			if m == x.act {
				every = r.Active
			}
			if x.p.Due(m, every, x.now) {
				x.p.Add(m, x.up[m], x.rtt[m], x.now)
			}
		}
		dec := Decide(x.g, x.s, x.act, Input{Stats: x.p.Stats}, x.now)
		if dec.To != "" {
			x.s.Record(x.act, dec.To, dec.Kind, dec.Reason, x.now.Unix())
			x.act = dec.To
			out = append(out, dec)
		}
		if dec.Stranded {
			out = append(out, dec)
		}
	}
	return out
}

func TestDecideDown(t *testing.T) {
	x := newSim(t, config.Smart{Name: "de", Members: []string{"de-1", "de-2", "de-3"}})
	if moves := x.run(30 * time.Second); len(moves) != 0 || x.act != "de-1" {
		t.Fatalf("moved %+v with everything answering", moves)
	}
	// The active member dies: the group is on de-2 within 5 s.
	x.up["de-1"] = false
	start := x.now
	for x.act == "de-1" && x.now.Sub(start) < 10*time.Second {
		x.run(100 * time.Millisecond)
	}
	if x.act != "de-2" || x.now.Sub(start) > 5*time.Second {
		t.Fatalf("on %s after %v, want de-2 within 5 s", x.act, x.now.Sub(start))
	}
	if sw := x.s.Switches[0]; sw.Kind != KindDown || sw.From != "de-1" {
		t.Fatalf("switch %+v", sw)
	}
	// de-1 is back: the group returns only after a minute of answers.
	x.up["de-1"] = true
	x.run(50 * time.Second)
	if x.act != "de-2" {
		t.Fatal("went back before a minute")
	}
	x.run(20 * time.Second)
	if x.act != "de-1" || x.s.Switches[len(x.s.Switches)-1].Kind != KindBack {
		t.Fatalf("on %s, want back on de-1", x.act)
	}
	// Nothing answers: stranded, stays.
	for m := range x.up {
		x.up[m] = false
	}
	moves := x.run(10 * time.Second)
	if x.act != "de-1" || len(moves) == 0 || !moves[len(moves)-1].Stranded {
		t.Fatalf("with nothing answering: on %s, moves %+v", x.act, moves)
	}
}

func TestDecideGamingFast(t *testing.T) {
	x := newSim(t, config.Smart{Name: "g", Profile: config.SmartGaming, Members: []string{"g-1", "g-2"}})
	x.run(10 * time.Second)
	x.up["g-1"] = false
	start := x.now
	for x.act == "g-1" && x.now.Sub(start) < 5*time.Second {
		x.run(100 * time.Millisecond)
	}
	if x.act != "g-2" || x.now.Sub(start) > 2*time.Second {
		t.Fatalf("gaming on %s after %v, want g-2 within 2 s", x.act, x.now.Sub(start))
	}
}

func TestDecideBetterGaming(t *testing.T) {
	x := newSim(t, config.Smart{Name: "g", Profile: config.SmartGaming, Members: []string{"g-1", "g-2"}})
	x.run(time.Minute)
	// The active member gets 30 ms slower: after 2 minutes the group is on
	// the other, and stays there (it is home now).
	x.rtt["g-1"] = 70 * time.Millisecond
	x.run(90 * time.Second)
	if x.act != "g-1" {
		t.Fatal("moved before the 2 minutes are up")
	}
	x.run(5 * time.Minute)
	if x.act != "g-2" || x.s.Home != "g-2" {
		t.Fatalf("on %s (home %s), want g-2", x.act, x.s.Home)
	}
	if sw := x.s.Switches[len(x.s.Switches)-1]; sw.Kind != KindBetter {
		t.Fatalf("switch %+v", sw)
	}
	// Small differences don't move it back.
	x.rtt["g-1"], x.rtt["g-2"] = 40*time.Millisecond, 43*time.Millisecond
	x.run(20 * time.Minute)
	if x.act != "g-2" {
		t.Fatal("moved for 3 ms")
	}
}

func TestDecideManualSuggests(t *testing.T) {
	x := newSim(t, config.Smart{Name: "g", Profile: config.SmartGaming, Manual: true, Members: []string{"g-1", "g-2"}})
	x.rtt["g-1"] = 80 * time.Millisecond
	x.run(10 * time.Minute)
	if x.act != "g-1" || !strings.HasPrefix(x.s.Suggest, "g-2|") {
		t.Fatalf("manual group on %s, suggest %q", x.act, x.s.Suggest)
	}
	// Reordered by hand: moves at once.
	x.g.Members = []string{"g-2", "g-1"}
	x.run(time.Second)
	if x.act != "g-2" || x.s.Switches[len(x.s.Switches)-1].Kind != KindHand {
		t.Fatalf("after reorder on %s", x.act)
	}
}

func TestDecidePinned(t *testing.T) {
	g := config.Smart{Name: "p", Members: []string{"p-1", "p-2"}}
	x := newSim(t, g)
	x.run(10 * time.Second)
	x.g.Pinned = "p-2"
	x.run(time.Second)
	if x.act != "p-2" {
		t.Fatalf("pinned to p-2, on %s", x.act)
	}
	// Pinned is a preference: a dead pinned member is left...
	x.up["p-2"] = false
	x.run(5 * time.Second)
	if x.act != "p-1" {
		t.Fatalf("dead pinned member kept: on %s", x.act)
	}
	// ...unless it sticks.
	x.up["p-2"] = true
	x.run(2 * time.Minute)
	x.g.Stick = true
	x.up["p-2"] = false
	x.run(5 * time.Second)
	if x.act != "p-2" {
		t.Fatalf("stick: on %s, want p-2", x.act)
	}
}

func TestBanAndSpend(t *testing.T) {
	s := &Status{}
	now := time.Unix(1_000_000, 0)
	s.Ban("gre", now)
	if !s.IsBanned("gre", now.Add(59*time.Minute)) || s.IsBanned("gre", now.Add(61*time.Minute)) {
		t.Fatal("first ban is an hour")
	}
	s.Ban("gre", now)
	if !s.IsBanned("gre", now.Add(119*time.Minute)) {
		t.Fatal("second ban doubles")
	}
	if !s.Spend(150<<20, 200<<20, now) || s.Spend(60<<20, 200<<20, now) || !s.Spend(60<<20, 200<<20, now.Add(24*time.Hour)) {
		t.Fatal("daily test cap")
	}
}

func TestDecideNoisyPathSettles(t *testing.T) {
	x := newSim(t, config.Smart{Name: "n", Members: []string{"n-1", "n-2"}})
	x.run(time.Minute)
	// Both members lose bursts of probes, in turn: without damping the
	// group would hop every few seconds.
	for i := 0; i < 60; i++ {
		x.up["n-1"], x.up["n-2"] = i%2 == 1, i%2 == 0
		x.run(5 * time.Second)
	}
	x.up["n-1"], x.up["n-2"] = true, true
	downs := 0
	for _, w := range x.s.Switches {
		if w.Kind == KindDown {
			downs++
		}
	}
	t.Logf("%d moves", downs)
	if downs > 12 {
		t.Fatalf("%d moves in 5 minutes on a noisy path, want it to settle", downs)
	}
	// A real outage still moves it, a bit later.
	x.run(time.Minute)
	act := x.act
	x.up[act] = false
	x.run(30 * time.Second)
	if x.act == act {
		t.Fatal("stayed on a dead member")
	}
}

func TestDecideDampedNotStranded(t *testing.T) {
	x := newSim(t, config.Smart{Name: "d", Members: []string{"d-1", "d-2"}})
	x.run(time.Minute)
	// Recent outage moves stretch the waits.
	now := x.now.Unix()
	x.s.Switches = append(x.s.Switches, Switch{At: now - 60, Kind: KindDown}, Switch{At: now - 30, Kind: KindDown})
	// d-2 lost more probes lately than d-1 had when it went silent.
	x.up["d-2"] = false
	x.run(40 * time.Second)
	x.up["d-2"] = true
	x.run(5 * time.Second)
	x.up["d-1"] = false
	moves := x.run(30 * time.Second)
	for _, m := range moves {
		if m.Stranded {
			t.Fatalf("stranded while d-2 answers: %+v", moves)
		}
	}
	if x.act != "d-2" {
		t.Fatalf("on %s, want d-2 once d-1 went silent", x.act)
	}
}

func TestAliveIsNotAMiss(t *testing.T) {
	p := NewProbes()
	now := time.Now()
	p.Add("m", true, 20*time.Millisecond, now)
	p.Add("m", false, 0, now.Add(time.Second))
	p.Alive("m", now.Add(2*time.Second))
	s := p.Stats("m")
	if s.Misses != 0 || !s.Answers(now.Add(2*time.Second)) || s.Sent != 2 {
		t.Fatalf("traffic not counted as an answer: %+v", s)
	}
}

// When every member loses probes alike, the path is full: no hopping. When
// the others are fine, the group moves as fast as ever.
func TestSharedLossStays(t *testing.T) {
	now := time.Now()
	g := config.Smart{Name: "de", Members: []string{"a", "b"}}
	down := RatesOf(g).DownAfter
	st := func(sent, got, misses int) Stats { return Stats{Sent: sent, Got: got, Misses: misses, LastOK: now} }
	for _, c := range []struct {
		what string
		a, b Stats
		move bool
	}{
		{"both lose half", st(100, 50, down), st(50, 26, 0), false},
		{"both lose half, silent for long", st(100, 50, 4*down), st(50, 26, 0), true},
		{"the reserve is fine", st(100, 50, down), st(50, 50, 0), true},
		{"a sudden cut", st(100, 97, down), st(50, 50, 0), true},
	} {
		d := Decide(g, &Status{}, "a", Input{Stats: func(m string) Stats {
			if m == "a" {
				return c.a
			}
			return c.b
		}}, now)
		if (d.To == "b") != c.move || d.Stranded {
			t.Errorf("%s: %+v", c.what, d)
		}
	}
}
