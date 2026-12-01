package bench

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"time"

	"neotunnel/internal/config"
	"neotunnel/internal/engine"
	"neotunnel/internal/probe"
)

// whyNoReplies turns "no replies through the tunnel" into its cause, as far
// as both servers can tell: the tunnel missing or down on one of them, or
// both up and the path dropping the tunnel's packets while the servers
// reach each other directly. It returns err itself when nothing more is
// known.
func (r *Runner) whyNoReplies(ctx context.Context, name string, err error) error {
	t, ok := r.State.Tunnel(name)
	if !ok || t.IsStream() {
		return err
	}
	ifname := engine.Ifname(name)
	switch ls := engine.TunnelState(name); {
	case !ls.Exists:
		return fmt.Errorf("tunnel %s doesn't run on this server (no %s interface): it failed to start here; see its errors in the panel or run neotunnel doctor", name, ifname)
	case !ls.Up:
		return fmt.Errorf("tunnel %s is down on this server (%s)", name, ifname)
	}
	if r.client != nil {
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		st, serr := r.client.Status(cctx)
		cancel()
		if serr == nil {
			var found bool
			for _, ts := range st.Tunnels {
				if ts.Name != name {
					continue
				}
				found = true
				if !ts.Up {
					why := ""
					if ts.Error != "" {
						why = ": " + ts.Error
					}
					return fmt.Errorf("tunnel %s is down on %s%s", name, r.Peer.Name, why)
				}
			}
			if !found {
				return fmt.Errorf("tunnel %s doesn't run on %s yet: the change hasn't reached it (wait a minute, or check that server's connection in the panel)", name, r.Peer.Name)
			}
		}
	}
	// Up at both ends: does the far server answer outside the tunnel?
	if a := r.Peer.Address; a != "" {
		direct := net.JoinHostPort(a, strconv.Itoa(probe.DefaultPort))
		if l, derr := probe.Latency(ctx, direct, r.token, 3, 50*time.Millisecond, 64); derr == nil && l.Received > 0 {
			return fmt.Errorf("tunnel %s is up on both servers and they reach each other directly, but nothing passes inside it: the path drops %s; run it on a UDP port, or pick WireGuard or NeoObfs", name, carried(*t))
		}
		return fmt.Errorf("%w; %s doesn't answer on its public address %s either (a firewall in front of it?)", err, r.Peer.Name, a)
	}
	return err
}

// carried names what the path sees of a tunnel's packets.
func carried(t config.Tunnel) string {
	if t.Port != 0 {
		return "its UDP port " + strconv.Itoa(int(t.Port))
	}
	switch t.Kind {
	case config.KindSIT:
		return "6to4 (IP protocol 41)"
	case config.KindIPIP, config.KindIPIP6:
		return "IPIP (IP protocol 4)"
	case config.KindGRE, config.KindGRETAP, config.KindIP6GRE, config.KindIP6GRETAP, config.KindEoIP:
		return "GRE (IP protocol 47)"
	case config.KindL2TPv3:
		return "L2TPv3 (IP protocol 115)"
	}
	return "its packets"
}
