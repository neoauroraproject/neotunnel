package cli

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"strings"

	"neotunnel/internal/bench"
	"neotunnel/internal/config"
	"neotunnel/internal/forward"
	"neotunnel/internal/identity"
	"neotunnel/internal/manage"
	"neotunnel/internal/smart"
)

// smartLine is the main menu's hint for smart tunnels.
func smartLine(st *config.State) string {
	n := len(st.SmartGroups())
	if n == 0 {
		return "one fixed path to a server, best protocol, reserve ready"
	}
	return fmt.Sprintf("%d · members, order, profile, history", n)
}

// smartTunnels lists the smart tunnels and makes new ones.
func (s *session) smartTunnels() {
	sel := 0
	for {
		st, err := loadNode()
		if err != nil {
			return
		}
		gs := st.SmartGroups()
		ss := smart.Load()
		var items []item
		for _, g := range gs {
			hint := fmt.Sprintf("%s%s · on %s · %d member(s)", flagOf(st, nodeLabel(st, g.Nodes[1])), nodeLabel(st, g.Nodes[1]), memberKind(st, ss.ActiveOf(g)), len(g.Members))
			if x := ss[g.Name]; x != nil && x.Down != 0 {
				hint += " · " + red("down")
			}
			if g.MasterName != "" {
				hint += " · from " + g.MasterName
			}
			items = append(items, item{shown(g.Label, g.Name), hint, false})
		}
		items = append(items, item{"+ New smart tunnel", "test every protocol to a server and make the best one, with a reserve", false})
		sel = s.choose("Smart tunnels", items, sel)
		if s.quit || sel < 0 {
			return
		}
		if sel == len(gs) {
			s.newSmart()
			continue
		}
		s.smartActions(gs[sel].Name)
	}
}

// memberKind is the protocol a member runs, for lists.
func memberKind(st *config.State, name string) string {
	ts, _ := st.Effective()
	for _, t := range ts {
		if t.Name == name {
			if t.Mode != "" {
				return t.Mode
			}
			return string(t.Kind)
		}
	}
	if name == "" {
		return "nothing"
	}
	return name
}

func (s *session) newSmart() {
	st, err := loadNode()
	if err != nil {
		return
	}
	var peers []config.Peer
	var items []item
	for _, p := range st.Peers {
		if p.Paired() && p.SmartTunnels {
			peers = append(peers, p)
			items = append(items, item{flagOf(st, shown(p.Label, p.Name)) + shown(p.Label, p.Name), p.Address, false})
		}
	}
	if len(peers) == 0 {
		s.page("New smart tunnel", func() error {
			return fmt.Errorf("no connected destination server runs this version yet: add one, or upgrade it, first")
		})
		return
	}
	i := s.choose("Smart tunnel to which server?", items, 0)
	if s.quit || i < 0 {
		return
	}
	p := peers[i]
	profiles := []string{config.SmartBalanced, config.SmartSpeed, config.SmartGaming}
	j := s.choose("Profile", []item{
		{"Balanced", "speed and ping together (default)", false},
		{"Speed", "the most throughput", false},
		{"Gaming", "the lowest ping and jitter; probed 5 times a second", false},
	}, 0)
	if s.quit || j < 0 {
		return
	}
	k := s.choose("Reserves kept ready", []item{{"1 reserve", "", false}, {"2 reserves", "", false}}, 0)
	if s.quit || k < 0 {
		return
	}
	req := manage.SmartRequest{Peer: p.Name, Name: defaultSmartName(st, p.Name), Profile: profiles[j], Reserves: k + 1}
	fwd, ok := s.t.input("Ports to forward on it (e.g. 443,8443; empty = none)", "", func(v string) error {
		if v == "" {
			return nil
		}
		_, err := forward.ParsePorts(v)
		return err
	})
	if !ok {
		return
	}
	req.Forward = strings.TrimSpace(fwd)
	if !s.t.confirm("Test every protocol to "+bold(p.Name)+" (about 2-4 minutes) and make smart tunnel "+bold(req.Name)+"?", true) {
		return
	}
	s.page("Smart tunnel "+req.Name+" → "+p.Name, func() error {
		id, err := identity.LoadOrCreate()
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		g, _, ch, err := manage.CreateSmart(ctx, id, req, func(x string) { info("%s", x) }, func(res bench.Result) {
			switch res.Status {
			case bench.StatusPassed:
				success("%s connects (%.1f ms)", res.Title, float64(res.Latency.Avg.Microseconds())/1000)
			case bench.StatusFailed, bench.StatusSkipped:
				warn("%s: %s", res.Title, res.Err)
			case bench.StatusDone:
				if res.Err == "" {
					info("%s: download %s, upload %s", res.Title, bench.Rate(res.Down), bench.Rate(res.Up))
				}
			}
		})
		if err != nil {
			return err
		}
		printChange(ch)
		printSmart(g)
		return nil
	})
}

func (s *session) smartActions(name string) {
	sel := 0
	for {
		st, err := loadNode()
		if err != nil {
			return
		}
		var g *config.Smart
		for _, x := range st.SmartGroups() {
			if x.Name == name {
				x := x
				g = &x
			}
		}
		if g == nil {
			return
		}
		own := g.Owned(st.Self)
		set := manage.SmartSettingsOf(*g)
		sense := set.Sense
		if sense == "" {
			sense = config.SenseNormal
		}
		items := []item{
			{"Details and history", "members, settings and why it moved", false},
			{"Members and order", strings.Join(g.Members, ", "), !own},
			{"Profile", set.Profile, !own},
			{"Reserves", fmt.Sprintf("%d", set.Reserves), !own},
			{"Sensitivity", sense + " · how soon a silent member is given up", !own},
			{"Bring ports here", "ports of your other tunnels to this server", !own},
			{"Remove", "with its members and forwards, on both servers", !own},
		}
		title := "Smart tunnel " + shown(g.Label, g.Name)
		if !own {
			title += " · made on " + g.MasterName
		}
		sel = s.choose(title, items, sel)
		if s.quit || sel < 0 {
			return
		}
		apply := func(f func(*manage.SmartSettings)) {
			f(&set)
			s.page("Smart tunnel "+name, func() error {
				ch, err := manage.SetSmart(name, set)
				if err != nil {
					return err
				}
				printChange(ch)
				success("saved")
				return nil
			})
		}
		switch sel {
		case 0:
			s.page("Smart tunnel "+name, func() error { printSmart(*g); printSmartDetail(*g); return nil })
		case 1:
			s.smartMembers(name)
		case 2:
			ps := []string{config.SmartBalanced, config.SmartSpeed, config.SmartGaming}
			if i := s.choose("Profile", []item{{"Balanced", "", false}, {"Speed", "", false}, {"Gaming", "", false}}, slices.Index(ps, set.Profile)); i >= 0 && !s.quit {
				apply(func(x *manage.SmartSettings) { x.Profile = ps[i] })
			}
		case 3:
			if i := s.choose("Reserves kept ready", []item{{"1 reserve", "", false}, {"2 reserves", "", false}}, set.Reserves-1); i >= 0 && !s.quit {
				apply(func(x *manage.SmartSettings) { x.Reserves = i + 1 })
			}
		case 4:
			ss := []string{config.SenseFast, "", config.SenseCareful}
			if i := s.choose("Sensitivity", []item{{"Fast", "about 1 s", false}, {"Normal", "about 3 s (default)", false}, {"Careful", "about 10 s", false}}, slices.Index(ss, set.Sense)); i >= 0 && !s.quit {
				apply(func(x *manage.SmartSettings) { x.Sense = ss[i] })
			}
		case 5:
			s.takePorts(name)
		case 6:
			if s.t.confirm("Remove smart tunnel "+bold(name)+" with its members and forwards on both servers?", false) {
				s.page("Removing "+name, func() error {
					ch, err := manage.RemoveSmart(name)
					if err != nil {
						return err
					}
					printChange(ch)
					success("removed smart tunnel %s", name)
					return nil
				})
				return
			}
		}
	}
}

// takePorts moves forwards of other tunnels to the same server onto the
// smart tunnel named name, one at a time or all.
func (s *session) takePorts(name string) {
	for {
		st, err := loadNode()
		if err != nil {
			return
		}
		g, ok := st.SmartGroup(name)
		if !ok {
			return
		}
		can, cant := movable(st, *g)
		if len(can) == 0 {
			s.page("Bring ports to "+name, func() error {
				for _, c := range cant {
					warn("%s", c)
				}
				info("no port on your other tunnels to %s can move", g.Nodes[1])
				return nil
			})
			return
		}
		items := []item{{"All of them", refPorts(can), false}}
		for _, r := range can {
			items = append(items, item{r.Ports, r.Proto + " via " + r.Tunnel, false})
		}
		for _, c := range cant {
			items = append(items, item{c, "", true})
		}
		c := s.choose("Bring which ports to "+name+"?", items, 0)
		if s.quit || c < 0 {
			return
		}
		refs := can
		if c > 0 {
			refs = can[c-1 : c]
		}
		s.page("Bring ports to "+name, func() error {
			ch, err := manage.SmartTakeForwards(name, refs)
			if err != nil {
				return err
			}
			printChange(ch)
			success("moved to %s: %s", name, refPorts(refs))
			return nil
		})
	}
}

// smartMembers moves a group's members up and down its order and pins one.
func (s *session) smartMembers(name string) {
	sel := 0
	for {
		st, err := loadNode()
		if err != nil {
			return
		}
		g, ok := st.SmartGroup(name)
		if !ok {
			return
		}
		ss := smart.Load()
		active := ss.ActiveOf(*g)
		var items []item
		for _, m := range g.Members {
			hint := memberKind(st, m)
			if m == active {
				hint += " · active"
			} else {
				hint += " · reserve"
			}
			if m == g.Pinned {
				hint += " · pinned"
			}
			items = append(items, item{m, hint, false})
		}
		sel = s.choose("Order of "+name+" (first = preferred)", items, sel)
		if s.quit || sel < 0 {
			return
		}
		m := g.Members[sel]
		pinText := "Pin it"
		if g.Pinned == m {
			pinText = "Unpin it"
		}
		a := s.choose("Member "+m, []item{
			{"Move up", "", sel == 0},
			{"Move down", "", sel == len(g.Members)-1},
			{pinText, "prefer it; it still moves to a reserve if it stops", false},
		}, 0)
		if s.quit || a < 0 {
			continue
		}
		order, pin := slices.Clone(g.Members), g.Pinned
		switch a {
		case 0:
			order[sel], order[sel-1] = order[sel-1], order[sel]
			sel--
		case 1:
			order[sel], order[sel+1] = order[sel+1], order[sel]
			sel++
		case 2:
			order = nil
			if pin == m {
				pin = ""
			} else {
				pin = m
			}
		}
		if _, err := manage.SmartOrder(name, order, pin); err != nil {
			s.page("Order of "+name, func() error { return err })
		}
	}
}
