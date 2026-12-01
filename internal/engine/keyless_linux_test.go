package engine

import (
	"errors"
	"net/netip"
	"os"
	"strings"
	"testing"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"neotunnel/internal/config"
)

// TestLeftoverSITMakesWay needs root and the sit module: a SIT left behind
// between the same two addresses (a deleted or renamed 6to4 carrier, on a
// UDP port or not) must not block the new one; another program's is named.
func TestLeftoverSITMakesWay(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	local, remote := netip.MustParseAddr("192.0.2.10"), netip.MustParseAddr("198.51.100.20")
	mk := func(name string) LinkSpec {
		return LinkSpec{Name: name, Tunnel: strings.TrimPrefix(name, IfPrefix), Kind: config.KindSIT, Local: local, Remote: remote, MTU: 1480, TTL: 64}
	}
	old, foreign, fresh := mk(IfPrefix+"zold-6"), mk("zforeign6"), mk(IfPrefix+"znew-6")
	t.Cleanup(func() {
		for _, n := range []string{old.Name, foreign.Name, fresh.Name} {
			if l, err := netlink.LinkByName(n); err == nil {
				netlink.LinkDel(l)
			}
		}
	})
	want := map[string]bool{fresh.Name: true}

	// Ours, no longer wanted: removed, then the new one is created.
	if _, err := ensure(old, aliasPersistent+"old"); err != nil {
		t.Skipf("can't create a SIT here: %v", err)
	}
	_, err := ensure(fresh, aliasPersistent+"new")
	if !errors.Is(err, unix.EEXIST) {
		t.Fatalf("second SIT between the same addresses: %v, want EEXIST", err)
	}
	if retry, err := freeEnds(fresh, want); !retry || err != nil {
		t.Fatalf("freeEnds = %v, %v; want the leftover removed", retry, err)
	}
	if _, err := ensure(fresh, aliasPersistent+"new"); err != nil {
		t.Fatalf("after removing the leftover: %v", err)
	}
	if _, err := netlink.LinkByName(old.Name); err == nil {
		t.Error("leftover still there")
	}

	// Another program's: left alone and named.
	netlink.LinkDel(mustLink(t, fresh.Name))
	if err := create(foreign); err != nil {
		t.Fatal(err)
	}
	retry, err := freeEnds(fresh, want)
	if retry || err == nil || !strings.Contains(err.Error(), foreign.Name) || !strings.Contains(err.Error(), "another program") {
		t.Fatalf("freeEnds = %v, %v; want an error naming %s", retry, err, foreign.Name)
	}
	if _, err := netlink.LinkByName(foreign.Name); err != nil {
		t.Error("another program's interface was removed")
	}
}

func mustLink(t *testing.T, name string) netlink.Link {
	l, err := netlink.LinkByName(name)
	if err != nil {
		t.Fatal(err)
	}
	return l
}
