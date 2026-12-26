package daemon

// Smart tunnels at run time. Every member of every group this server is in
// is probed on its own (see smart.RatesOf), and each group moves by
// smart.Decide: a route replace, done here at once. On the server that made
// a group, the same loop also keeps it whole: when no member answers it
// makes new ones from the candidates (rescue); a member silent for
// deadAfter is dropped, its protocol banned for a while, and a new reserve
// takes its place; and the reserves get a light speed test now and then.

import (
	"context"
	"fmt"
	"log"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"neotunnel/internal/bench"
	"neotunnel/internal/config"
	"neotunnel/internal/engine"
	"neotunnel/internal/events"
	"neotunnel/internal/health"
	"neotunnel/internal/identity"
	"neotunnel/internal/manage"
	"neotunnel/internal/smart"
)

const (
	smartTick = 100 * time.Millisecond
	// rescueAfter is how long no member must answer before new ones are
	// made; rescueGap the wait after a rescue that found nothing.
	rescueAfter = 3 * time.Second
	rescueGap   = 30 * time.Second
	// rescueFull is rescueAfter, counted from the last answer of any member,
	// when they all lost many probes before: the path is full, and new
	// members (or ports) would only add to it.
	rescueFull = 20 * time.Second
	// rescueWait is how long new members get to answer.
	rescueWait = 15 * time.Second
	// rescueAtOnce is how many new members a rescue makes together.
	rescueAtOnce = 3
	// repairEvery is how often the groups are checked for missing reserves.
	repairEvery = 10 * time.Second
	// testBytesGuess is what a light test of a member of unknown speed is
	// counted as against the daily cap.
	testBytesGuess = 50 << 20
)

// deadAfter is how long a member that isn't active may stay silent before
// it is dropped and replaced (NEOTUNNEL_SMART_DEAD shortens it for tests).
var deadAfter = envDuration("NEOTUNNEL_SMART_DEAD", 5*time.Minute)

// histStep is how often the groups' history gets a point
// (NEOTUNNEL_SMART_STEP shortens it for tests).
var histStep = envDuration("NEOTUNNEL_SMART_STEP", smart.HistoryStep)

func envDuration(name string, def time.Duration) time.Duration {
	if d, err := time.ParseDuration(os.Getenv(name)); err == nil && d > 0 {
		return d
	}
	return def
}

type smartRunner struct {
	ctx    context.Context
	id     *identity.Identity
	probes *smart.Probes
	rx     *rxWatch // members' received traffic, which counts as an answer

	mu     sync.Mutex
	ss     smart.States
	st     *config.State
	dirty  bool
	busy   map[string]bool      // groups with a rescue, repair or test running
	saving map[string]bool      // groups with a rescue running
	next   map[string]time.Time // no rescue of the group before then
	seen   map[string]time.Time // when a member was first probed
	swap   map[string]swap      // a reserve being replaced, by group
	lastOK map[string]bool      // whether a group had a member answering

	// histAt is when the current history step began; downFor how long no
	// member of a group answered in it.
	histAt   time.Time
	downFor  map[string]time.Duration
	lastTick time.Time
	lastDup  time.Time
	empty    bool // no group left, and what the last one left is cleared

	quiet      bool
	lastLoad   time.Time
	lastSave   time.Time
	lastRepair time.Time
	pingErr    atomic.Bool
}

// swap is a new member that replaces an old one once it answers.
type swap struct {
	old, new string
	since    time.Time
}

func newSmartRunner(ctx context.Context, id *identity.Identity) *smartRunner {
	return &smartRunner{ctx: ctx, id: id, probes: smart.Live, rx: newRxWatch(), ss: smart.Load(),
		busy: map[string]bool{}, saving: map[string]bool{}, next: map[string]time.Time{}, seen: map[string]time.Time{},
		swap: map[string]swap{}, lastOK: map[string]bool{}, downFor: map[string]time.Duration{}}
}

func (r *smartRunner) run(ctx context.Context) {
	t := time.NewTicker(smartTick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			r.save(true)
			return
		case <-t.C:
		}
		r.tick(time.Now())
	}
}

func (r *smartRunner) tick(now time.Time) {
	if now.Sub(r.lastLoad) >= time.Second || r.st == nil {
		st, err := config.Load()
		if err != nil {
			return
		}
		r.st, r.lastLoad, r.quiet = st, now, health.Quiet()
	}
	st := r.st
	gs := st.SmartGroups()
	if len(gs) == 0 {
		r.none(now)
		return
	}
	r.empty = false
	ts, _ := st.Effective()
	byName := map[string]config.Tunnel{}
	for _, t := range ts {
		byName[t.Name] = t
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	keep := map[string]bool{}
	for _, g := range gs {
		rates := smart.RatesOf(g)
		active := r.ss.ActiveOf(g)
		for _, m := range g.Members {
			keep[m] = true
			every := rates.Reserve
			if m == active {
				every = rates.Active
			}
			if !r.probes.Due(m, every, now) {
				continue
			}
			if _, ok := r.seen[m]; !ok {
				r.seen[m] = now
			}
			t, ok := byName[m]
			far, okFar := "", false
			if ok {
				far, okFar = farInner(st, t)
			}
			if !okFar || !engine.State(engine.Ifname(m)).Up {
				r.probes.Add(m, false, 0, now)
				continue
			}
			go r.probe(m, far, rates.Timeout, now)
		}
	}
	r.probes.Keep(keep)
	for m := range r.seen {
		if !keep[m] {
			delete(r.seen, m)
		}
	}
	if r.ss.Prune(gs) {
		// A removed group's state goes with it: a new group of the same
		// name starts afresh (no old order, pin, speeds or test budget).
		r.dirty = true
	}
	// Without probes every member would look silent: no moves, rescues or
	// drops on that, until they go out again.
	blind := r.pingErr.Load()
	for _, g := range gs {
		if !blind {
			r.decide(st, g, now)
		}
	}
	r.history(gs, now)
	if now.Sub(r.lastDup) >= time.Second {
		// The copies follow the reserves' answers between applies.
		r.lastDup = now
		var ls []engine.SmartLink
		for _, l := range engine.SmartLinks(st, r.ss) {
			if l.Dup {
				ls = append(ls, l)
			}
		}
		if len(ls) > 0 {
			if err := engine.SyncDup(ls); err != nil {
				log.Printf("smart tunnels: %v", err)
			}
		}
	}
	if now.Sub(r.lastRepair) >= repairEvery && !blind {
		r.lastRepair = now
		for _, g := range gs {
			if g.Owned(st.Self) && !r.busy[g.Name] && !r.quiet {
				r.busy[g.Name] = true
				go r.repair(g)
			}
		}
	}
	r.save(false)
}

// none clears what removed groups left once the last one is gone: their
// state, probes and history (the steps that do it for each group don't
// run without groups).
func (r *smartRunner) none(now time.Time) {
	if r.empty {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ss.Prune(nil) {
		r.dirty = true
	}
	r.probes.Keep(nil)
	clear(r.seen)
	clear(r.lastOK)
	clear(r.downFor)
	clear(r.next)
	r.rx.forget(nil)
	smart.PruneHistory(nil, now)
	r.save(true)
	if !r.dirty {
		r.empty = true
	}
}

func (r *smartRunner) probe(member, far string, timeout time.Duration, at time.Time) {
	a, err := netip.ParseAddr(far)
	if err != nil {
		r.probes.Add(member, false, 0, at)
		return
	}
	p, err := pingerFor(a.Is6())
	if err != nil {
		if !r.pingErr.Swap(true) {
			log.Printf("smart tunnels: no raw ICMP socket (%v); members can't be probed, so groups stay as they are", err)
		}
		return
	}
	if r.pingErr.Swap(false) {
		log.Printf("smart tunnels: probes go out again")
	}
	rtt, ok := p.echo(r.ctx, a.Unmap(), timeout)
	// Measured on every probe, so the rate is there when one is lost.
	busy := r.rx.busy(engine.Ifname(member), time.Now())
	if !ok && busy {
		r.probes.Alive(member, at)
		return
	}
	r.probes.Add(member, ok, rtt, at)
}

// history counts the time no member of a group answers, and at the end of
// each step writes every group's point (r.mu held).
func (r *smartRunner) history(gs []config.Smart, now time.Time) {
	if !r.lastTick.IsZero() {
		for _, g := range gs {
			if s := r.ss[g.Name]; s != nil && s.Down != 0 {
				r.downFor[g.Name] += now.Sub(r.lastTick)
			}
		}
	}
	r.lastTick = now
	if r.histAt.IsZero() {
		// The first step starts now: what came before is a part step.
		r.histAt = now
		for _, g := range gs {
			for _, m := range g.Members {
				r.probes.Take(m)
			}
		}
		return
	}
	if now.Sub(r.histAt) < histStep {
		return
	}
	step := int(now.Sub(r.histAt).Round(time.Second).Seconds())
	r.histAt = now
	var names []string
	for _, g := range gs {
		names = append(names, g.Name)
		p := smart.Point{At: now.Unix(), Active: r.ss.ActiveOf(g), Members: map[string]smart.MemberPoint{}}
		if histStep != smart.HistoryStep {
			p.Step = step
		}
		p.Down = min(step, int(r.downFor[g.Name].Round(time.Second).Seconds()))
		delete(r.downFor, g.Name)
		for _, m := range g.Members {
			p.Members[m] = r.probes.Take(m)
		}
		if err := smart.AppendPoint(g.Name, p); err != nil {
			log.Printf("smart tunnel %s: history: %v", g.Name, err)
		}
	}
	smart.PruneHistory(names, now)
}

// decide moves g where smart.Decide says (r.mu held).
func (r *smartRunner) decide(st *config.State, g config.Smart, now time.Time) {
	s := r.ss.Get(g.Name)
	active := r.ss.ActiveOf(g)
	if s.Active != active {
		s.Active, s.Since, r.dirty = active, now.Unix(), true
	}
	in := smart.Input{Stats: r.probes.Stats, Quiet: r.quiet, Speed: func(m string) float64 {
		x := s.Measured[m]
		return min(x.UpBps, x.DownBps)
	}}
	before := s.Home + "|" + s.Suggest + "|" + s.Pinned + "|" + s.Order
	d := smart.Decide(g, s, active, in, now)
	s.FilterSuggest(g.Name, now)
	if !g.Manual {
		s.Suggest = ""
	}
	if before != s.Home+"|"+s.Suggest+"|"+s.Pinned+"|"+s.Order {
		r.dirty = true
	}
	if d.To != "" {
		if r.saving[g.Name] && d.Kind == smart.KindDown && s.Down != 0 {
			// A member the rescue just made: say so.
			d.Kind, d.Reason = smart.KindRescue, fmt.Sprintf("no member answered; %s (%s) does", d.To, g.Made[d.To])
		}
		r.move(st, g, s, active, d.To, d.Kind, d.Reason, now)
	}
	answering := !d.Stranded
	if d.Stranded {
		if s.Down == 0 {
			s.Down, r.dirty = now.Unix(), true
		}
		if g.Owned(st.Self) && !r.busy[g.Name] && !r.quiet && r.silent(g, s, now) && now.After(r.next[g.Name]) {
			r.busy[g.Name], r.saving[g.Name] = true, true
			go r.rescue(g)
		}
	} else if s.Down != 0 && r.probes.Stats(r.ss.ActiveOf(g)).Answers(now) {
		s.Down, r.dirty = 0, true
	}
	was, seen := r.lastOK[g.Name]
	switch {
	case !seen:
		r.lastOK[g.Name] = true
	case was && !answering && now.Unix()-s.Down >= 30:
		r.lastOK[g.Name] = false
		events.Add(events.Event{Tunnel: g.Name, Kind: events.Smart, From: active, Detail: "down|no member answers", Auto: true})
	case !was && answering:
		r.lastOK[g.Name] = true
		events.Add(events.Event{Tunnel: g.Name, Kind: events.Smart, From: "down", To: r.ss.ActiveOf(g), Detail: "up|" + r.ss.ActiveOf(g) + " answers again", Auto: true})
	}
}

// silent reports whether no member of g has answered for long enough to
// make new ones.
func (r *smartRunner) silent(g config.Smart, s *smart.Status, now time.Time) bool {
	if now.Sub(time.Unix(s.Down, 0)) < rescueAfter {
		return false
	}
	if r.saving[g.Name] {
		return true
	}
	var last time.Time
	full := false
	for _, m := range g.Members {
		x := r.probes.Stats(m)
		if x.Got == 0 {
			continue
		}
		if x.LastOK.After(last) {
			last = x.LastOK
		}
		if x.Loss() < 20 {
			return true // it worked until now: a sudden cut
		}
		full = true
	}
	return !full || now.Sub(last) >= rescueFull
}

// move makes to g's active member and points the route through it at
// once (r.mu held). The file is saved first: a whole apply reads it.
func (r *smartRunner) move(st *config.State, g config.Smart, s *smart.Status, from, to, kind, reason string, now time.Time) {
	s.Record(from, to, kind, reason, now.Unix())
	r.dirty = true
	r.save(true)
	var ls []engine.SmartLink
	for _, l := range engine.SmartLinks(st, r.ss) {
		if l.Group == g.Name {
			ls = append(ls, l)
		}
	}
	for _, err := range engine.SyncSmart(ls) {
		log.Printf("smart tunnel %s: %v", g.Name, err)
	}
	log.Printf("smart tunnel %s: now through %s (%s: %s)", g.Name, to, kind, reason)
	events.Add(events.Event{Tunnel: g.Name, Kind: events.Smart, From: from, To: to, Detail: kind + "|" + reason, Auto: true})
}

// save writes the statuses when they changed, at most every few seconds
// unless now (r.mu held).
func (r *smartRunner) save(now bool) {
	if !r.dirty || !now && time.Since(r.lastSave) < 5*time.Second {
		return
	}
	if err := smart.Save(r.ss); err != nil {
		log.Printf("smart: %v", err)
		return
	}
	r.dirty, r.lastSave = false, time.Now()
}

func (r *smartRunner) done(group string) {
	r.mu.Lock()
	delete(r.busy, group)
	r.mu.Unlock()
}

// pool is what g can make new members from now.
func (r *smartRunner) pool(st *config.State, g config.Smart) []string {
	r.mu.Lock()
	s := r.ss.Get(g.Name)
	now := time.Now()
	banned := func(t string) bool { return s.IsBanned(t, now) }
	r.mu.Unlock()
	return manage.SmartPool(st, g, banned)
}

// await waits up to d for any of members to answer and returns the first
// that does ("" = none).
func (r *smartRunner) await(members []string, d time.Duration) string {
	for end := time.Now().Add(d); time.Now().Before(end); {
		for _, m := range members {
			if r.probes.Stats(m).Answers(time.Now()) {
				return m
			}
		}
		select {
		case <-r.ctx.Done():
			return ""
		case <-time.After(200 * time.Millisecond):
		}
	}
	return ""
}

// drop removes members from g, banning the tests they were made from.
func (r *smartRunner) drop(g config.Smart, members []string, ban bool, why string) {
	if len(members) == 0 {
		return
	}
	if err := manage.SmartDropMembers(g.Name, members); err != nil {
		log.Printf("smart tunnel %s: dropping %s: %v", g.Name, strings.Join(members, ", "), err)
		return
	}
	log.Printf("smart tunnel %s: dropped %s (%s)", g.Name, strings.Join(members, ", "), why)
	r.mu.Lock()
	s := r.ss.Get(g.Name)
	for _, m := range members {
		if ban {
			s.Ban(g.Made[m], time.Now())
		}
		delete(s.Measured, m)
		r.probes.Reset(m)
	}
	r.dirty = true
	r.mu.Unlock()
}

// rescue makes new members of g when none answers: a few at once from its
// pool, and the first that answers carries the traffic. Those that don't
// go, their protocols banned for a while. With nothing left to try, the
// members' UDP ports change (a port blocked, not the protocol).
func (r *smartRunner) rescue(g config.Smart) {
	defer r.done(g.Name)
	defer func() {
		r.mu.Lock()
		delete(r.saving, g.Name)
		r.mu.Unlock()
	}()
	st, err := config.Load()
	if err != nil {
		return
	}
	cur, ok := st.SmartGroup(g.Name)
	if !ok {
		return
	}
	g = *cur
	fail := func() {
		r.mu.Lock()
		r.next[g.Name] = time.Now().Add(rescueGap)
		r.mu.Unlock()
	}
	pool := r.pool(st, g)
	if len(pool) == 0 {
		r.movePorts(st, g)
		fail()
		return
	}
	log.Printf("smart tunnel %s: no member answers; trying up to %d of %s", g.Name, rescueAtOnce, strings.Join(pool, ", "))
	names, pushed, err := manage.SmartAddMembers(g.Name, pool, rescueAtOnce)
	if err != nil {
		log.Printf("smart tunnel %s: rescue: %v", g.Name, err)
		fail()
		return
	}
	if !pushed {
		// The far server didn't take the change: the server itself is out
		// of reach, not these protocols. Nothing to learn; undo.
		log.Printf("smart tunnel %s: rescue: %s is out of reach", g.Name, g.Nodes[1])
		r.drop(g, names, false, "the far server is out of reach")
		fail()
		return
	}
	win := r.await(names, rescueWait)
	var dead []string
	for _, n := range names {
		if n != win && !r.probes.Stats(n).Answers(time.Now()) {
			dead = append(dead, n)
		}
	}
	if win == "" {
		r.drop(g, dead, true, "made in a rescue, never answered")
		fail()
		return
	}
	st, _ = config.Load()
	r.mu.Lock()
	s := r.ss.Get(g.Name)
	if cur, ok := st.SmartGroup(g.Name); ok {
		active := r.ss.ActiveOf(*cur)
		if !r.probes.Stats(active).Answers(time.Now()) {
			r.move(st, *cur, s, active, win, smart.KindRescue, fmt.Sprintf("no member answered; %s (%s) does", win, cur.Made[win]), time.Now())
			s.Home = win
		}
	}
	r.mu.Unlock()
	r.drop(g, dead, true, "made in a rescue, never answered")
}

// movePorts gives the members of g that run on a UDP port a new one.
func (r *smartRunner) movePorts(st *config.State, g config.Smart) {
	for _, m := range g.Members {
		set, port := manage.SettingsOf(st, m)
		if port == 0 || set.Carrier == config.CarrierDNS {
			continue // DNS passes on its own port only
		}
		np, err := manage.RandomPort(st, "udp")
		if err != nil {
			continue
		}
		if _, err := manage.UpdateTunnel(m, set, np); err != nil {
			log.Printf("smart tunnel %s: new port for %s: %v", g.Name, m, err)
			continue
		}
		log.Printf("smart tunnel %s: %s moved from UDP port %d to %d", g.Name, m, port, np)
		r.probes.Reset(m)
	}
}

// repair keeps g's reserves: a member silent for deadAfter is dropped once
// enough others work, a missing reserve is made, a reserve being replaced
// goes once its replacement answers, and extra members (after a rescue)
// go. It also runs the light tests when they are due.
func (r *smartRunner) repair(g config.Smart) {
	defer r.done(g.Name)
	st, err := config.Load()
	if err != nil {
		return
	}
	cur, ok := st.SmartGroup(g.Name)
	if !ok {
		return
	}
	g = *cur
	now := time.Now()
	r.mu.Lock()
	s := r.ss.Get(g.Name)
	active, home := r.ss.ActiveOf(g), s.Home
	sw, swapping := r.swap[g.Name]
	type state struct {
		answers, dead bool
	}
	down := s.Down != 0
	ms := map[string]state{}
	for _, m := range g.Members {
		x := r.probes.Stats(m)
		last := x.LastOK
		if seen := r.seen[m]; last.Before(seen) {
			last = seen
		}
		ms[m] = state{answers: x.Answers(now), dead: !x.Answers(now) && !last.IsZero() && now.Sub(last) >= deadAfter}
	}
	r.mu.Unlock()
	if down {
		return // the rescue's business
	}

	// A replacement in progress.
	if swapping {
		switch {
		case !slices.Contains(g.Members, sw.new):
			r.clearSwap(g.Name)
		case ms[sw.new].answers:
			if sw.old != active && slices.Contains(g.Members, sw.old) {
				r.drop(g, []string{sw.old}, false, "replaced by "+sw.new)
			}
			r.clearSwap(g.Name)
		case now.Sub(sw.since) >= deadAfter:
			r.drop(g, []string{sw.new}, true, "the replacement never answered")
			r.clearSwap(g.Name)
		}
		return
	}

	want := g.ReservesOf()
	var alive, dead []string
	for _, m := range g.Members {
		if m == active {
			continue
		}
		if ms[m].dead {
			dead = append(dead, m)
		} else {
			alive = append(alive, m)
		}
	}
	nOK := len(alive)
	if nOK < want {
		if pool := r.pool(st, g); len(pool) > 0 {
			names, pushed, err := manage.SmartAddMembers(g.Name, pool, 1)
			switch {
			case err != nil:
				log.Printf("smart tunnel %s: new reserve: %v", g.Name, err)
			case !pushed:
				r.drop(g, names, false, "the far server is out of reach")
			default:
				log.Printf("smart tunnel %s: new reserve %s", g.Name, names[0])
			}
			return
		}
	}
	if len(dead) > 0 && nOK >= want {
		r.drop(g, dead, true, fmt.Sprintf("silent for %v", deadAfter))
		return
	}
	// Extra members: the ones that answer least go, never the active one
	// or home.
	if extra := len(g.Members) - 1 - want; extra > 0 && nOK > want {
		var out []string
		for i := len(alive) - 1; i >= 0 && len(out) < min(extra, nOK-want); i-- {
			if m := alive[i]; m != home && !ms[m].answers {
				out = append(out, m)
			}
		}
		for i := len(alive) - 1; i >= 0 && len(out) < min(extra, nOK-want); i-- {
			if m := alive[i]; m != home && !slices.Contains(out, m) {
				out = append(out, m)
			}
		}
		r.drop(g, out, false, "more members than reserves")
		return
	}
	if every := g.TestEveryOf(); every > 0 && now.Sub(time.Unix(s.LastTest, 0)) >= every {
		r.testMembers(st, g, active)
	}
}

func (r *smartRunner) clearSwap(group string) {
	r.mu.Lock()
	delete(r.swap, group)
	r.mu.Unlock()
}

// lightOptions is a light speed test: a few seconds each way.
func lightOptions() bench.Options {
	return bench.Options{Pings: 20, Interval: 20 * time.Millisecond, Duration: 3 * time.Second, Streams: 4}
}

// testMembers gives g's reserves a light speed test, and its active member
// too while it carries almost nothing, within the daily cap.
func (r *smartRunner) testMembers(st *config.State, g config.Smart, active string) {
	for _, m := range g.Members {
		if m == active && !idle(engine.Ifname(m)) {
			continue
		}
		if !r.spend(g, m) {
			log.Printf("smart tunnel %s: daily test cap reached", g.Name)
			break
		}
		ctx, cancel := context.WithTimeout(r.ctx, time.Minute)
		res, err := bench.TestTunnel(ctx, r.id, st, m, lightOptions(), func(string) {})
		cancel()
		if err != nil || res.Err != "" {
			continue
		}
		r.mu.Lock()
		s := r.ss.Get(g.Name)
		x := s.Measured[m]
		x.Name, x.PingMs, x.Loss, x.UpBps, x.DownBps = g.Made[m], float64(res.Latency.Avg.Microseconds())/1000, res.Latency.Loss(), res.Up, res.Down
		x.JitterMs = float64(res.Latency.Jitter.Microseconds()) / 1000
		if s.Measured == nil {
			s.Measured = map[string]smart.Measured{}
		}
		s.Measured[m] = x
		r.dirty = true
		r.mu.Unlock()
	}
	r.mu.Lock()
	r.ss.Get(g.Name).LastTest = time.Now().Unix()
	r.dirty = true
	r.mu.Unlock()
}

// spend counts a test of m (by its last speed) against g's daily cap.
func (r *smartRunner) spend(g config.Smart, m string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.ss.Get(g.Name)
	x := s.Measured[m]
	n := int64((x.UpBps + x.DownBps) * lightOptions().Duration.Seconds() / 8)
	if n == 0 {
		n = testBytesGuess
	}
	r.dirty = true
	return s.Spend(n, g.TestBytesOf(), time.Now())
}

// idle reports whether an interface carries under 1 Mbit/s now.
func idle(dev string) bool {
	read := func() (int64, bool) {
		var sum int64
		for _, f := range []string{"rx_bytes", "tx_bytes"} {
			b, err := os.ReadFile("/sys/class/net/" + dev + "/statistics/" + f)
			if err != nil {
				return 0, false
			}
			n, _ := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
			sum += n
		}
		return sum, true
	}
	a, ok := read()
	if !ok {
		return false
	}
	time.Sleep(time.Second)
	b, ok := read()
	return ok && (b-a)*8 < 1e6
}

// smartNightly runs after the nightly test: each group this server made
// has a few candidates tested on temporary tunnels, and one that clearly
// beats its weakest reserve takes that reserve's place (made first, the
// old one dropped once it answers). In a hand-made order, one that beats
// the active member is only suggested.
func smartNightly(ctx context.Context, r *smartRunner, st *config.State) {
	if r == nil {
		return
	}
	for _, g := range st.SmartGroups() {
		if !g.Owned(st.Self) {
			continue
		}
		r.mu.Lock()
		if r.busy[g.Name] {
			r.mu.Unlock()
			continue
		}
		r.busy[g.Name] = true
		r.mu.Unlock()
		r.nightlyGroup(ctx, st, g)
		r.done(g.Name)
	}
}

func (r *smartRunner) nightlyGroup(ctx context.Context, st *config.State, g config.Smart) {
	p, ok := st.Peer(g.Nodes[1])
	if !ok || !p.Paired() {
		return
	}
	pool := r.pool(st, g)
	if len(pool) > 3 {
		pool = pool[:3]
	}
	var tests []bench.Candidate
	for _, c := range manage.SmartTests(st, g, *p) {
		if slices.Contains(pool, c.Name) {
			tests = append(tests, c)
		}
	}
	// The members: the nightly test measured them already.
	r.mu.Lock()
	s := r.ss.Get(g.Name)
	// As many tests as the day's cap still allows; the rest wait.
	n := 0
	for n < len(tests) && s.Spend(testBytesGuess*2, g.TestBytesOf(), time.Now()) {
		n++
	}
	tests = tests[:n]
	r.dirty = true
	r.mu.Unlock()
	if len(tests) == 0 {
		return
	}
	runner := &bench.Runner{ID: r.id, State: st, Peer: *p, Opts: manage.SmartOptions()}
	results := runner.Compare(ctx, tests, nil)
	profile := g.ProfileOf()
	r.mu.Lock()
	defer r.mu.Unlock()
	s = r.ss.Get(g.Name)
	if s.Measured == nil {
		s.Measured = map[string]smart.Measured{}
	}
	best, bestScore := "", 0.0
	for _, res := range results {
		if res.Err != "" || res.Status != bench.StatusDone {
			continue
		}
		m := smart.Measured{Name: res.Name, Mode: res.Mode, Port: res.Port,
			PingMs: float64(res.Latency.Avg.Microseconds()) / 1000, JitterMs: float64(res.Latency.Jitter.Microseconds()) / 1000,
			Loss: res.Latency.Loss(), UpBps: res.Up, DownBps: res.Down}
		s.Measured[res.Name] = m
		if sc := smart.Score(profile, m); sc > bestScore {
			best, bestScore = res.Name, sc
		}
	}
	r.dirty = true
	if best == "" {
		return
	}
	active := r.ss.ActiveOf(g)
	weak, weakScore := "", 0.0
	for _, m := range g.Members {
		x, ok := s.Measured[m]
		if m == active || !ok {
			continue
		}
		if sc := smart.Score(profile, x); weak == "" || sc < weakScore {
			weak, weakScore = m, sc
		}
	}
	if a, ok := s.Measured[active]; ok && g.Manual && bestScore >= 1.3*smart.Score(profile, a) {
		s.Suggest = best + "|" + fmt.Sprintf("scored %.0f in tonight's test, %s %.0f", bestScore, active, smart.Score(profile, a))
	}
	if weak == "" || bestScore < 1.3*weakScore {
		return
	}
	go func() {
		names, pushed, err := manage.SmartAddMembers(g.Name, []string{best}, 1)
		if err != nil || !pushed {
			return
		}
		r.mu.Lock()
		s := r.ss.Get(g.Name)
		s.Measured[names[0]] = s.Measured[best]
		r.swap[g.Name] = swap{old: weak, new: names[0], since: time.Now()}
		r.dirty = true
		r.mu.Unlock()
		log.Printf("smart tunnel %s: %s (%s) replaces the reserve %s", g.Name, names[0], best, weak)
	}()
}
