// Package smart keeps the live side of smart tunnels (config.Smart): which
// member of each group carries its traffic now, and how it got there, in
// smart.json next to the state; and ranks the protocols a first test found,
// by the group's profile, into members and candidates. Every apply reads
// the file, so the route to the far fixed address follows the active
// member.
package smart

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"neotunnel/internal/config"
)

// MaxHistory is how many switches are kept per group.
const MaxHistory = 300

// Switch is one change of a group's active member.
type Switch struct {
	At     int64  `json:"at"` // unix seconds
	From   string `json:"from"`
	To     string `json:"to"`
	Kind   string `json:"kind,omitempty"` // KindDown, KindBack, ...
	Reason string `json:"reason"`
}

// Status is a group's active member, its history and what the daemon
// keeps between runs to run it.
type Status struct {
	Active   string   `json:"active"`
	Since    int64    `json:"since,omitempty"`
	Switches []Switch `json:"switches,omitempty"`
	// Home is the member the group would rather be on: where it goes back
	// to once that member answers again (the first member, the pinned one,
	// or the one a "better" switch chose).
	Home string `json:"home,omitempty"`
	// LastBetter is when the group last moved because another member did
	// better (unix s): such moves are at least BetterGap apart.
	LastBetter int64 `json:"last_better,omitempty"`
	// Suggest is a better member the tests found for a group in a hand-made
	// order, which only suggests ("member|why").
	Suggest string `json:"suggest,omitempty"`
	// Pinned and Order are the pin and the hand-made order last seen, so a
	// change by hand takes effect at once.
	Pinned string `json:"pinned,omitempty"`
	Order  string `json:"order,omitempty"`
	// Down is since when no member answers (unix s, 0 = one does).
	Down int64 `json:"down,omitempty"`
	// Banned are tests whose members stopped working, until when (unix s):
	// no member is made from them meanwhile. BanFor is how long the last
	// ban was (seconds), doubled on each new one.
	Banned map[string]int64 `json:"banned,omitempty"`
	BanFor map[string]int64 `json:"ban_for,omitempty"`
	// Measured is the last speed test of each member and candidate test,
	// by member or test name.
	Measured map[string]Measured `json:"measured,omitempty"`
	// LastTest is when the reserves were last tested (unix s); TestDay
	// and TestBytes what the tests used on that day (YYYY-MM-DD).
	LastTest  int64  `json:"last_test,omitempty"`
	TestDay   string `json:"test_day,omitempty"`
	TestBytes int64  `json:"test_bytes,omitempty"`
	// Dismissed are suggestions turned down, by member, until when (unix
	// s): not suggested again meanwhile.
	Dismissed map[string]int64 `json:"dismissed,omitempty"`

	betterSince map[string]time.Time // members doing better, since when
}

// States is every group's status, by name.
type States map[string]*Status

var mu sync.Mutex

func path() string { return filepath.Join(config.Dir, "smart.json") }

// Load reads the saved statuses (empty when there are none).
func Load() States {
	mu.Lock()
	defer mu.Unlock()
	ss := States{}
	if b, err := os.ReadFile(path()); err == nil {
		json.Unmarshal(b, &ss)
	}
	return ss
}

// Save writes the statuses atomically.
func Save(ss States) error {
	mu.Lock()
	defer mu.Unlock()
	b, err := json.MarshalIndent(ss, "", "  ")
	if err != nil {
		return err
	}
	tmp := path() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path())
}

// ActiveOf is the member g runs on now: the saved one while it is still a
// member, else the pinned one, else the first.
func (ss States) ActiveOf(g config.Smart) string {
	if s := ss[g.Name]; s != nil && slices.Contains(g.Members, s.Active) {
		return s.Active
	}
	if g.Pinned != "" && slices.Contains(g.Members, g.Pinned) {
		return g.Pinned
	}
	if len(g.Members) > 0 {
		return g.Members[0]
	}
	return ""
}

// Role of a member in its group.
const (
	RoleActive  = "active"
	RoleReserve = "reserve"
)

// Prune drops the statuses of groups that are gone.
func (ss States) Prune(gs []config.Smart) (changed bool) {
	for name := range ss {
		if !slices.ContainsFunc(gs, func(g config.Smart) bool { return g.Name == name }) {
			delete(ss, name)
			changed = true
		}
	}
	return changed
}

// Record makes to the active member, noting why.
func (s *Status) Record(from, to, kind, reason string, now int64) {
	s.Active, s.Since = to, now
	s.Switches = append(s.Switches, Switch{At: now, From: from, To: to, Kind: kind, Reason: reason})
	if len(s.Switches) > MaxHistory {
		s.Switches = s.Switches[len(s.Switches)-MaxHistory:]
	}
}

// Banned reports whether test may not make a member of the group now.
func (s *Status) IsBanned(test string, now time.Time) bool {
	return s != nil && s.Banned[test] > now.Unix()
}

// Ban keeps test out of the group for an hour, doubled each time it is
// banned again, up to a day.
func (s *Status) Ban(test string, now time.Time) {
	if test == "" {
		return
	}
	if s.Banned == nil {
		s.Banned, s.BanFor = map[string]int64{}, map[string]int64{}
	}
	d := s.BanFor[test] * 2
	if d < 3600 {
		d = 3600
	}
	if d > 86400 {
		d = 86400
	}
	s.BanFor[test], s.Banned[test] = d, now.Unix()+d
}

// Spend adds n bytes to what the group's tests used today and reports
// whether that stays within limit.
func (s *Status) Spend(n, limit int64, now time.Time) bool {
	day := now.UTC().Format("2006-01-02")
	if s.TestDay != day {
		s.TestDay, s.TestBytes = day, 0
	}
	if s.TestBytes+n > limit {
		return false
	}
	s.TestBytes += n
	return true
}

// Get is g's status, made if missing.
func (ss States) Get(name string) *Status {
	s := ss[name]
	if s == nil {
		s = &Status{}
		ss[name] = s
	}
	return s
}

// SuggestOf is a suggestion's member and why.
func SuggestOf(s string) (member, why string) {
	member, why, _ = strings.Cut(s, "|")
	return member, why
}

var dismissMu sync.Mutex
var dismissed = map[string]bool{}

// Dismiss turns down a group's suggestion; the daemon takes it on its next
// look (this runs in the daemon, from the panel).
func Dismiss(group string) {
	dismissMu.Lock()
	dismissed[group] = true
	dismissMu.Unlock()
}

// FilterSuggest drops s's suggestion when it was turned down (now or in the
// last day), noting a new turn-down for a day.
func (s *Status) FilterSuggest(group string, now time.Time) {
	dismissMu.Lock()
	took := dismissed[group]
	delete(dismissed, group)
	dismissMu.Unlock()
	m, _ := SuggestOf(s.Suggest)
	if took && m != "" {
		if s.Dismissed == nil {
			s.Dismissed = map[string]int64{}
		}
		s.Dismissed[m] = now.Add(24 * time.Hour).Unix()
	}
	if m != "" && s.Dismissed[m] > now.Unix() {
		s.Suggest = ""
	}
}
