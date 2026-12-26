package smart

import (
	"slices"

	"neotunnel/internal/config"
)

// Measured is a protocol as the first test found it.
type Measured struct {
	Name     string // the test's name (bench.Candidate.Name)
	Mode     string // quick mode that builds it
	Port     uint16 // the UDP or TCP port it ran on, if it needs one
	PingMs   float64
	JitterMs float64
	Loss     float64 // percent
	UpBps    float64 // 0 when only connectivity was checked
	DownBps  float64
}

// Families of protocols: a filter that blocks one member tends to block
// the others of its family, so the first reserve comes from another one.
const (
	FamilyRaw = "raw" // IP protocols of their own: GRE, IPIP, SIT
	FamilyUDP = "udp"
	FamilyDNS = "dns"
	FamilyTCP = "tcp"
)

// Family is the family of a test by its name.
func Family(name string) string {
	switch name {
	case "6to4", "6to4-gre", "gre", "ipip", "gretap", "l2tpv3", "eoip":
		return FamilyRaw
	case "tcp", "tcpmux", "tlsmux", "obfs-tcp":
		return FamilyTCP
	case "obfs-dns":
		return FamilyDNS
	}
	return FamilyUDP
}

// DefaultTests are the tests a group is made from when Allow is empty:
// every protocol that carries IPv4, the ones with the least overhead first.
// Connection tunnels have no address the fixed one can route through.
var DefaultTests = []string{"6to4", "6to4-udp", "6to4-gre", "gre", "ipip", "wireguard", "tcp",
	"obfs", "obfs-tcp", "obfs-dns", "gretap", "vxlan", "geneve", "l2tpv3", "l2tpv3-udp", "eoip"}

// Allowed reports whether the test name may make a member of g.
func Allowed(g config.Smart, name string) bool {
	if slices.Contains(g.Deny, name) {
		return false
	}
	if len(g.Allow) > 0 {
		return slices.Contains(g.Allow, name)
	}
	return slices.Contains(DefaultTests, name)
}

// Score ranks a measured protocol for profile, higher is better.
func Score(profile string, m Measured) float64 {
	mbps := min(m.UpBps, m.DownBps) / 1e6
	ping := m.PingMs + 1
	var s float64
	switch profile {
	case config.SmartGaming:
		// Ping and its jumps first; speed barely matters.
		s = 10000 / (ping + 2*m.JitterMs)
		if m.Loss > 0.5 {
			s *= 0.1
		}
		return s
	case config.SmartSpeed:
		s = mbps * (1 - m.Loss/100)
	default:
		// Speed, a little of it traded for a much shorter ping.
		s = mbps * (1 - m.Loss/100) * 200 / (200 + ping)
	}
	if mbps == 0 {
		// Only connectivity was checked: the shortest ping wins.
		s = 1000 / ping
	}
	if m.Loss > 2 {
		s *= 0.1
	}
	return s
}

// Pick orders what passed the first test for a group of profile with the
// given reserves: members (the active one first) and candidates (the rest,
// best first). The first reserve comes from another family than the
// active member when one does at least half as well as the next in line.
func Pick(profile string, ms []Measured, reserves int) (members, candidates []Measured) {
	rest := slices.Clone(ms)
	slices.SortStableFunc(rest, func(a, b Measured) int {
		sa, sb := Score(profile, a), Score(profile, b)
		switch {
		case sa > sb:
			return -1
		case sa < sb:
			return 1
		}
		return 0
	})
	take := func(i int) {
		members = append(members, rest[i])
		rest = slices.Delete(rest, i, i+1)
	}
	for len(rest) > 0 && len(members) < 1+reserves {
		if len(members) == 0 {
			take(0)
			continue
		}
		pick := 0
		for i, m := range rest {
			if !slices.ContainsFunc(members, func(x Measured) bool { return Family(x.Name) == Family(m.Name) }) {
				if Score(profile, m) >= Score(profile, rest[0])/2 {
					pick = i
				}
				break
			}
		}
		take(pick)
	}
	return members, rest
}
