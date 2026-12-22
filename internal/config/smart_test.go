package config

import "testing"

func TestAllocateSmart(t *testing.T) {
	st := &State{Self: "hub", Peers: []Peer{{Name: "edge", Busy: []string{"10.76.0.4/30"}}}}
	g := Smart{Name: "de", Nodes: [2]string{"hub", "edge"}}
	if err := st.AllocateSmart(&g); err != nil || g.Net4 != "10.76.0.0/30" {
		t.Fatalf("%v %q", err, g.Net4)
	}
	st.Smart = append(st.Smart, g)
	g2 := Smart{Name: "de2", Nodes: [2]string{"hub", "edge"}}
	// 10.76.0.0 is ours, 10.76.0.4 the far server's for another main server.
	if err := st.AllocateSmart(&g2); err != nil || g2.Net4 != "10.76.0.8/30" {
		t.Fatalf("%v %q", err, g2.Net4)
	}
	if a, _ := g.Addr(0); a.String() != "10.76.0.1" {
		t.Fatalf("side 0 %s", a)
	}
	if a, _ := g.Addr(1); a.String() != "10.76.0.2" {
		t.Fatalf("side 1 %s", a)
	}
	// The far server reports the group's addresses busy for other masters.
	nets, _ := st.Busy("")
	found := false
	for _, n := range nets {
		found = found || n == "10.76.0.0/30"
	}
	if !found {
		t.Fatalf("busy %v lacks the group", nets)
	}
}

// A master's group runs here under this node's own name for its side and
// the local names of its members.
func TestManagedSmartGroups(t *testing.T) {
	st := &State{Self: "edge", Tunnels: []Tunnel{{Name: "de-1", Kind: KindGRE, Sides: [2]Side{{Node: "edge"}, {Node: "x"}}}},
		Managed: &Managed{Master: MasterRef{Name: "hub", PublicKey: "k1"}, Self: "e1",
			Smart: []Smart{{Name: "de", Nodes: [2]string{"hub", "e1"}, Net4: "10.76.0.0/30", Members: []string{"de-1", "de-2"}, Pinned: "de-1"}}}}
	gs := st.SmartGroups()
	if len(gs) != 1 {
		t.Fatalf("%+v", gs)
	}
	g := gs[0]
	if side, ok := g.SideOf("edge"); !ok || side != 1 {
		t.Fatalf("side %d %v", side, ok)
	}
	// de-1 is also the name of a tunnel of this node's own: renamed.
	if g.Members[0] == "de-1" || g.Members[1] != "de-2" || g.Pinned != g.Members[0] {
		t.Fatalf("members %v pinned %q", g.Members, g.Pinned)
	}
	if g.MasterName != "hub" || !st.IsSmart("de") {
		t.Fatalf("%+v", g)
	}
}
