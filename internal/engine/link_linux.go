package engine

import (
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"neotunnel/internal/config"
	"neotunnel/internal/instance"
	"neotunnel/internal/sysctl"
)

// Interface aliases mark what we own:
//
//	neotunnel:<hash>                 persistent tunnel
//	neotunnel-bench:<expiry>:<hash>  temporary test tunnel, removed after expiry
//	neotunnel-user:<hash>            user-space tunnel (NeoObfs, EoIP), owned by the
//	                                 daemon process that holds its TUN/TAP device
//
// A named instance has tags of its own ("neotunnel@neofast:..."), which no
// default tag is a prefix of: each instance only ever sees its own.
var (
	aliasPersistent = instance.Current().AliasPersistent
	aliasBench      = instance.Current().AliasBench
	aliasUser       = instance.Current().AliasUser
)

// ip6tnl flag: don't insert the 8-byte encapsulation-limit option header.
const ip6tnlIgnEncapLimit = 0x1

func toIP(a netip.Addr) net.IP { return net.IP(a.AsSlice()) }

// tunnelEncapFOU is TUNNEL_ENCAP_FOU from linux/if_tunnel.h.
const tunnelEncapFOU = 1

func buildLink(s LinkSpec) (netlink.Link, error) {
	attrs := netlink.NewLinkAttrs()
	attrs.Name = s.Name
	attrs.MTU = s.MTU
	l, r := toIP(s.Local), toIP(s.Remote)
	// With FOU the packet goes out as UDP to Port; source port 0 = automatic.
	var encap, dport uint16
	if s.FOU {
		encap, dport = tunnelEncapFOU, s.Port
	}
	// DF on the outer packet by default (fast, needs a correct MTU); clearing
	// it lets the path fragment an oversized packet instead of dropping it.
	df := uint8(1)
	if s.NoDF {
		df = 0
	}
	switch s.Kind {
	case config.KindSIT:
		return &netlink.Sittun{LinkAttrs: attrs, Local: l, Remote: r, Ttl: s.TTL, Tos: s.DSCP << 2, PMtuDisc: df, Proto: unix.IPPROTO_IPV6,
			EncapType: encap, EncapDport: dport}, nil
	case config.KindIPIP:
		return &netlink.Iptun{LinkAttrs: attrs, Local: l, Remote: r, Ttl: s.TTL, Tos: s.DSCP << 2, PMtuDisc: df,
			EncapType: encap, EncapDport: dport}, nil
	case config.KindGRE, config.KindIP6GRE:
		return &netlink.Gretun{LinkAttrs: attrs, Local: l, Remote: r, Ttl: s.TTL, Tos: s.DSCP << 2, PMtuDisc: df, IKey: s.Key, OKey: s.Key,
			EncapType: encap, EncapDport: dport}, nil
	case config.KindGRETAP, config.KindIP6GRETAP:
		return &netlink.Gretap{LinkAttrs: attrs, Local: l, Remote: r, Ttl: s.TTL, Tos: s.DSCP << 2, PMtuDisc: df, IKey: s.Key, OKey: s.Key,
			EncapType: encap, EncapDport: dport}, nil
	case config.KindIPIP6:
		return &netlink.Ip6tnl{LinkAttrs: attrs, Local: l, Remote: r, Ttl: s.TTL, Proto: unix.IPPROTO_IPIP, Flags: ip6tnlIgnEncapLimit}, nil
	case config.KindIP6IP6:
		return &netlink.Ip6tnl{LinkAttrs: attrs, Local: l, Remote: r, Ttl: s.TTL, Proto: unix.IPPROTO_IPV6, Flags: ip6tnlIgnEncapLimit}, nil
	case config.KindVXLAN:
		return &netlink.Vxlan{LinkAttrs: attrs, VxlanId: int(s.VNI), SrcAddr: l, Group: r, Port: int(s.Port), TTL: int(s.TTL), Learning: true}, nil
	case config.KindGENEVE:
		// geneve has no local-address attribute; the kernel picks the source by route.
		return &netlink.Geneve{LinkAttrs: attrs, ID: s.VNI, Remote: r, Dport: s.Port, Ttl: s.TTL}, nil
	case config.KindWireGuard:
		return &netlink.Wireguard{LinkAttrs: attrs}, nil
	}
	return nil, fmt.Errorf("unsupported kind %s", s.Kind)
}

// create adds the kernel interface for s and configures what can only be
// set right after creation (WireGuard keys and peer).
func create(s LinkSpec) error {
	if s.Kind == config.KindL2TPv3 {
		return createL2TP(s)
	}
	l, err := buildLink(s)
	if err != nil {
		return err
	}
	if err := netlink.LinkAdd(l); err != nil {
		return fmt.Errorf("create %s (%s): %w", s.Name, s.Kind, explain(err))
	}
	if s.Kind == config.KindWireGuard {
		if err := wgConfigure(s); err != nil {
			netlink.LinkDel(l)
			return err
		}
	}
	if s.IgnoreDF {
		// The netlink library has no attribute for it.
		if err := ipCmd("link", "set", "dev", s.Name, "type", string(s.Kind), "ignore-df"); err != nil {
			netlink.LinkDel(l)
			return fmt.Errorf("ignore-df on %s: %w", s.Name, err)
		}
	}
	return nil
}

// delLink removes one of our interfaces (L2TP sessions go with their tunnel).
func delLink(l netlink.Link) error {
	if id, ok := l2tpTunnelOf(l.Attrs().Name); ok {
		return ipCmd("l2tp", "del", "tunnel", "tunnel_id", id)
	}
	return netlink.LinkDel(l)
}

// ensure makes the kernel interface match s. alias is the full alias to set.
// Returns true if the link was (re)created.
func ensure(s LinkSpec, alias string) (bool, error) {
	cur, err := netlink.LinkByName(s.Name)
	created := false
	if err == nil && cur.Attrs().Alias != alias {
		if err := delLink(cur); err != nil {
			return false, fmt.Errorf("remove stale %s: %w", s.Name, err)
		}
		cur = nil
	} else if err != nil {
		var nf netlink.LinkNotFoundError
		if !errors.As(err, &nf) {
			return false, err
		}
		cur = nil
	}
	if cur == nil {
		if err := create(s); err != nil {
			return false, err
		}
		if cur, err = netlink.LinkByName(s.Name); err != nil {
			return false, err
		}
		// The alias marks the link as ours and complete; set it last.
		if err := netlink.LinkSetAlias(cur, alias); err != nil {
			delLink(cur)
			return false, err
		}
		created = true
	}
	return created, configure(cur, s)
}

// configure brings an existing interface's MTU, addresses and state in line.
func configure(cur netlink.Link, s LinkSpec) error {
	if cur.Attrs().MTU != s.MTU {
		if err := netlink.LinkSetMTU(cur, s.MTU); err != nil {
			return fmt.Errorf("set mtu on %s: %w", s.Name, err)
		}
	}
	// An address that can't be added doesn't keep the tunnel down: it is
	// brought up with the others and the error reported.
	addrs, err := usableAddrs(s.Name, s.Addrs)
	if aerr := syncAddrs(cur, addrs); aerr != nil {
		err = errors.Join(err, aerr)
	}
	acceptKeepalives(s)
	if cur.Attrs().Flags&net.FlagUp == 0 {
		if uerr := netlink.LinkSetUp(cur); uerr != nil {
			return errors.Join(err, fmt.Errorf("bring up %s: %w", s.Name, uerr))
		}
	}
	return err
}

// acceptKeepalives lets a router's GRE, IPIP and 6to4 keepalives through.
// MikroTik (keepalive=10s,10 by default) sends, inside the tunnel, a packet
// from this server's address back to itself, which the kernel drops as
// martian unless accept_local is on: the router then never hears its
// keepalives back and keeps the tunnel down. NeoTunnel at both ends sends
// none, so only tunnels to a router need it.
func acceptKeepalives(s LinkSpec) {
	if !s.Router || !s.Remote.Is4() {
		return
	}
	switch s.Kind {
	case config.KindGRE, config.KindIPIP, config.KindSIT:
		if err := sysctl.SetIface(s.Name, "accept_local", "1"); err != nil {
			log.Printf("%s: a router's keepalives won't come back: %v", s.Name, err)
		}
	}
}

func syncAddrs(l netlink.Link, want []netip.Prefix) error {
	have, err := netlink.AddrList(l, netlink.FAMILY_ALL)
	if err != nil {
		return err
	}
	keep := map[string]bool{}
	for _, p := range want {
		keep[p.String()] = true
	}
	for _, a := range have {
		if a.IP.IsLinkLocalUnicast() {
			continue
		}
		p, ok := netip.AddrFromSlice(a.IP)
		if !ok {
			continue
		}
		ones, _ := a.Mask.Size()
		if !keep[netip.PrefixFrom(p.Unmap(), ones).String()] {
			netlink.AddrDel(l, &a)
		}
	}
	for _, p := range want {
		a := &netlink.Addr{IPNet: &net.IPNet{IP: toIP(p.Addr()), Mask: net.CIDRMask(p.Bits(), p.Addr().BitLen())}}
		if err := netlink.AddrReplace(l, a); err != nil {
			return fmt.Errorf("address %s on %s: %w", p, l.Attrs().Name, err)
		}
	}
	return nil
}

func explain(err error) error {
	switch {
	case errors.Is(err, unix.EEXIST):
		return fmt.Errorf("%w (another tunnel with the same type, endpoints and key already exists)", err)
	case errors.Is(err, unix.EOPNOTSUPP), errors.Is(err, unix.ENODEV):
		return fmt.Errorf("%w (kernel module missing? try: modprobe the tunnel module)", err)
	}
	return err
}

// keylessType is the kernel link type of a kind that has no key: the kernel
// tells two of them apart by their addresses alone (a FOU port doesn't
// count), so only one may run between the same two addresses.
func keylessType(k config.Kind) string {
	switch k {
	case config.KindSIT:
		return "sit"
	case config.KindIPIP:
		return "ipip"
	case config.KindIPIP6, config.KindIP6IP6:
		return "ip6tnl"
	}
	return ""
}

// linkEnds returns a keyless tunnel link's addresses.
func linkEnds(l netlink.Link) (local, remote net.IP, ok bool) {
	switch v := l.(type) {
	case *netlink.Sittun:
		return v.Local, v.Remote, true
	case *netlink.Iptun:
		return v.Local, v.Remote, true
	case *netlink.Ip6tnl:
		return v.Local, v.Remote, true
	}
	return nil, nil, false
}

// holder finds the interface that already runs s's keyless kind between
// s's two addresses (what makes creating s fail with "file exists").
func holder(s LinkSpec) netlink.Link {
	typ := keylessType(s.Kind)
	if typ == "" {
		return nil
	}
	ls, err := netlink.LinkList()
	if err != nil {
		return nil
	}
	for _, l := range ls {
		if l.Type() != typ || l.Attrs().Name == s.Name {
			continue
		}
		lo, re, ok := linkEnds(l)
		if ok && lo.Equal(toIP(s.Local)) && re.Equal(toIP(s.Remote)) {
			return l
		}
	}
	return nil
}

// freeEnds clears the way for s when the kernel already has a keyless
// tunnel between its addresses. One of ours that no tunnel wants (left
// behind, renamed, or a speed test's) is removed and true returned, so the
// caller retries. Anything else is explained: an interface of another
// NeoTunnel instance or another program is never touched.
func freeEnds(s LinkSpec, want map[string]bool) (bool, error) {
	l := holder(s)
	if l == nil {
		return false, nil
	}
	a := l.Attrs()
	mine := ourAlias(a.Alias) || ourName(a.Name)
	if mine && !want[a.Name] {
		if err := delLink(l); err != nil {
			return false, fmt.Errorf("remove leftover %s holding %s→%s: %w", a.Name, s.Local, s.Remote, err)
		}
		return true, nil
	}
	who := "another program"
	switch {
	case mine:
		who = "tunnel " + strings.TrimPrefix(a.Name, IfPrefix)
	case strings.HasPrefix(a.Alias, "neotunnel"):
		who = "another NeoTunnel instance"
	}
	return false, fmt.Errorf("interface %s (%s) already runs %s between %s and %s, and the kernel allows only one, even on another UDP port: remove it (ip link del %s) or pick GRE/GENEVE",
		a.Name, who, l.Type(), s.Local, s.Remote, a.Name)
}

// owned lists our interfaces keyed by name, with their alias.
func owned() (map[string]netlink.Link, error) {
	ls, err := netlink.LinkList()
	if err != nil {
		return nil, err
	}
	out := map[string]netlink.Link{}
	for _, l := range ls {
		if ourAlias(l.Attrs().Alias) {
			out[l.Attrs().Name] = l
		}
	}
	return out, nil
}

// strayGrace is how long an interface with our name but none of our tags
// is left alone: one another process is creating right now (the CLI
// running a test while the daemon applies) gets its tag within moments.
const strayGrace = time.Minute

var (
	strayMu   sync.Mutex
	straySeen = map[string]time.Time{}
)

// ourName reports whether an interface name is in NeoTunnel's own space:
// nt-<tunnel> and ntx-<test tunnel>.
func ourName(n string) bool {
	return strings.HasPrefix(n, IfPrefix) || strings.HasPrefix(n, BenchPrefix)
}

// strays lists interfaces named like ours that carry none of our tags and
// that no tunnel here wants: left behind by a process that died between
// creating an interface and tagging it, or by an older version. Cleanup
// by tag alone never sees them. With grace, only those first seen at
// least that long ago.
func strays(want map[string]bool, grace time.Duration, now time.Time) ([]netlink.Link, error) {
	ls, err := netlink.LinkList()
	if err != nil {
		return nil, err
	}
	strayMu.Lock()
	defer strayMu.Unlock()
	present := map[string]bool{}
	var out []netlink.Link
	for _, l := range ls {
		a := l.Attrs()
		if !ourName(a.Name) || want[a.Name] || ourAlias(a.Alias) {
			continue
		}
		present[a.Name] = true
		first, ok := straySeen[a.Name]
		if !ok {
			first = now
			straySeen[a.Name] = now
		}
		if now.Sub(first) >= grace {
			out = append(out, l)
		}
	}
	for n := range straySeen {
		if !present[n] {
			delete(straySeen, n)
		}
	}
	return out, nil
}

// ourAlias reports whether an interface alias is one of our tags.
func ourAlias(alias string) bool {
	return strings.HasPrefix(alias, aliasPersistent) || strings.HasPrefix(alias, aliasBench) || strings.HasPrefix(alias, aliasUser)
}

func benchExpired(alias string, now time.Time) bool {
	rest, ok := strings.CutPrefix(alias, aliasBench)
	if !ok {
		return false
	}
	exp, _, _ := strings.Cut(rest, ":")
	n, err := strconv.ParseInt(exp, 10, 64)
	return err != nil || now.Unix() > n
}

// RouteSource is the default Resolver: the kernel's source address for remote.
func RouteSource(remote netip.Addr) (netip.Addr, error) {
	rs, err := netlink.RouteGet(toIP(remote))
	if err != nil {
		return netip.Addr{}, err
	}
	for _, r := range rs {
		if a, ok := netip.AddrFromSlice(r.Src); ok && a.IsValid() && !a.IsUnspecified() {
			return a.Unmap(), nil
		}
	}
	return netip.Addr{}, fmt.Errorf("kernel returned no source address")
}
