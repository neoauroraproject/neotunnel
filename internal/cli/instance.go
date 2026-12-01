package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"neotunnel/internal/config"
	"neotunnel/internal/instance"
)

// instanceCmd shows the instance's names and sets a named one up (the
// installer runs "instance init" before anything else).
func instanceCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "instance",
		Short: "Show this NeoTunnel instance's names (state, unit, interfaces, tables, rules, ports)",
		Long: "NeoTunnel can run more than once on a server: the default instance and\n" +
			"named ones (--instance NAME, or NEOTUNNEL_INSTANCE=NAME), each with its own\n" +
			"state, service, interfaces, nftables tables, routing rules and ports, so\n" +
			"none ever touches another's. Without a subcommand: show this one's names.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return showInstance(instance.Current(), false) },
	}
	var asJSON bool
	show := &cobra.Command{
		Use:   "show",
		Short: "Show this instance's names",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, args []string) error { return showInstance(instance.Current(), asJSON) },
	}
	show.Flags().BoolVar(&asJSON, "json", false, "print JSON")

	var prefix string
	var panelPort int
	preflight := &cobra.Command{
		Use:   "preflight",
		Short: "Check that this named instance can be installed here without touching anything else",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			in, mine, err := candidate(prefix, panelPort)
			if err != nil {
				return err
			}
			return reportPreflight(in, panelPort, mine)
		},
	}
	preflight.Flags().StringVar(&prefix, "ifprefix", "", "interface prefix (default nf- for neofast)")
	preflight.Flags().IntVar(&panelPort, "panel-port", 0, "the panel port it would use")

	var initPrefix string
	var initPort int
	initCmd := &cobra.Command{
		Use:   "init",
		Short: "Record this named instance's identity after a clean preflight (the installer runs it)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireRoot(); err != nil {
				return err
			}
			in, mine, err := candidate(initPrefix, initPort)
			if err != nil {
				return err
			}
			if err := reportPreflight(in, initPort, mine); err != nil {
				return err
			}
			if err := in.Save(config.Dir); err != nil {
				return err
			}
			success("instance %s recorded in %s (interfaces %s*, unit %s)", in.Name, config.Dir, in.IfPrefix, in.Unit)
			return nil
		},
	}
	initCmd.Flags().StringVar(&initPrefix, "ifprefix", "", "interface prefix (default nf- for neofast)")
	initCmd.Flags().IntVar(&initPort, "panel-port", 0, "the panel port it will use")

	cmd.AddCommand(show, preflight, initCmd)
	return cmd
}

// candidate is the named instance with prefix (when given), and whether it
// is installed already.
func candidate(prefix string, panelPort int) (*instance.Instance, bool, error) {
	cur := instance.Current()
	if !cur.Named() {
		return nil, false, fmt.Errorf("give the instance: --instance NAME (the default instance needs no setup)")
	}
	id, err := instance.ReadIdentity(config.Dir)
	if err != nil {
		return nil, false, err
	}
	if id != nil {
		if prefix != "" && prefix != id.IfPrefix {
			return nil, true, fmt.Errorf("instance %s already uses interface prefix %s; it can't change while installed", cur.Name, id.IfPrefix)
		}
		return cur, true, nil
	}
	in, err := pickSlot(cur.Name, prefix, func(c *instance.Instance) []string { return instance.Preflight(c, panelPort, false) })
	return in, false, err
}

// pickSlot derives a not-yet-installed named instance. Its usual slot comes
// first; when that slot collides with something on this server (often a
// fixed port another program took), the first slot whose preflight is clean
// is used instead. Any slot works as well: "instance init" records it in
// instance.json and every later run reads it from there. When no slot is
// clean, the usual one is returned so its problems are what gets reported.
func pickSlot(name, prefix string, problems func(*instance.Instance) []string) (*instance.Instance, error) {
	in, err := instance.Derive(name, prefix, 0)
	if err != nil {
		return nil, err
	}
	if len(problems(in)) == 0 {
		return in, nil
	}
	for s := 1; s <= instance.MaxSlot; s++ {
		if s == in.Slot {
			continue
		}
		alt, err := instance.Derive(name, prefix, s)
		if err != nil {
			continue
		}
		if len(problems(alt)) == 0 {
			return alt, nil
		}
	}
	return in, nil
}

func reportPreflight(in *instance.Instance, panelPort int, mine bool) error {
	problems := instance.Preflight(in, panelPort, mine)
	if len(problems) == 0 {
		success("preflight: instance %s fits beside everything here (interfaces %s*, rules %d-%d, tables %s*)",
			in.Name, in.IfPrefix, in.PrioPublic, in.PrioReturn, in.NftPrefix)
		return nil
	}
	for _, p := range problems {
		bad("%s", p)
	}
	return fmt.Errorf("preflight failed: instance %s would collide with what is already here; nothing was changed", in.Name)
}

func showInstance(in *instance.Instance, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(in)
	}
	name := in.Name
	if name == "" {
		name = "(default)"
	}
	rows := [][2]string{
		{"instance", name},
		{"state", config.Dir},
		{"unit", in.Unit + ".service"},
		{"program", in.Binary},
		{"command", in.Command},
		{"interfaces", in.IfPrefix + "*, tests " + in.BenchPrefix + "*"},
		{"nft tables", strings.Join(in.Tables(), " ")},
		{"ip rules", fmt.Sprintf("%d, %d, %d, %d", in.PrioPublic, in.PrioOuter, in.PrioMain, in.PrioReturn)},
		{"fwmarks", fmt.Sprintf("0x%04x0000-0x%04xffff", in.MarkClass, in.MarkCheck)},
		{"ports", fmt.Sprintf("probe %d, relay %d, downloads %d, tests %d-%d, random %d-%d", in.ProbePort, in.RelayPort, in.FetchPort, in.BenchPort, in.BenchPort+5, in.PortMin, in.PortMax-1)},
		{"tunnel ports", fmt.Sprintf("WireGuard from %d, NeoObfs from %d, TCP from %d", in.WGPort, in.ObfsPort, in.TCPPort)},
		{"inner pool", in.Pool4},
	}
	for _, r := range rows {
		fmt.Printf("  %-13s %s\n", r[0], r[1])
	}
	return nil
}
