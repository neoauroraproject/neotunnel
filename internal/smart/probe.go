package smart

import (
	"slices"
	"sync"
	"time"

	"neotunnel/internal/config"
)

// The fast probes: every member of a group is pinged at its far inner
// address on its own, the active one often (once a second; five times in
// gaming), the reserves less, so a silent active member is noticed in
// seconds and a reserve is known to work before the group moves to it.

// Window is how far back a member's numbers (loss, ping) look.
const Window = 5 * time.Minute

// FreshFor is how recently a reserve must have answered to be moved to.
const FreshFor = 10 * time.Second

// Rates is how a group is probed.
type Rates struct {
	Active  time.Duration // between probes of the active member
	Reserve time.Duration // of the others
	Timeout time.Duration // a probe not answered by then is lost
	// DownAfter is how many probes of the active member in a row must go
	// unanswered before it is given up.
	DownAfter int
}

// RatesOf is how g is probed, by its profile and sensitivity.
func RatesOf(g config.Smart) Rates {
	r := Rates{Active: time.Second, Reserve: 2 * time.Second, Timeout: time.Second}
	window := map[string]time.Duration{config.SenseFast: time.Second, config.SenseCareful: 10 * time.Second}[g.Sense]
	if window == 0 {
		window = 3 * time.Second
	}
	if g.ProfileOf() == config.SmartGaming {
		r = Rates{Active: 200 * time.Millisecond, Reserve: time.Second, Timeout: 600 * time.Millisecond}
		if g.Sense == "" || g.Sense == config.SenseNormal {
			window = time.Second
		} else if g.Sense == config.SenseFast {
			window = 600 * time.Millisecond
		}
	}
	r.DownAfter = max(1, int(window/r.Active))
	return r
}

// Stats is what a member's probes say.
type Stats struct {
	Misses  int       // probes in a row not answered
	LastOK  time.Time // the last answer
	OKSince time.Time // since when it answers (zero while it doesn't)
	Sent    int       // probes in the window
	Got     int
	Avg     time.Duration // round trip of the answers in the window
	P95     time.Duration
	Jitter  time.Duration // mean difference between answers in a row
}

// Loss is the share of the window's probes lost, in percent.
func (s Stats) Loss() float64 {
	if s.Sent == 0 {
		return 0
	}
	return 100 * float64(s.Sent-s.Got) / float64(s.Sent)
}

// Answers reports whether the member answers now: its last probe came
// back, within FreshFor.
func (s Stats) Answers(now time.Time) bool {
	return s.Misses == 0 && !s.LastOK.IsZero() && now.Sub(s.LastOK) <= FreshFor
}

type sample struct {
	at  time.Time
	ok  bool
	rtt time.Duration
}

type member struct {
	samples []sample
	misses  int
	lastOK  time.Time
	okSince time.Time
	sentAt  time.Time
	acc     acc // since the last Take, for the history
}

// Probes keeps the fast probes of every member, by member name.
type Probes struct {
	mu sync.Mutex
	m  map[string]*member
}

// Live is the daemon's probes, which the panel reads.
var Live = NewProbes()

// NewProbes makes an empty set of probes.
func NewProbes() *Probes { return &Probes{m: map[string]*member{}} }

func (p *Probes) get(name string) *member {
	m := p.m[name]
	if m == nil {
		m = &member{}
		p.m[name] = m
	}
	return m
}

// Due reports whether a member probed every `every` should be probed now,
// and if so marks it sent.
func (p *Probes) Due(name string, every time.Duration, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	m := p.get(name)
	if now.Sub(m.sentAt) < every {
		return false
	}
	m.sentAt = now
	return true
}

// Add records a probe sent at `at`.
func (p *Probes) Add(name string, ok bool, rtt time.Duration, at time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	m := p.get(name)
	m.acc.add(ok, rtt)
	m.samples = append(m.samples, sample{at, ok, rtt})
	cut := 0
	for cut < len(m.samples) && at.Sub(m.samples[cut].at) > Window {
		cut++
	}
	m.samples = m.samples[cut:]
	if ok {
		m.misses = 0
		if at.After(m.lastOK) {
			m.lastOK = at
		}
		if m.okSince.IsZero() {
			m.okSince = at
		}
		return
	}
	m.misses++
	// One lost probe now and then doesn't break a run of answers.
	if m.misses >= 2 {
		m.okSince = time.Time{}
	}
}

// Alive records that a member, whose probe sent at `at` went unanswered,
// received real traffic meanwhile: it works, and its probe was lost in a
// queue that traffic fills. Neither a miss nor a sample: the member's
// ping and loss stay what its answered probes say.
func (p *Probes) Alive(name string, at time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	m := p.get(name)
	m.misses = 0
	if at.After(m.lastOK) {
		m.lastOK = at
	}
	if m.okSince.IsZero() {
		m.okSince = at
	}
}

// Reset forgets a member's probes (it was remade, say).
func (p *Probes) Reset(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.m, name)
}

// Keep forgets every member not in keep.
func (p *Probes) Keep(keep map[string]bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for n := range p.m {
		if !keep[n] {
			delete(p.m, n)
		}
	}
}

// Stats is what a member's probes say now.
func (p *Probes) Stats(name string) Stats {
	p.mu.Lock()
	defer p.mu.Unlock()
	m := p.m[name]
	if m == nil {
		return Stats{}
	}
	s := Stats{Misses: m.misses, LastOK: m.lastOK, OKSince: m.okSince, Sent: len(m.samples)}
	var rtts []time.Duration
	var sum, jsum time.Duration
	var prev time.Duration
	for _, x := range m.samples {
		if !x.ok {
			continue
		}
		if len(rtts) > 0 {
			d := x.rtt - prev
			if d < 0 {
				d = -d
			}
			jsum += d
		}
		prev = x.rtt
		rtts = append(rtts, x.rtt)
		sum += x.rtt
	}
	s.Got = len(rtts)
	if s.Got > 0 {
		s.Avg = sum / time.Duration(s.Got)
		slices.Sort(rtts)
		s.P95 = rtts[min(len(rtts)-1, len(rtts)*95/100)]
	}
	if s.Got > 1 {
		s.Jitter = jsum / time.Duration(s.Got-1)
	}
	return s
}
