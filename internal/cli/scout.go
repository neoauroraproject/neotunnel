package cli

import (
	"bufio"
	"cmp"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"neotunnel/internal/identity"
	"neotunnel/internal/manage"
	"neotunnel/internal/scout"
)

func scoutCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "scout <server|ip>",
		Short: "Test which shapes of traffic still reach a server, each way — by real bytes, never by ping",
		Long: "Scout sends a paired server real traffic in every shape NeoTunnel knows —\n" +
			"noise, TLS (several names, split, or none), DNS/NTP/QUIC/STUN shaped UDP, and\n" +
			"the packets of its own tunnels (WireGuard, VXLAN, IPIP, GRE, 6to4, …) — and checks which\n" +
			"ones get through and in which direction. It is for a server that has turned\n" +
			"\"Iran access\": ping abroad is dead, yet some paths still carry bytes.\n\n" +
			"A paired server is asked over the agent channel to answer. When that channel\n" +
			"is down, or for a bare IP, it prints one command that installs and starts the\n" +
			"standalone tester there, and goes on once it answers.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			per, _ := cmd.Flags().GetDuration("per")
			size, _ := cmd.Flags().GetInt("size")
			only, _ := cmd.Flags().GetString("only")
			id, err := identity.LoadOrCreate()
			if err != nil {
				return err
			}
			opts := scout.RunOptions{PerMethod: per, FrameSize: size}
			for _, s := range strings.Split(only, ",") {
				if s = strings.TrimSpace(s); s != "" {
					opts.Only = append(opts.Only, s)
				}
			}
			ctx, cancel := ctxTimeout(20 * time.Minute)
			defer cancel()
			goOn := make(chan struct{}, 1)
			res, err := manage.Scout(ctx, id, args[0], opts, manage.ScoutHooks{
				Phase: func(p string) {
					switch p {
					case "agent":
						info("asking the agent on %s to answer…", args[0])
					case "testing":
						info("testing: real traffic in every shape…")
					}
				},
				Manual: func(c string) {
					info("Run this on the other server (it installs the tester and starts it):")
					fmt.Printf("\n  %s\n\n", c)
					info("The test starts by itself once it answers. Press Enter to start without waiting.")
					go func() {
						if _, err := bufio.NewReader(os.Stdin).ReadString('\n'); err == nil {
							goOn <- struct{}{}
						}
					}()
				},
				Go: goOn,
			})
			if err != nil {
				return err
			}
			printScout(res)
			return nil
		},
	}
	cmd.Flags().Duration("per", 2*time.Second, "how long each method transfers")
	cmd.Flags().Int("size", 1200, "bytes per frame")
	cmd.Flags().String("only", "", "comma-separated method names (default: all)")
	cmd.AddCommand(scoutPostCmd())
	return cmd
}

func scoutPostCmd() *cobra.Command {
	var code string
	cmd := &cobra.Command{
		Use:   "post",
		Short: "Run the tester's responder by hand (use the code scout printed)",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireRoot(); err != nil {
				return err
			}
			if code == "" {
				return fmt.Errorf("give the code scout printed: --code SC2.…")
			}
			run, key, peerIP, seconds, err := manage.DecodeScoutCode(code)
			if err != nil {
				return err
			}
			post, err := manage.RunResponder(run, key, peerIP, seconds)
			if err != nil {
				return err
			}
			defer post.Stop()
			title(fmt.Sprintf("Responder up for %ds; answering only %s", seconds, peerIP))
			stop := make(chan os.Signal, 1)
			signal.Notify(stop, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
			end := time.After(time.Duration(seconds) * time.Second)
			tick := time.NewTicker(2 * time.Second)
			defer tick.Stop()
			for {
				select {
				case <-post.Fetched():
					time.Sleep(time.Second)
					fmt.Println()
					printReport(post.Report())
					return nil
				case <-stop: // its firewall rules go with it
					return nil
				case <-end:
					fmt.Println()
					printReport(post.Report())
					return nil
				case <-tick.C:
					printReportLine(post.Report())
				}
			}
		},
	}
	cmd.Flags().StringVar(&code, "code", "", "the SC2.… code scout printed")
	return cmd
}

var gradeLabel = map[scout.Grade]string{
	scout.GradeNone:   "—  nothing",
	scout.GradeOneWay: "→  one way",
	scout.GradeCut:    "✕  cut",
	scout.GradeStable: "✓  stable",
	scout.GradeFast:   "✓✓ usable",
}

func printScout(res scout.RunResult) {
	title(fmt.Sprintf("Scout to %s (%s) — %.1fs", cmp.Or(res.Peer, res.PeerIP), res.PeerIP, res.Took))
	fmt.Printf("  %-16s %-34s %-7s %-7s %-11s %s\n", "method", "shape", "up", "down", "grade", "speed / arrived")
	for _, m := range res.Methods {
		up, down := tally(m.Up, m.UpCount), tally(m.Down, m.DownCount)
		speed := ""
		if m.Mbps > 0 {
			speed = fmt.Sprintf("%.1f Mbps", m.Mbps)
		}
		if m.Cat != scout.CatTCP && m.Down {
			speed = fmt.Sprintf("%d%%", m.Arrived())
		}
		if m.Alt != 0 {
			speed += fmt.Sprintf(" (on port %d)", m.Alt)
		}
		if m.Err != "" {
			speed = m.Err
		}
		grade := gradeLabel[m.Grade]
		if m.Skipped {
			grade = "?  port busy"
		} else if m.Lossy && m.Grade >= scout.GradeStable {
			grade = "~  lossy"
		}
		fmt.Printf("  %-16s %-34s %-7s %-7s %-11s %s\n", m.Name, m.Label, up, down, grade, speed)
	}
	fmt.Println()
	if !res.Tallied {
		info("the other server's own count could not be read: an upload that got no reply shows as nothing")
	}
	if res.Best != "" {
		success("best path that a tunnel can carry: %s", res.Best)
	} else {
		warn("no shape got through both ways with a tunnel to build")
	}
}

func tally(ok bool, n uint32) string {
	if !ok {
		return "·"
	}
	return fmt.Sprintf("%d", n)
}

func printReportLine(r scout.Report) {
	var live []string
	for _, m := range scout.Catalog {
		if s := r.Seen[m.Name]; s.Count > 0 {
			live = append(live, fmt.Sprintf("%s=%d", m.Name, s.Count))
		}
	}
	if len(live) == 0 {
		info("waiting… nothing has arrived yet")
		return
	}
	info("arrived: %s", strings.Join(live, " "))
}

func printReport(r scout.Report) {
	title("What arrived on this server")
	for _, m := range scout.Catalog {
		s := r.Seen[m.Name]
		if s.Count == 0 {
			continue
		}
		fmt.Printf("  %-16s %6d frames  %d bytes\n", m.Name, s.Count, s.Bytes)
	}
	if len(r.Busy) > 0 {
		warn("ports in use by other programs, not tested: %s", strings.Join(r.Busy, ", "))
	}
}
