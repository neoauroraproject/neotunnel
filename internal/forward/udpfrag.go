package forward

import (
	"fmt"
	"slices"
	"strings"
)

// udpFragScript lets forwarded UDP that is too big for its tunnel be
// fragmented instead of dropped. A WireGuard client of X-UI sends packets
// of up to 1420 + 28 bytes with DF set, larger than most tunnels' MTU once
// their own headers are counted: the kernel drops them and answers with an
// ICMP message WireGuard ignores, so the client connects and then stalls on
// anything big. TCP is clamped instead (see the forward chain).
//
// The kernel compares a DF packet with the tunnel's MTU before the forward
// hook, so DF is cleared on the way in, after DNAT (priority -90), on
// unfragmented IPv4 packets of UDP forwards only. IPv6 is never fragmented
// on the way.
func udpFragScript(rules []Rule) string {
	var b strings.Builder
	for _, r := range rules {
		if !r.Target.Is4() || !slices.Contains(r.Proto, "udp") {
			continue
		}
		fmt.Fprintf(&b, "    meta nfproto ipv4 iifname != \"%s\" ct direction original ct status dnat meta l4proto udp ct original proto-dst { %s } ip frag-off & 0x5fff == 0x4000 ip frag-off set 0\n",
			ifGlob, r.Ports)
	}
	if b.Len() == 0 {
		return ""
	}
	return "  chain udp_frag {\n    type filter hook prerouting priority -90; policy accept;\n" + b.String() + "  }\n"
}
