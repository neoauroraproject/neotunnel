package config

import "testing"

func TestTakenByAddress(t *testing.T) {
	dns := Tunnel{Carrier: CarrierDNS, Sides: [2]Side{{Endpoint: "203.0.113.5"}, {Endpoint: "198.51.100.7"}}}
	plain := Tunnel{Sides: dns.Sides}
	for _, c := range []struct {
		keys       []string
		dns, plain bool
	}{
		{[]string{"udp/53"}, true, true},                            // every address
		{[]string{"udp/53@lo"}, false, true},                        // systemd-resolved
		{[]string{"udp/53@=192.168.122.1"}, false, true},            // dnsmasq on a bridge
		{[]string{"udp/53@=203.0.113.5"}, true, true},               // the server's own address
		{[]string{"udp/5353@=203.0.113.5", "tcp/53"}, false, false}, // other ports
	} {
		keys := map[string]bool{}
		for _, k := range c.keys {
			keys[k] = true
		}
		if got := Taken(keys, dns, "udp/53"); got != c.dns {
			t.Errorf("%v: DNS carrier taken = %v, want %v", c.keys, got, c.dns)
		}
		if got := Taken(keys, plain, "udp/53"); got != c.plain {
			t.Errorf("%v: plain tunnel taken = %v, want %v", c.keys, got, c.plain)
		}
	}
}
