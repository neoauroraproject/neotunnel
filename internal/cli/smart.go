package cli

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"neotunnel/internal/bench"
	"neotunnel/internal/config"
	"neotunnel/internal/identity"
	"neotunnel/internal/manage"
	"neotunnel/internal/smart"
)

func smartCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "smart",
		Short: "Smart tunnels: one fixed path to a server over the best protocol, with reserves ready",
	}
	cmd.AddCommand(smartNewCmd(), smartListCmd(), smartShowCmd(), smartSetCmd(), smartRemoveCmd(), smartOrderCmd(), smartTakeCmd())
	return cmd
}

func smartNewCmd() *cobra.Command {
	var req manage.SmartRequest
	var allow, deny string
	cmd := &cobra.Command{
		Use:   "new <server>",
		Short: "Test every protocol to a server and make a smart tunnel of the best ones",
		Long: "Tests the protocols to the server with temporary tunnels, makes the best one\n" +
			"the active member and the next ones (the first from another family) reserves,\n" +
			"and gives the group fixed addresses that stay while the member changes.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireRoot(); err != nil {
				return err
			}
			st, err := loadNode()
			if err != nil {
				return err
			}
			req.Peer = args[0]
			if req.Name == "" {
				req.Name = defaultSmartName(st, req.Peer)
			}
			req.Allow, req.Deny = splitList(allow), splitList(deny)
			id, err := identity.LoadOrCreate()
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
			defer stop()
			title(fmt.Sprintf("Smart tunnel %s → %s", req.Name, req.Peer))
			g, _, ch, err := manage.CreateSmart(ctx, id, req, func(s string) { info("%s", s) }, func(res bench.Result) {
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
		},
	}
	f := cmd.Flags()
	f.StringVar(&req.Name, "name", "", "the smart tunnel's name (default: from the server's country)")
	f.StringVar(&req.Label, "label", "", "display name")
	f.StringVar(&req.Profile, "profile", "", "balanced (default), speed or gaming")
	f.IntVar(&req.Reserves, "reserves", 0, fmt.Sprintf("reserves kept ready (1-%d, default 1)", config.MaxReserves))
	f.StringVar(&allow, "allow", "", "only these protocols, e.g. gre,wireguard (default: "+strings.Join(smart.DefaultTests, ",")+")")
	f.StringVar(&deny, "deny", "", "never these protocols")
	f.BoolVar(&req.Quick, "quick", false, "only check which protocols pass (no speed test): the shortest ping wins")
	f.StringVar(&req.Forward, "forward", "", "also forward these ports on it, e.g. 443,8443")
	f.StringVar(&req.Proto, "proto", "", "tcp, udp or both (default) for --forward")
	return cmd
}

func splitList(s string) []string {
	var out []string
	for _, x := range strings.Split(s, ",") {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}

// defaultSmartName names a server's smart tunnel after its country ("de",
// "de2"...), or the server itself.
func defaultSmartName(st *config.State, peer string) string {
	base := peer
	if p, ok := st.Peer(peer); ok && p.Flag() != "" {
		base = strings.ToLower(p.Flag())
	}
	if len(base) > 8 {
		base = base[:8]
	}
	base = strings.TrimRight(base, "-")
	name := base
	for i := 2; st.IsSmart(name) || hasTunnel(st, name); i++ {
		name = fmt.Sprintf("%s%d", base, i)
	}
	return name
}

func hasTunnel(st *config.State, name string) bool {
	ts, _ := st.Effective()
	for _, t := range ts {
		if t.Name == name {
			return true
		}
	}
	_, ok := st.Tunnel(name)
	return ok
}

func printSmart(g config.Smart) {
	ss := smart.Load()
	active := ss.ActiveOf(g)
	side := 0
	kinds := map[string]string{}
	if st, err := loadNode(); err == nil {
		side, _ = g.SideOf(st.Self)
		ts, _ := st.Effective()
		for _, t := range ts {
			kinds[t.Name] = t.Mode
			if t.Mode == "" {
				kinds[t.Name] = string(t.Kind)
			}
		}
	}
	mine, _ := g.Addr(side)
	far, _ := g.Addr(1 - side)
	success("%s → %s  fixed addresses %s (here) and %s (there)", bold(g.Name), g.Nodes[1], mine, far)
	for i, m := range g.Members {
		role := "reserve"
		if m == active {
			role = "active"
		}
		pin := ""
		if m == g.Pinned {
			pin = " (pinned)"
		}
		fmt.Printf("    %d. %-10s %-10s %s%s\n", i+1, m, kinds[m], role, pin)
	}
	if len(g.Candidates) > 0 {
		fmt.Printf("    candidates: %s\n", strings.Join(g.Candidates, ", "))
	}
}

func smartListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List smart tunnels with their members",
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := loadNode()
			if err != nil {
				return err
			}
			gs := st.SmartGroups()
			if len(gs) == 0 {
				info("no smart tunnels yet: %s smart new <server>", cmd.Root().Name())
				return nil
			}
			for _, g := range gs {
				printSmart(g)
			}
			return nil
		},
	}
}

func smartTakeCmd() *cobra.Command {
	var all bool
	cmd := &cobra.Command{
		Use:   "take <name> [ports...]",
		Short: "Move ports already forwarded on other tunnels to the same server onto a smart tunnel",
		Long: "Moves forwards of other tunnels to the same server onto the smart tunnel, all in\n" +
			"one change. Name each by its ports as \"forward list\" shows them, or --all for\n" +
			"every one that can move (nat and proxy modes). Their traffic counts stay.",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireRoot(); err != nil {
				return err
			}
			if len(args) == 0 || (len(args) == 1) != all {
				return fmt.Errorf("give the smart tunnel's name and the ports to move, or --all")
			}
			st, err := loadNode()
			if err != nil {
				return err
			}
			g, ok := st.SmartGroup(args[0])
			if !ok {
				return fmt.Errorf("unknown smart tunnel %q", args[0])
			}
			can, _ := movable(st, *g)
			refs := can
			if !all {
				refs = nil
				for _, p := range args[1:] {
					n := len(refs)
					for _, f := range st.Forwards {
						if f.Node == st.Self && !f.Fetch && f.Ports == p && f.Tunnel != g.Name {
							refs = append(refs, manage.ForwardRef{Tunnel: f.Tunnel, Ports: f.Ports, Proto: f.Proto})
						}
					}
					if len(refs) == n {
						return fmt.Errorf("no other tunnel forwards %s", p)
					}
				}
			}
			ch, err := manage.SmartTakeForwards(g.Name, refs)
			if err != nil {
				return err
			}
			printChange(ch)
			success("moved to %s: %s", g.Name, refPorts(refs))
			return nil
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "every port that can move")
	return cmd
}

// movable splits this server's forwards on other tunnels to g's server into
// those that can move to g and why the others can't.
func movable(st *config.State, g config.Smart) (can []manage.ForwardRef, cant []string) {
	for _, f := range st.Forwards {
		if f.Node != st.Self || f.Fetch || f.Tunnel == g.Name {
			continue
		}
		far := ""
		if t, ok := st.Tunnel(f.Tunnel); ok {
			far = farName(st, *t)
		} else if o, ok := st.SmartGroup(f.Tunnel); ok {
			far = o.Nodes[1]
		}
		if far != g.Nodes[1] {
			continue
		}
		if err := manage.SmartMovable(st, g, f); err != nil {
			cant = append(cant, err.Error())
			continue
		}
		can = append(can, manage.ForwardRef{Tunnel: f.Tunnel, Ports: f.Ports, Proto: f.Proto})
	}
	return can, cant
}

func refPorts(refs []manage.ForwardRef) string {
	ps := make([]string, len(refs))
	for i, r := range refs {
		ps[i] = r.Ports
	}
	return strings.Join(ps, ", ")
}

func smartRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "rm <name>",
		Aliases: []string{"remove"},
		Short:   "Remove a smart tunnel, its members and its forwards",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireRoot(); err != nil {
				return err
			}
			ch, err := manage.RemoveSmart(args[0])
			if err != nil {
				return err
			}
			printChange(ch)
			success("removed smart tunnel %s", args[0])
			return nil
		},
	}
}

func smartOrderCmd() *cobra.Command {
	var pin string
	cmd := &cobra.Command{
		Use:   "order <name> [member,member,...]",
		Short: "Set a smart tunnel's order of preference, or pin it to a member",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireRoot(); err != nil {
				return err
			}
			st, err := loadNode()
			if err != nil {
				return err
			}
			g, ok := st.SmartGroup(args[0])
			if !ok {
				return fmt.Errorf("unknown smart tunnel %q", args[0])
			}
			var members []string
			if len(args) == 2 {
				members = splitList(args[1])
			}
			if !cmd.Flags().Changed("pin") {
				pin = g.Pinned
			}
			ch, err := manage.SmartOrder(args[0], members, pin)
			if err != nil {
				return err
			}
			printChange(ch)
			if st, err := loadNode(); err == nil {
				if g, ok := st.SmartGroup(args[0]); ok {
					printSmart(*g)
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&pin, "pin", "", "keep it on this member while it works (\"\" = choose by order)")
	return cmd
}

func smartShowCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "show <name>",
		Short: "Show a smart tunnel: members, settings and why it moved",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := loadNode()
			if err != nil {
				return err
			}
			for _, g := range st.SmartGroups() {
				if g.Name != args[0] {
					continue
				}
				printSmart(g)
				printSmartDetail(g)
				return nil
			}
			return fmt.Errorf("unknown smart tunnel %q", args[0])
		},
	}
}

func printSmartDetail(g config.Smart) {
	set := manage.SmartSettingsOf(g)
	sense := set.Sense
	if sense == "" {
		sense = config.SenseNormal
	}
	every := "every " + g.TestEveryOf().String()
	if g.TestEveryOf() == 0 {
		every = "off"
	}
	fmt.Printf("    profile %s, %d reserve(s), sensitivity %s, back after %v, reserve tests %s (cap %d MB a day)\n",
		set.Profile, set.Reserves, sense, g.BackAfterOf(), every, g.TestBytesOf()>>20)
	if g.Manual {
		fmt.Printf("    order set by hand: tests only suggest\n")
	}
	if g.Stick {
		fmt.Printf("    stays on the pinned member even while it doesn't answer\n")
	}
	if g.DupOf() {
		fmt.Printf("    small UDP packets (games, calls) go over a reserve too\n")
	}
	s := smart.Load()[g.Name]
	if s == nil {
		return
	}
	if s.Down != 0 {
		warn("no member answers since %s", time.Unix(s.Down, 0).Format("15:04:05"))
	}
	if m, why := smart.SuggestOf(s.Suggest); m != "" {
		info("suggested: %s first (%s); take it with: %s smart order %s %s", m, why, "neotunnel", g.Name, m+",...")
	}
	now := time.Now().Unix()
	for t, until := range s.Banned {
		if until > now {
			fmt.Printf("    %s is kept out until %s (it stopped working)\n", t, time.Unix(until, 0).Format("15:04"))
		}
	}
	if len(s.Switches) > 0 {
		fmt.Println("    moves, latest first:")
		for i := len(s.Switches) - 1; i >= 0 && i >= len(s.Switches)-10; i-- {
			w := s.Switches[i]
			fmt.Printf("      %s  %s → %s  [%s] %s\n", time.Unix(w.At, 0).Format("01-02 15:04:05"), w.From, w.To, w.Kind, w.Reason)
		}
	}
}

func smartSetCmd() *cobra.Command {
	var set manage.SmartSettings
	var deny, allow string
	var auto bool
	cmd := &cobra.Command{
		Use:   "set <name>",
		Short: "Change a smart tunnel's profile, reserves, sensitivity and tests",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireRoot(); err != nil {
				return err
			}
			st, err := loadNode()
			if err != nil {
				return err
			}
			g, ok := st.SmartGroup(args[0])
			if !ok {
				return fmt.Errorf("unknown smart tunnel %q (change it on the server that made it)", args[0])
			}
			cur := manage.SmartSettingsOf(*g)
			f := cmd.Flags()
			keep := func(name string, apply func()) {
				if !f.Changed(name) {
					apply()
				}
			}
			keep("label", func() { set.Label = cur.Label })
			keep("profile", func() { set.Profile = cur.Profile })
			keep("reserves", func() { set.Reserves = cur.Reserves })
			keep("sense", func() { set.Sense = cur.Sense })
			keep("back-after", func() { set.BackAfter = cur.BackAfter })
			keep("stick", func() { set.Stick = cur.Stick })
			keep("test-every", func() { set.TestEvery = cur.TestEvery })
			keep("test-mb", func() { set.TestMB = cur.TestMB })
			keep("dup", func() { set.Dup = cur.Dup })
			if set.Dup == "auto" {
				set.Dup = ""
			}
			set.Allow, set.Deny = cur.Allow, cur.Deny
			if f.Changed("allow") {
				set.Allow = splitList(allow)
			}
			if f.Changed("deny") {
				set.Deny = splitList(deny)
			}
			set.Manual = cur.Manual && !auto
			ch, err := manage.SetSmart(args[0], set)
			if err != nil {
				return err
			}
			printChange(ch)
			if st, err := loadNode(); err == nil {
				if g, ok := st.SmartGroup(args[0]); ok {
					printSmart(*g)
					printSmartDetail(*g)
				}
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&set.Label, "label", "", "display name")
	f.StringVar(&set.Profile, "profile", "", "balanced, speed or gaming")
	f.IntVar(&set.Reserves, "reserves", 0, fmt.Sprintf("reserves kept ready (1-%d)", config.MaxReserves))
	f.StringVar(&set.Sense, "sense", "", "how soon a silent member is given up: fast (~1 s), normal (~3 s) or careful (~10 s)")
	f.IntVar(&set.BackAfter, "back-after", 0, "seconds the preferred member must answer before the group goes back to it (0 = 60)")
	f.BoolVar(&set.Stick, "stick", false, "stay on the pinned member even while it doesn't answer")
	f.IntVar(&set.TestEvery, "test-every", 0, "hours between light speed tests of the reserves (0 = 6, -1 = never)")
	f.IntVar(&set.TestMB, "test-mb", 0, "most MB the tests may use in a day (0 = 200)")
	f.StringVar(&allow, "allow", "", "only these protocols (empty = the defaults)")
	f.StringVar(&deny, "deny", "", "never these protocols")
	f.BoolVar(&auto, "auto", false, "hand the order back to the tests (after smart order)")
	f.StringVar(&set.Dup, "dup", "", "send small UDP packets (games, calls) over a reserve too: on, off or auto (on for gaming)")
	return cmd
}
