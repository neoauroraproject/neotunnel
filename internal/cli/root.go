// Package cli is the neotunnel command line and interactive menu.
package cli

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"

	"neotunnel/internal/config"
	"neotunnel/internal/fleet"
	"neotunnel/internal/instance"
	"neotunnel/internal/manage"
	"neotunnel/internal/version"
)

func Execute() {
	if err := instance.Err(); err != nil {
		bad("%v", err)
		os.Exit(2)
	}
	if err := cobraRoot().Execute(); err != nil {
		bad("%v", err)
		os.Exit(1)
	}
}

func cobraRoot() *cobra.Command {
	root := &cobra.Command{
		Use:           "neotunnel",
		Short:         "Kernel tunnels (6to4, IPIP, GRE, VXLAN, ...) between servers, managed from one place",
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return menu()
		},
	}
	// The instance was picked before anything ran (package instance reads
	// the command line itself); the flag is here for --help and parsing.
	root.PersistentFlags().String(instance.Flag, instance.Current().Name,
		"run as this NeoTunnel instance (also "+instance.Env+"); empty = the default instance")
	root.AddCommand(instanceCmd())
	root.AddCommand(
		versionCmd(), daemonCmd(), setupCmd(), installCmd(), updateCmd(), uninstallCmd(), nodeCmd(), panelCmd(),
		peerCmd(), masterCmd(), exitCmd(), tunnelCmd(), smartCmd(), forwardCmd(), poolCmd(), quickCmd(),
		applyCmd(), downCmd(), statusCmd(), trafficCmd(), testCmd(), benchCmd(), boostCmd(), mtuCmd(), doctorCmd(), guardCmd(),
		historyCmd(), rollbackCmd(), mtrCmd(), scoutCmd(), upgradeWatchCmd(),
	)
	return root
}

func versionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the version",
		Run:   func(*cobra.Command, []string) { fmt.Println(version.Version) },
	}
}

func loadNode() (*config.State, error) { return manage.Node() }

func ctxTimeout(d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), d)
}

// printChange reports a change: local problems, then each peer's outcome,
// with the command to run on any peer that couldn't be reached.
func printChange(ch manage.Change) {
	for _, e := range ch.Errors {
		warn("%s", e)
	}
	for _, p := range ch.Peers {
		if p.OK {
			success("%s updated (revision %d)", p.Peer, p.Revision)
			for _, w := range p.Warnings {
				warn("%s: %s", p.Peer, w)
			}
			continue
		}
		warn("%s is not reachable (%s)", p.Peer, p.Error)
		if p.Setup != nil {
			printSetup(p.Peer, *p.Setup)
		}
	}
	if c := ch.Cleanup; c != nil {
		warn("%s could not be told to remove this server's tunnels (%s)", c.Peer, c.Error)
		info("it will be told whenever it answers in the next %d days; to clean it up now, run on %s as root:", int(config.GoneKeep.Hours()/24), bold(c.Peer))
		fmt.Println()
		fmt.Println("  " + c.Command)
		fmt.Println()
	}
}

// printSetup shows the commands that bring a peer to the current state.
func printSetup(peer string, s fleet.Setup) {
	where := bold(peer) + " (" + s.Address + ")"
	if s.GitHub != "" {
		fmt.Println("  Run " + bold("one") + " of these on " + where + " as root:")
		fmt.Println()
		fmt.Println(accent("  1) ") + "install from GitHub and connect")
		fmt.Println()
		fmt.Println(s.GitHub)
		fmt.Println()
		fmt.Println(accent("  2) ") + "NeoTunnel already installed there? Only connect:")
	} else {
		fmt.Println("  " + where + " is connected; changes reach it automatically.")
		fmt.Println("  If it was offline, run this on it to apply everything at once:")
	}
	fmt.Println()
	fmt.Println(s.Apply)
	fmt.Println()
}

func showSetup(peer string) error {
	s, err := manage.Setup(peer)
	if err != nil {
		return err
	}
	printSetup(peer, s)
	return nil
}

func requireRoot() error {
	if os.Geteuid() != 0 {
		return fmt.Errorf("run as root (sudo %s ...)", instance.Current().Command)
	}
	return nil
}
