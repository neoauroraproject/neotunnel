package manage

import (
	"testing"

	"neotunnel/internal/config"
)

// smartState is a server with tunnels t1, t2 and smart tunnel sm to de, and
// t3 to nl.
func smartState(t *testing.T) {
	t.Helper()
	dir := config.Dir
	config.Dir = t.TempDir()
	t.Cleanup(func() { config.Dir = dir })
	if _, err := config.Update(func(s *config.State) error {
		s.Self, s.Address, s.AgentPort = "ir", "192.0.2.1", 7710
		for n, p := range map[string]string{"t1": "de", "t2": "de", "m1": "de", "t3": "nl"} {
			s.Tunnels = append(s.Tunnels, config.Tunnel{Name: n, Kind: config.KindGRE,
				Sides: [2]config.Side{{Node: "ir", Endpoint: "192.0.2.1"}, {Node: p, Endpoint: "198.51.100.1"}}})
		}
		g := config.Smart{Name: "sm", Nodes: [2]string{"ir", "de"}, Members: []string{"m1"}}
		if err := s.AllocateSmart(&g); err != nil {
			return err
		}
		s.Smart = []config.Smart{g}
		s.Forwards = []config.Forward{
			{Node: "ir", Tunnel: "t1", Ports: "443", Proto: "both", To: 8443, Backup: "t2", Best: true, Plan: &config.PortPlan{QuotaGB: 50}},
			{Node: "ir", Tunnel: "t2", Ports: "80", Proto: "tcp", Mode: config.ForwardProxy, ProxyVersion: 1},
			{Node: "ir", Tunnel: "t1", Ports: "81", Proto: "tcp", Mode: config.ForwardRelay},
			{Node: "ir", Tunnel: "t1", Ports: "82", Proto: "tcp", Mode: config.ForwardTransparent},
			{Node: "ir", Tunnel: "t1", Ports: "83", Proto: "tcp", Public: true},
			{Node: "ir", Tunnel: "t3", Ports: "84", Proto: "tcp"},
			{Node: "ir", Tunnel: "t1", Ports: "1080", Proto: "tcp", Mode: config.ForwardSocks},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSmartTakesForwards(t *testing.T) {
	smartState(t)
	if _, err := SmartTakeForwards("sm", []ForwardRef{{Tunnel: "t1", Ports: "443"}, {Tunnel: "t2", Ports: "80", Proto: "tcp"}}); err != nil {
		t.Fatal(err)
	}
	st, _ := config.Load()
	f := st.Forwards[0]
	if f.Tunnel != "sm" || f.Ports != "443" || f.Proto != "both" || f.To != 8443 || len(f.Backups()) != 0 || f.Best {
		t.Errorf("443 moved to %+v", f)
	}
	if f.Plan == nil || f.Plan.QuotaGB != 50 {
		t.Errorf("443 lost its sale: %+v", f.Plan)
	}
	if f := st.Forwards[1]; f.Tunnel != "sm" || f.Mode != config.ForwardProxy || f.ProxyVersion != 1 {
		t.Errorf("80 moved to %+v", f)
	}
}

// One that can't move keeps all of them where they are.
func TestSmartTakesAllOrNone(t *testing.T) {
	for _, bad := range []ForwardRef{
		{Tunnel: "t1", Ports: "81"}, {Tunnel: "t1", Ports: "82"}, {Tunnel: "t1", Ports: "83"},
		{Tunnel: "t3", Ports: "84"}, {Tunnel: "t1", Ports: "1080"}, {Tunnel: "t1", Ports: "9"},
	} {
		smartState(t)
		if _, err := SmartTakeForwards("sm", []ForwardRef{{Tunnel: "t1", Ports: "443"}, bad}); err == nil {
			t.Errorf("%s moved", bad.Ports)
		}
		st, _ := config.Load()
		for _, f := range st.Forwards {
			if f.Tunnel == "sm" {
				t.Errorf("with %s: %s moved on its own", bad.Ports, f.Ports)
			}
		}
	}
}

// Every test makes a member with the options it was measured with, and its
// encryption on automatic unless the kind brings its own.
func TestSmartMembersFromEveryTest(t *testing.T) {
	smartState(t)
	yes := true
	if _, err := config.Update(func(s *config.State) error {
		s.Peers = []config.Peer{{Name: "de", Address: "198.51.100.1", PublicKey: "k", AESNI: &yes, SmartTunnels: true, StreamTunnels: true, ObfsCarrier: true, ObfsFakeTCP: true}}
		s.Tunnels, s.Forwards = nil, nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	st, _ := config.Load()
	tests := SmartTests(st, config.Smart{}, st.Peers[0])
	if len(tests) != 16 {
		t.Errorf("%d tests, want 16", len(tests))
	}
	for _, c := range tests {
		s, _ := config.Load()
		g := config.Smart{Name: "germany", Nodes: [2]string{"ir", "de"}}
		name, err := addMember(s, &g, s.Peers[0], c.Name, c.Mode, map[string]bool{})
		if err != nil {
			t.Errorf("%s: %v", c.Name, err)
			continue
		}
		top, _ := s.Tunnel(name)
		b, _ := s.Tunnel(Stack(s, name)[0])
		ki, _ := config.LookupKind(top.Kind)
		if top.AutoEncrypt == ki.Encrypted {
			t.Errorf("%s: automatic encryption %t", c.Name, top.AutoEncrypt)
		}
		if b.Kind != c.Tunnels[0].Kind || b.Carrier != c.Tunnels[0].Carrier || (b.Port == 0) != (c.Port == 0) {
			t.Errorf("%s: made %s, carrier %q, port %d", c.Name, b.Kind, b.Carrier, b.Port)
		}
	}
}
