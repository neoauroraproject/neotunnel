package cli

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"neotunnel/internal/config"
	"neotunnel/internal/fleet"
	"neotunnel/internal/identity"
	"neotunnel/internal/manage"
)

func nodeCmd() *cobra.Command {
	var name, address, label string
	cmd := &cobra.Command{
		Use:   "node",
		Short: "Show or set this node's name and public address",
		RunE: func(cmd *cobra.Command, args []string) error {
			if name != "" || address != "" {
				ch, err := manage.SetNode(name, address)
				if err != nil {
					return err
				}
				printChange(ch)
			}
			if cmd.Flags().Changed("label") {
				if err := manage.SetSelfLabel(label); err != nil {
					return err
				}
			}
			st, err := loadNode()
			if err != nil {
				return err
			}
			id, err := identity.LoadOrCreate()
			if err != nil {
				return err
			}
			title("This node")
			if st.Label != "" {
				fmt.Printf("  label    %s\n", bold(st.Label))
			}
			fmt.Printf("  name     %s\n  address  %s\n  key      %s\n", bold(st.Self), st.Address, dim(identity.Fingerprint(id.PublicString())))
			for _, m := range st.Masters() {
				state := green("paired")
				if m.EnrollToken != "" {
					state = yellow("waiting to reach master")
				}
				fmt.Printf("  master   %s (%s) %s, revision %d\n", bold(m.Master.Name), m.Master.Address, state, m.Revision)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "node name (its ID; can't change while it has tunnels)")
	cmd.Flags().StringVar(&label, "label", "", "display name, in any language (an empty one clears it)")
	cmd.Flags().StringVar(&address, "address", "", "public IP other servers reach this node at")
	return cmd
}

func peerCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "peer", Short: "Manage the servers this node controls"}
	cmd.AddCommand(peerAddCmd(), peerListCmd(), peerRenameCmd(), peerCountryCmd(), peerAddressCmd(), peerRemoveCmd(), peerConnectCmd(), peerSyncCmd(), peerUpgradeCmd())
	return cmd
}

func peerAddCmd() *cobra.Command {
	var address string
	cmd := &cobra.Command{
		Use:   "add <name> --address <ip>",
		Short: "Add a peer and print its setup command",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := loadNode(); err != nil {
				return err
			}
			if err := manage.AddPeer(args[0], address); err != nil {
				return err
			}
			success("peer %s added", args[0])
			return showSetup(args[0])
		},
	}
	cmd.Flags().StringVar(&address, "address", "", "peer's public IP (required)")
	cmd.MarkFlagRequired("address")
	return cmd
}

func peerListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List peers and whether they are in sync",
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := loadNode()
			if err != nil {
				return err
			}
			printPeers(st)
			return nil
		},
	}
}

func printPeers(st *config.State) {
	title("Peers")
	if len(st.Peers) == 0 {
		info("none yet — add one with: neotunnel peer add <name> --address <ip>")
		return
	}
	for _, p := range st.Peers {
		state := yellow("not paired")
		if p.Paired() {
			if p.AppliedRevision == st.Revision {
				state = green("in sync")
			} else {
				state = yellow(fmt.Sprintf("behind (rev %d of %d)", p.AppliedRevision, st.Revision))
			}
		}
		seen := ""
		if !p.LastSeen.IsZero() {
			seen = dim(" seen " + p.LastSeen.Local().Format("2006-01-02 15:04"))
		}
		label := ""
		if p.Label != "" {
			label = " " + p.Label
		}
		fmt.Printf("  %-16s %-16s %s %s%s%s\n", bold(p.Name), p.Address, state, dim(p.Version), seen, label)
	}
}

func peerRenameCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "rename <name> [display name]",
		Short: "Set a peer's display name (its name stays its ID; no display name clears it)",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			label := strings.Join(args[1:], " ")
			if err := manage.SetPeerLabel(args[0], label); err != nil {
				return err
			}
			success("%s now shows as %s", args[0], shown(strings.TrimSpace(label), args[0]))
			return nil
		},
	}
}

func peerCountryCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "country <name|self> <CC|auto>",
		Short: "Set the country (flag) shown for a server; auto goes back to the one it detects",
		Example: `  neotunnel peer country germany DE
  neotunnel peer country germany auto
  neotunnel peer country self IR`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if name == "self" {
				name = ""
			}
			if err := manage.SetCountry(name, args[1]); err != nil {
				return err
			}
			success("country of %s set to %s", args[0], args[1])
			return nil
		},
	}
}

func peerAddressCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "address <name> <ip>",
		Short: "Set a destination server's new public IP; its tunnels move to it here and there",
		Long: "A destination server on v1.0 or later tells this server its new IP by itself (a new IP\n" +
			"from its provider, or a backup restored on a new server). Use this for one that can't.",
		Example: `  neotunnel peer address germany 203.0.113.7`,
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			moved, ch, err := manage.MovePeerAddress(args[0], args[1])
			if err != nil {
				return err
			}
			success("%s is at %s now; %d tunnel(s) moved", args[0], args[1], len(moved))
			printChange(ch)
			return nil
		},
	}
}

func peerRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "remove <name>",
		Short: "Forget a peer (its tunnels here are removed too)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ch, err := manage.RemovePeer(args[0])
			if err != nil {
				return err
			}
			printChange(ch)
			success("peer %s removed", args[0])
			return nil
		},
	}
}

func peerConnectCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "connect <name>",
		Short: "Print the command that brings a peer to this node's configuration",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return showSetup(args[0])
		},
	}
}

func peerSyncCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "sync [name...]",
		Short: "Push the current configuration to peers (all by default)",
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := loadNode()
			if err != nil {
				return err
			}
			if len(args) == 0 {
				for _, p := range st.Peers {
					args = append(args, p.Name)
				}
			}
			printChange(manage.Change{Peers: manage.Sync(st, args)})
			return nil
		},
	}
}

func peerUpgradeCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "upgrade [name...]",
		Short: "Install this node's neotunnel version on peers (all by default)",
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := loadNode()
			if err != nil {
				return err
			}
			id, err := identity.LoadOrCreate()
			if err != nil {
				return err
			}
			if len(args) == 0 {
				for _, p := range st.Peers {
					if p.Paired() {
						args = append(args, p.Name)
					}
				}
			}
			for _, p := range args {
				ctx, cancel := ctxTimeout(2 * time.Minute)
				v, err := fleet.Upgrade(ctx, id, st, p)
				cancel()
				if err != nil {
					bad("%s: %v", p, err)
					continue
				}
				success("%s now runs %s", p, v)
			}
			return nil
		},
	}
}
