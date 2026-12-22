package config

import (
	"fmt"
	"net/netip"
	"slices"
	"time"

	"neotunnel/internal/instance"
)

// Smart is a smart tunnel: a group of ordinary tunnels (its members) to one
// far server, of which one carries the traffic at a time and the others
// stand by as reserves. The group has a fixed pair of addresses (Net4, a
// /30: Nodes[0] has .1, Nodes[1] .2) on a dummy interface at each end;
// the route to the far one goes through whichever member is active, so
// forwards on the group and anything set up on those addresses (an X-UI
// outbound, say) never change when the member does.
type Smart struct {
	Name string `json:"name"`
	// Label is the display name (empty = Name), e.g. the far server's
	// country.
	Label string `json:"label,omitempty"`
	// Nodes are the group's two servers: the one it was made on, then the
	// far one.
	Nodes [2]string `json:"nodes"`
	Net4  string    `json:"net4"`
	// Profile picks what "best" means: SmartBalanced (""), SmartSpeed or
	// SmartGaming.
	Profile string `json:"profile,omitempty"`
	// Members are the group's tunnels in order of preference.
	Members []string `json:"members"`
	// Reserves is how many members stand by besides the active one (0 =
	// DefaultReserves).
	Reserves int `json:"reserves,omitempty"`
	// Allow and Deny are the quick modes (see manage.Modes) the group may
	// and may not use; Allow empty is every mode the far server runs.
	Allow []string `json:"allow,omitempty"`
	Deny  []string `json:"deny,omitempty"`
	// Pinned keeps the group on this member while it works ("" = choose).
	Pinned string `json:"pinned,omitempty"`
	// Manual: Members is the user's order; tests only suggest another.
	Manual bool `json:"manual,omitempty"`
	// Candidates are the tests that passed the first test but were not
	// made, best first: where a new reserve comes from.
	Candidates []string `json:"candidates,omitempty"`
	// Made is the test (bench.Candidate.Name) each member was made from,
	// by member: what a member that stops working is banned as.
	Made map[string]string `json:"made,omitempty"`
	// Sense is how soon a silent active member is given up: SenseFast,
	// "" (normal) or SenseCareful.
	Sense string `json:"sense,omitempty"`
	// BackAfter is how many seconds a member preferred over the active one
	// must answer before the group goes back to it (0 = DefaultBackAfter).
	BackAfter int `json:"back_after,omitempty"`
	// Stick keeps the group on Pinned even while it doesn't answer.
	Stick bool `json:"stick,omitempty"`
	// TestEvery is the hours between light speed tests of the reserves
	// (0 = DefaultTestEvery, -1 = never).
	TestEvery int `json:"test_every,omitempty"`
	// TestMB caps the traffic the group's tests use in a day (0 =
	// DefaultTestMB).
	TestMB int `json:"test_mb,omitempty"`
	// Dup sends each small UDP packet (games, calls) over a reserve as well
	// as the active member, and the far end keeps whichever copy comes
	// first: a member that fails loses none of them. DupOn, DupOff, or ""
	// (on for the gaming profile).
	Dup string `json:"dup,omitempty"`
	// Origin, MasterName and MasterKey are set on the copies of a master's
	// groups this node runs (see SmartGroups).
	Origin     string `json:"-"`
	MasterName string `json:"-"`
	MasterKey  string `json:"-"`
}

// Smart.Dup's values.
const (
	DupOn  = "on"
	DupOff = "off"
)

// ValidDup reports whether s is a Smart.Dup value.
func ValidDup(s string) bool { return s == "" || s == DupOn || s == DupOff }

// DupOf reports whether the group sends small UDP packets twice.
func (g Smart) DupOf() bool {
	if g.Dup == "" {
		return g.ProfileOf() == SmartGaming
	}
	return g.Dup == DupOn
}

// Smart tunnel profiles.
const (
	SmartBalanced = "balanced"
	SmartSpeed    = "speed"
	SmartGaming   = "gaming"
)

// DefaultReserves and MaxReserves bound Smart.Reserves.
const (
	DefaultReserves = 1
	MaxReserves     = 2
)

// How soon a silent active member is given up (Smart.Sense).
const (
	SenseFast    = "fast"
	SenseNormal  = "normal"
	SenseCareful = "careful"
)

// Defaults of a group's tuning.
const (
	DefaultBackAfter = 60  // seconds
	DefaultTestEvery = 6   // hours
	DefaultTestMB    = 200 // MB a day
)

// ValidSense reports whether s names a sensitivity.
func ValidSense(s string) bool {
	return s == "" || s == SenseNormal || s == SenseFast || s == SenseCareful
}

// BackAfterOf is the group's back-off before it returns to a preferred
// member.
func (g Smart) BackAfterOf() time.Duration {
	if g.BackAfter <= 0 {
		return DefaultBackAfter * time.Second
	}
	return time.Duration(g.BackAfter) * time.Second
}

// TestEveryOf is the time between light tests of the reserves (0 = never).
func (g Smart) TestEveryOf() time.Duration {
	switch {
	case g.TestEvery < 0:
		return 0
	case g.TestEvery == 0:
		return DefaultTestEvery * time.Hour
	}
	return time.Duration(g.TestEvery) * time.Hour
}

// TestBytesOf is the most the group's tests may send and take in a day.
func (g Smart) TestBytesOf() int64 {
	if g.TestMB <= 0 {
		return DefaultTestMB << 20
	}
	return int64(g.TestMB) << 20
}

// Owned reports whether node made g, and so tests it and changes its
// members (the far end only follows).
func (g Smart) Owned(node string) bool {
	return g.MasterKey == "" && g.Nodes[0] == node
}

// ValidSmartProfile reports whether p names a smart tunnel profile.
func ValidSmartProfile(p string) bool {
	return p == "" || p == SmartBalanced || p == SmartSpeed || p == SmartGaming
}

// ProfileOf is the group's profile with the default filled in.
func (g Smart) ProfileOf() string {
	if g.Profile == "" {
		return SmartBalanced
	}
	return g.Profile
}

// ReservesOf is how many reserves the group keeps.
func (g Smart) ReservesOf() int {
	switch {
	case g.Reserves <= 0:
		return DefaultReserves
	case g.Reserves > MaxReserves:
		return MaxReserves
	}
	return g.Reserves
}

// SideOf returns node's side of the group and whether it is in it.
func (g Smart) SideOf(node string) (int, bool) {
	switch node {
	case g.Nodes[0]:
		return 0, true
	case g.Nodes[1]:
		return 1, true
	}
	return 0, false
}

// Addr is side's fixed address (a /32), and whether Net4 is valid.
func (g Smart) Addr(side int) (netip.Addr, bool) {
	p, ok := Inner(g.Net4, side)
	return p.Addr(), ok
}

// SmartPool4 is where groups' fixed addresses are carved from.
var SmartPool4 = netip.MustParsePrefix(instance.Current().SmartPool4)

// SmartGroup returns the local group named name.
func (s *State) SmartGroup(name string) (*Smart, bool) {
	for i := range s.Smart {
		if s.Smart[i].Name == name {
			return &s.Smart[i], true
		}
	}
	return nil, false
}

// SmartOf is the group a tunnel is a member of ("" = none), among gs.
func SmartOf(gs []Smart, tunnel string) string {
	for _, g := range gs {
		if slices.Contains(g.Members, tunnel) {
			return g.Name
		}
	}
	return ""
}

// SmartGroups lists every group this node is in, its own and its masters'
// (with the local names of their members, see Managed.view).
func (s *State) SmartGroups() []Smart {
	var out []Smart
	for _, g := range s.Smart {
		if _, ok := g.SideOf(s.Self); ok {
			out = append(out, g)
		}
	}
	own := s.ownNames()
	for _, g := range s.Smart {
		own[g.Name] = true
	}
	for i, m := range s.Masters() {
		rename := i > 0 || m.Tagged
		local := func(n string) string {
			if n == "" || !rename && !own[n] {
				return n
			}
			return LocalName(n, m.Master.PublicKey)
		}
		dropped := m.dropped()
		for _, g := range m.Smart {
			if _, ok := g.SideOf(m.Self); !ok {
				continue
			}
			g.MasterName, g.MasterKey = m.Master.Name, m.Master.PublicKey
			if n := local(g.Name); n != g.Name {
				g.Origin, g.Name = g.Name, n
			}
			// The node's side is known by the name its master gave it.
			for j := range g.Nodes {
				if g.Nodes[j] == m.Self {
					g.Nodes[j] = s.Self
				}
			}
			var ms []string
			for _, n := range g.Members {
				if !dropped[n] {
					ms = append(ms, local(n))
				}
			}
			g.Members, g.Pinned = ms, local(g.Pinned)
			out = append(out, g)
		}
	}
	return out
}

// IsSmart reports whether name is a group this node is in.
func (s *State) IsSmart(name string) bool {
	return slices.ContainsFunc(s.SmartGroups(), func(g Smart) bool { return g.Name == name })
}

// usedSmartNets are the groups' /30s, this node's and its masters'.
func (s *State) usedSmartNets() []netip.Prefix {
	var out []netip.Prefix
	gs := append(s.SmartGroups(), s.Smart...)
	for _, g := range gs {
		if p, err := netip.ParsePrefix(g.Net4); err == nil {
			out = append(out, p.Masked())
		}
	}
	return out
}

// AllocateSmart gives a new group its fixed addresses: a /30 of SmartPool4
// that neither this node nor the far one (by what it reports busy) uses.
func (s *State) AllocateSmart(g *Smart) error {
	if g.Net4 != "" {
		return nil
	}
	used := s.usedSmartNets()
	if p, ok := s.Peer(g.Nodes[1]); ok {
		for _, n := range p.Busy {
			if pr, err := netip.ParsePrefix(n); err == nil {
				used = append(used, pr)
			}
		}
	}
	base := SmartPool4.Masked().Addr().As4()
	size := uint32(1) << (32 - SmartPool4.Bits())
	start := uint32(base[0])<<24 | uint32(base[1])<<16 | uint32(base[2])<<8 | uint32(base[3])
	for off := uint32(0); off+4 <= size; off += 4 {
		a := start + off
		p := netip.PrefixFrom(netip.AddrFrom4([4]byte{byte(a >> 24), byte(a >> 16), byte(a >> 8), byte(a)}), 30)
		if !slices.ContainsFunc(used, p.Overlaps) {
			g.Net4 = p.String()
			return nil
		}
	}
	return fmt.Errorf("no free addresses left in %s for a smart tunnel", SmartPool4)
}

// ForPeerSmart are the local groups a peer is in.
func (s *State) ForPeerSmart(peer string) []Smart {
	var out []Smart
	for _, g := range s.Smart {
		if _, ok := g.SideOf(peer); ok {
			out = append(out, g)
		}
	}
	return out
}
