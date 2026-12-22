package engine

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"slices"
	"strings"
	"sync"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// aliasSmart tags a smart tunnel's dummy interface.
var aliasSmart = aliasPersistent + "smart:"

// syncSmart brings up each smart tunnel's dummy with its fixed address and
// points the route to the far end's through the active member: switching
// members is this one route replace. Dummies no group wants go with the
// other stale interfaces (they carry aliasPersistent). all says ls is
// every group (a whole apply); otherwise only these groups changed.
func syncSmart(ls []SmartLink, all bool) []error {
	var errs []error
	for _, s := range ls {
		if err := smartDummy(s); err != nil {
			errs = append(errs, fmt.Errorf("smart tunnel %s: %w", s.Group, err))
			continue
		}
		if err := smartRoute(s); err != nil {
			errs = append(errs, fmt.Errorf("smart tunnel %s: route through %s: %w", s.Group, s.Member, err))
		}
	}
	if err := syncDup(ls, all); err != nil {
		errs = append(errs, fmt.Errorf("smart tunnels: copies of small UDP packets: %w", err))
	}
	return errs
}

var (
	dupMu    sync.Mutex
	dupLinks = map[string]SmartLink{} // by group, as last synced
	dupLast  = "\x00"                 // the script loaded last (never "" at start)
)

// syncDup loads DupScript for every group's latest links, when it changed.
func syncDup(ls []SmartLink, all bool) error {
	dupMu.Lock()
	defer dupMu.Unlock()
	if all {
		clear(dupLinks)
	}
	for _, l := range ls {
		dupLinks[l.Group] = l
	}
	cur := make([]SmartLink, 0, len(dupLinks))
	for _, l := range dupLinks {
		cur = append(cur, l)
	}
	slices.SortFunc(cur, func(a, b SmartLink) int { return strings.Compare(a.Group, b.Group) })
	script := DupScript(cur, 0)
	if script == dupLast {
		return nil
	}
	if !slices.ContainsFunc(cur, func(l SmartLink) bool { return l.Dup }) && dupLast == "\x00" {
		// Nothing copies and nothing may have: remove the table only if it
		// is there, so a server without nft doesn't complain.
		if exec.Command("nft", "list", "table", "ip", DupTable).Run() != nil {
			dupLast = script
			return nil
		}
	}
	var r [2]byte
	rand.Read(r[:])
	cmd := exec.Command("nft", "-f", "-")
	cmd.Stdin = strings.NewReader(DupScript(cur, binary.BigEndian.Uint16(r[:])))
	out, err := cmd.CombinedOutput()
	// A script the kernel refuses (one too old for the copies) is not tried
	// again, nor reported again, until it changes.
	dupLast = script
	if err != nil {
		return fmt.Errorf("copies of small UDP packets: nft: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func smartDummy(s SmartLink) error {
	alias := aliasSmart + s.Addr.String()
	l, err := netlink.LinkByName(s.Name)
	if err == nil && l.Attrs().Alias != alias {
		netlink.LinkDel(l)
		err = errors.New("recreate")
	}
	if err != nil {
		attrs := netlink.NewLinkAttrs()
		attrs.Name = s.Name
		if err := netlink.LinkAdd(&netlink.Dummy{LinkAttrs: attrs}); err != nil && !errors.Is(err, unix.EEXIST) {
			return err
		}
		if l, err = netlink.LinkByName(s.Name); err != nil {
			return err
		}
		if err := netlink.LinkSetAlias(l, alias); err != nil {
			return err
		}
	}
	addrs, err := netlink.AddrList(l, netlink.FAMILY_V4)
	if err != nil {
		return err
	}
	have := false
	for _, a := range addrs {
		if a.IPNet.String() == s.Addr.String() {
			have = true
		} else {
			netlink.AddrDel(l, &a)
		}
	}
	if !have {
		if err := netlink.AddrAdd(l, &netlink.Addr{IPNet: &net.IPNet{IP: toIP(s.Addr.Addr()), Mask: net.CIDRMask(32, 32)}}); err != nil && !errors.Is(err, unix.EEXIST) {
			return err
		}
	}
	if l.Attrs().Flags&net.FlagUp == 0 {
		return netlink.LinkSetUp(l)
	}
	return nil
}

func smartRoute(s SmartLink) error {
	dst := &net.IPNet{IP: toIP(s.Far), Mask: net.CIDRMask(32, 32)}
	var dev netlink.Link
	if s.Dev != "" {
		dev, _ = netlink.LinkByName(s.Dev)
	}
	if dev == nil || dev.Attrs().Flags&net.FlagUp == 0 {
		// No member runs here: no route, and the leak rules drop what
		// would go to the far address the default way.
		netlink.RouteDel(&netlink.Route{Dst: dst})
		return nil
	}
	return netlink.RouteReplace(&netlink.Route{Dst: dst, Gw: toIP(s.Via), LinkIndex: dev.Attrs().Index,
		Src: toIP(s.Addr.Addr()), Flags: int(netlink.FLAG_ONLINK), Scope: netlink.SCOPE_UNIVERSE})
}
