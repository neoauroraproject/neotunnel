package engine

import (
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"neotunnel/internal/config"
	"neotunnel/internal/instance"
	smartstate "neotunnel/internal/smart"
)

// SmartLink is what a smart tunnel needs on this server: a dummy interface
// (Name) holding this end's fixed address, and a route to the far end's
// through the active member.
type SmartLink struct {
	Group string
	Name  string       // the dummy interface
	Addr  netip.Prefix // this end's fixed address, a /32
	Far   netip.Addr   // the far end's
	// Member is the active member; Dev its interface and Via the far
	// end's address inside it ("" and invalid while no member runs here).
	Member string
	Dev    string
	Via    netip.Addr
	// Dup: small UDP packets to the far end also go through a reserve
	// (DupMember on DupDev, to DupVia inside it; none when no reserve runs
	// here), and copies from the far end that arrive on any member's
	// interface (Ifs) are dropped after the first.
	Dup       bool
	DupMember string
	DupDev    string
	DupVia    netip.Addr
	Ifs       []string
}

// SmartLinks works out the smart tunnels of st, routed through the members
// ss names active.
func SmartLinks(st *config.State, ss smartstate.States) []SmartLink {
	ts, _ := st.Effective()
	byName := map[string]config.Tunnel{}
	for _, t := range Active(ts) {
		byName[t.Name] = t
	}
	var out []SmartLink
	for _, g := range st.SmartGroups() {
		side, ok := g.SideOf(st.Self)
		if !ok {
			continue
		}
		mine, ok1 := g.Addr(side)
		far, ok2 := g.Addr(1 - side)
		if !ok1 || !ok2 {
			continue
		}
		l := SmartLink{Group: g.Name, Name: Ifname(g.Name), Addr: netip.PrefixFrom(mine, 32), Far: far}
		via := func(m string) (netip.Addr, bool) {
			t, ok := byName[m]
			if !ok {
				return netip.Addr{}, false
			}
			me := 0
			if st.IsSelf(t.Sides[1].Node) {
				me = 1
			}
			p, ok := config.Inner(t.Net4, 1-me)
			return p.Addr(), ok
		}
		active := ss.ActiveOf(g)
		if a, ok := via(active); ok && active != "" {
			l.Member, l.Dev, l.Via = active, Ifname(active), a
		}
		if g.DupOf() {
			l.Dup = true
			for _, m := range g.Members {
				l.Ifs = append(l.Ifs, Ifname(m))
			}
			// The copy goes through the first reserve that answers, or the
			// first that runs here while none does.
			now := time.Now()
			for _, m := range g.Members {
				a, ok := via(m)
				if m == active || !ok {
					continue
				}
				if l.DupMember == "" || smartstate.Live.Stats(m).Answers(now) && !smartstate.Live.Stats(l.DupMember).Answers(now) {
					l.DupMember, l.DupDev, l.DupVia = m, Ifname(m), a
				}
			}
		}
		out = append(out, l)
	}
	return out
}

// SyncSmart points the routes of ls through their active members now,
// without a whole apply: a smart tunnel's move.
func SyncSmart(ls []SmartLink) []error { return syncSmart(ls, false) }

// DupTable is the nftables table where smart tunnels copy small UDP
// packets (Smart.Dup).
var DupTable = instance.Current().Table("dup")

const (
	// dupMaxUDP: UDP packets up to this length (header included) are
	// copied: a game's or a call's, not a download's.
	dupMaxUDP = 700
	// dupRate caps the copies a group makes a second, so a flood of small
	// packets doesn't double.
	dupRate = 4000
	// dupWindow is how long a packet is remembered, to drop its copy.
	dupWindow = "1s"
)

// DupScript is the nftables script that copies ls's small UDP packets and
// drops the copies that arrive: it replaces DupTable whole, and only
// removes it when no group copies.
//
// The sender numbers each small UDP packet to the far end in its IP ID
// (both copies carry the same one), and the receiver remembers ID and UDP
// ports for dupWindow, before conntrack sees the packet: the second copy
// is dropped as if it never came. Only the packets the far end numbers are
// looked at. (Not the UDP checksum: a copy that went through WireGuard has
// it filled in, while one the network card was to finish may not yet.) The
// ID comes round again after 65536 packets, which a game's flow doesn't
// send in dupWindow.
//
// nft puts the number in the top half of a 32-bit register and writes its
// first two bytes, in network order: the shift (kernel 5.6 or later) moves
// it there. On an older kernel the table doesn't load, and nothing is
// copied.
//
// The count starts again from start each time the table is loaded, while
// the far end still remembers the last second's numbers: a new start each
// load (see syncDup), or packets right after a reload, a move say, would
// be taken for copies. What is past 65535 is shifted out, so the numbers
// still go round.
func DupScript(ls []SmartLink, start uint16) string {
	var b strings.Builder
	fmt.Fprintf(&b, "table ip %s\ndelete table ip %s\n", DupTable, DupTable)
	var dups []SmartLink
	for _, l := range ls {
		if l.Dup && len(l.Ifs) > 0 {
			dups = append(dups, l)
		}
	}
	if len(dups) == 0 {
		return b.String()
	}
	match := fmt.Sprintf("meta l4proto udp udp length <= %d ip frag-off & 0x3fff == 0", dupMaxUDP)
	fmt.Fprintf(&b, "table ip %s {\n", DupTable)
	for i, l := range dups {
		fmt.Fprintf(&b, "  set seen%d {\n    typeof ip id . udp sport . udp dport; size 65535; flags dynamic,timeout; timeout %s;\n    comment %q;\n  }\n", i, dupWindow, l.Group)
	}
	b.WriteString("  chain out {\n    type filter hook postrouting priority 300; policy accept;\n")
	for _, l := range dups {
		if l.Dev == "" {
			continue
		}
		fmt.Fprintf(&b, "    oifname %q ip daddr %s %s ip id set (numgen inc mod 65536 offset %d) << 16", l.Dev, l.Far, match, start)
		if l.DupDev != "" {
			fmt.Fprintf(&b, " limit rate %d/second burst %d packets dup to %s device %q", dupRate, dupRate/4, l.DupVia, l.DupDev)
		}
		b.WriteString("\n")
	}
	b.WriteString("  }\n  chain in {\n    type filter hook prerouting priority raw; policy accept;\n")
	for i, l := range dups {
		ifs := make([]string, len(l.Ifs))
		for j, n := range l.Ifs {
			ifs[j] = strconv.Quote(n)
		}
		fmt.Fprintf(&b, "    iifname { %s } ip saddr %s ip daddr %s %s jump seen%d\n", strings.Join(ifs, ", "), l.Far, l.Addr.Addr(), match, i)
	}
	b.WriteString("  }\n")
	for i := range dups {
		fmt.Fprintf(&b, "  chain seen%d {\n    ip id . udp sport . udp dport @seen%d counter drop\n    add @seen%d { ip id . udp sport . udp dport }\n  }\n", i, i, i)
	}
	b.WriteString("}\n")
	return b.String()
}

// SyncDup brings the copies of ls's groups up to date (a reserve stopped
// or started answering) without touching their routes.
func SyncDup(ls []SmartLink) error { return syncDup(ls, false) }
