package forward

import (
	"net/netip"
	"strings"
	"testing"
)

func TestUDPForwardsMayFragment(t *testing.T) {
	udp := Rule{Iface: "nt-t1", Proto: []string{"tcp", "udp"}, Ports: "2053, 8443", Target: netip.MustParseAddr("10.77.0.2")}
	s := Script(Ruleset{Rules: []Rule{udp}})
	want := "ct original proto-dst { 2053, 8443 } ip frag-off & 0x5fff == 0x4000 ip frag-off set 0"
	if !strings.Contains(s, "chain udp_frag {") || !strings.Contains(s, want) {
		t.Errorf("no DF clearing for the UDP forward:\n%s", s)
	}

	tcp := Rule{Iface: "nt-t1", Proto: []string{"tcp"}, Ports: "443", Target: netip.MustParseAddr("10.77.0.2")}
	v6 := Rule{Iface: "nt-t2", Proto: []string{"udp"}, Ports: "443", Target: netip.MustParseAddr("fd00::2")}
	if s := Script(Ruleset{Rules: []Rule{tcp, v6}}); strings.Contains(s, "udp_frag") {
		t.Errorf("DF cleared for TCP or IPv6:\n%s", s)
	}
}
