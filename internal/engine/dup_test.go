package engine

import (
	"net/netip"
	"os"
	"strings"
	"testing"
)

func TestDupScript(t *testing.T) {
	ls := []SmartLink{
		{Group: "de", Addr: netip.MustParsePrefix("10.230.0.1/32"), Far: netip.MustParseAddr("10.230.0.2"), Member: "g1", Dev: "nt-g1",
			Dup: true, DupMember: "s1", DupDev: "nt-s1", DupVia: netip.MustParseAddr("10.10.0.2"), Ifs: []string{"nt-g1", "nt-s1"}},
		{Group: "nl", Addr: netip.MustParsePrefix("10.230.0.5/32"), Far: netip.MustParseAddr("10.230.0.6"), Member: "w1", Dev: "nt-w1"},
		// Copies on, but no reserve runs here: number them all the same.
		{Group: "tr", Addr: netip.MustParsePrefix("10.230.0.9/32"), Far: netip.MustParseAddr("10.230.0.10"), Member: "i1", Dev: "nt-i1",
			Dup: true, Ifs: []string{"nt-i1"}},
	}
	s := DupScript(ls, 61234)
	if os.Getenv("NT_DUMP") != "" {
		os.WriteFile(os.Getenv("NT_DUMP"), []byte(s), 0o644)
	}
	for _, want := range []string{
		`oifname "nt-g1" ip daddr 10.230.0.2 meta l4proto udp udp length <= 700 ip frag-off & 0x3fff == 0 ip id set (numgen inc mod 65536 offset 61234) << 16 limit rate 4000/second burst 1000 packets dup to 10.10.0.2 device "nt-s1"`,
		`iifname { "nt-g1", "nt-s1" } ip saddr 10.230.0.2 ip daddr 10.230.0.1 meta l4proto udp`,
		`oifname "nt-i1" ip daddr 10.230.0.10 meta l4proto udp udp length <= 700 ip frag-off & 0x3fff == 0 ip id set (numgen inc mod 65536 offset 61234) << 16` + "\n",
		"ip id . udp sport . udp dport @seen1 counter drop",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("script lacks %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "nt-w1") {
		t.Errorf("a group without copies is in the script:\n%s", s)
	}
	if got := DupScript(ls[1:2], 0); strings.Contains(got, "chain") {
		t.Errorf("no group copies, yet the script makes chains:\n%s", got)
	}
}
