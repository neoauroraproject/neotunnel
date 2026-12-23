package smart

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"neotunnel/internal/config"
)

// Why a group moved (Switch.Kind).
const (
	KindDown   = "down"   // the active member stopped answering
	KindBack   = "back"   // the preferred member answers again
	KindBetter = "better" // another member did clearly better for a while
	KindHand   = "hand"   // pinned or reordered by hand
	KindRescue = "rescue" // no member answered; a new one was made
)

// BetterGap is the least time between two moves for doing better; a move
// because the active member stopped answering never waits.
const BetterGap = 10 * time.Minute

// HoldOf is how long another member must keep doing better before the
// group moves to it.
func HoldOf(profile string) time.Duration {
	if profile == config.SmartGaming {
		return 2 * time.Minute
	}
	return 5 * time.Minute
}

// FlapWindow is how far back moves count against the next one.
const FlapWindow = 10 * time.Minute

// Damping is the factor (1, 2, 4 or 8) the group's waits are stretched by,
// after its moves for outages in the last FlapWindow.
func Damping(s *Status, now time.Time) int {
	n := 0
	for i := len(s.Switches) - 1; i >= 0; i-- {
		w := s.Switches[i]
		if now.Unix()-w.At > int64(FlapWindow/time.Second) {
			break
		}
		if w.Kind == KindDown {
			n++
		}
	}
	return 1 << min(max(n-1, 0), 3)
}

// minSamples is how many probes in the window a comparison needs.
const minSamples = 30

// Decision is what a group should do now.
type Decision struct {
	To     string // the member to move to ("" = stay)
	Kind   string
	Reason string
	// Stranded: the active member stopped answering and no other does.
	Stranded bool
}

// Input is what Decide looks at besides the group and its status.
type Input struct {
	Stats func(member string) Stats
	// Speed is a member's last measured speed in bit/s (0 = unknown).
	Speed func(member string) float64
	// Quiet: a speed test fills the tunnels on purpose, so their pings say
	// nothing about which does better; a member that stops answering
	// still moves the group.
	Quiet bool
}

// order is g's members in the order they are preferred: home first, then
// the rest as listed.
func order(g config.Smart, home string) []string {
	out := []string{}
	if home != "" {
		out = append(out, home)
	}
	for _, m := range g.Members {
		if m != home {
			out = append(out, m)
		}
	}
	return out
}

// HomeOf is the member g would rather be on.
func HomeOf(g config.Smart, s *Status) string {
	switch {
	case len(g.Members) == 0:
		return ""
	case g.Pinned != "" && slices.Contains(g.Members, g.Pinned):
		return g.Pinned
	case g.Manual || s == nil || !slices.Contains(g.Members, s.Home):
		return g.Members[0]
	}
	return s.Home
}

// Decide looks at a group's members as the probes see them and says where
// it should be, updating what s keeps between calls (its home, hand-made
// changes seen, a suggestion). The caller records a move with s.Record.
func Decide(g config.Smart, s *Status, active string, in Input, now time.Time) Decision {
	if len(g.Members) == 0 || active == "" {
		return Decision{}
	}
	rates := RatesOf(g)
	// On a noisy path members drop probes now and then: each move for an
	// outage in the last FlapWindow doubles how long the next one waits
	// (and the way back), so the group settles instead of hopping.
	damp := Damping(s, now)
	downAfter := rates.DownAfter * damp
	home := HomeOf(g, s)
	s.Home = home
	answers := func(m string) bool { return in.Stats(m).Answers(now) }
	cur := in.Stats(active)

	// 1. The active member stopped answering: the first that answers.
	// When the others lose about as many, it is the path (full of users'
	// traffic, say), not this member: moving gains nothing and cuts what
	// still passes, so it takes a much longer silence.
	if cur.Misses >= downAfter && cur.Misses < 4*downAfter && sharedLoss(g, active, cur, in) {
		return Decision{}
	}
	if cur.Misses >= downAfter {
		s.betterSince = nil
		if g.Stick && active == g.Pinned {
			return Decision{}
		}
		// Hopping between members that both lose probes gains little: after
		// recent moves, the first that lost fewer lately; when none did,
		// still the one that lost fewest, since the active one is silent.
		least, leastLoss := "", 0.0
		for _, m := range order(g, home) {
			if m == active || !answers(m) {
				continue
			}
			loss := in.Stats(m).Loss()
			if damp == 1 || loss <= cur.Loss() {
				return Decision{To: m, Kind: KindDown, Reason: fmt.Sprintf("%s stopped answering", active)}
			}
			if least == "" || loss < leastLoss {
				least, leastLoss = m, loss
			}
		}
		if least != "" {
			return Decision{To: least, Kind: KindDown, Reason: fmt.Sprintf("%s stopped answering", active)}
		}
		return Decision{Stranded: true}
	}

	// 2. Changed by hand: take it as soon as it answers.
	if g.Pinned != s.Pinned {
		if g.Pinned == "" || g.Pinned == active {
			s.Pinned = g.Pinned
		} else if answers(g.Pinned) {
			s.Pinned = g.Pinned
			return Decision{To: g.Pinned, Kind: KindHand, Reason: "pinned by hand"}
		}
	}
	key := ""
	if g.Manual {
		key = strings.Join(g.Members, ",")
	}
	if key != s.Order {
		if key == "" || home == active {
			s.Order = key
		} else if answers(home) {
			s.Order = key
			return Decision{To: home, Kind: KindHand, Reason: "order changed by hand"}
		}
	}

	// 3. Back home once it has answered for a while.
	if active != home {
		h := in.Stats(home)
		if answers(home) && !h.OKSince.IsZero() && now.Sub(h.OKSince) >= g.BackAfterOf()*time.Duration(damp) {
			return Decision{To: home, Kind: KindBack, Reason: fmt.Sprintf("%s answers again", home)}
		}
		return Decision{}
	}

	// 4. Another member does clearly better, for long enough.
	if g.Pinned != "" || cur.Sent < minSamples || in.Quiet {
		s.betterSince = nil
		return Decision{}
	}
	if s.betterSince == nil {
		s.betterSince = map[string]time.Time{}
	}
	speed := func(m string) float64 {
		if in.Speed == nil {
			return 0
		}
		return in.Speed(m)
	}
	for _, m := range g.Members {
		if m == active {
			continue
		}
		alt := in.Stats(m)
		ok, why := false, ""
		if answers(m) && alt.Sent >= minSamples {
			ok, why = Better(g.ProfileOf(), cur, alt, speed(active), speed(m))
		}
		if !ok {
			delete(s.betterSince, m)
			continue
		}
		since, seen := s.betterSince[m]
		if !seen {
			s.betterSince[m] = now
			continue
		}
		if now.Sub(since) < HoldOf(g.ProfileOf()) {
			continue
		}
		if g.Manual {
			s.Suggest = m + "|" + why
			continue
		}
		if now.Unix()-s.LastBetter < int64(BetterGap/time.Second) {
			continue
		}
		s.Home, s.LastBetter = m, now.Unix()
		s.betterSince = nil
		return Decision{To: m, Kind: KindBetter, Reason: why}
	}
	return Decision{}
}

// sharedLoss reports whether every other member that works at all loses at
// least a fifth of its probes, and half of what the active one does.
func sharedLoss(g config.Smart, active string, cur Stats, in Input) bool {
	any := false
	for _, m := range g.Members {
		x := in.Stats(m)
		if m == active || x.Got == 0 {
			continue
		}
		if x.Sent < minSamples || x.Loss() < 20 || x.Loss() < cur.Loss()/2 {
			return false
		}
		any = true
	}
	return any && cur.Loss() < 90
}

// Better reports whether alt does clearly better than cur for profile,
// and why. The margins are wide on purpose: a small difference doesn't
// move the traffic.
func Better(profile string, cur, alt Stats, curBps, altBps float64) (bool, string) {
	lossCap := 2.0
	if profile == config.SmartGaming {
		lossCap = 0.5
	}
	if alt.Loss() > lossCap {
		return false, ""
	}
	if cur.Loss() > lossCap && alt.Loss() < cur.Loss()/2 {
		return true, fmt.Sprintf("less loss: %.1f%% instead of %.1f%%", alt.Loss(), cur.Loss())
	}
	ms := func(d time.Duration) int { return int(d.Milliseconds()) }
	switch profile {
	case config.SmartGaming:
		if cur.P95 > 0 && alt.P95 > 0 && cur.P95-alt.P95 >= 5*time.Millisecond && alt.P95*10 <= cur.P95*9 {
			return true, fmt.Sprintf("lower ping: p95 %d ms instead of %d ms", ms(alt.P95), ms(cur.P95))
		}
	case config.SmartSpeed:
		if curBps > 0 && altBps >= 1.2*curBps {
			return true, fmt.Sprintf("faster: %.0f Mbit/s instead of %.0f", altBps/1e6, curBps/1e6)
		}
	default:
		if curBps > 0 && altBps >= 1.3*curBps && alt.Avg <= cur.Avg+20*time.Millisecond {
			return true, fmt.Sprintf("faster: %.0f Mbit/s instead of %.0f", altBps/1e6, curBps/1e6)
		}
		slower := curBps > 0 && altBps > 0 && altBps < 0.7*curBps
		if !slower && cur.Avg-alt.Avg >= 20*time.Millisecond && alt.Avg*10 <= cur.Avg*8 {
			return true, fmt.Sprintf("lower ping: %d ms instead of %d ms", ms(alt.Avg), ms(cur.Avg))
		}
	}
	return false, ""
}
