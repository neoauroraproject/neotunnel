package daemon

import (
	"context"
	"log"
	"time"

	"neotunnel/internal/manage"
)

// peerMoved takes a peer's new public IP (it told us): its tunnels move
// there, here and on every peer. The peer waits only for the check.
func peerMoved(peer, address string) error {
	if _, err := manage.PeerAddress(address); err != nil {
		return err
	}
	go func() {
		moved, ch, err := manage.MovePeerAddress(peer, address)
		switch {
		case err != nil:
			log.Printf("server %s is at %s now, but its tunnels didn't move: %v", peer, address, err)
		case len(moved) > 0 || len(ch.Peers) > 0:
			log.Printf("server %s is at %s now: moved tunnels %v", peer, address, moved)
			for _, p := range ch.Peers {
				if !p.OK {
					log.Printf("server %s's new IP: %s didn't take it (%s)", peer, p.Peer, p.Error)
				}
			}
		}
	}()
	return nil
}

// addressEvery is how often the daemon checks this server's public IP (see
// manage.AddressWatch): a new IP reaches the tunnels within about a
// minute, two checks.
const addressEvery = 30 * time.Second

// watchAddress moves this server's tunnels to its new public IP when the
// IP changes, and pushes them to its peers.
func watchAddress(ctx context.Context) {
	var w manage.AddressWatch
	t := time.NewTicker(addressEvery)
	defer t.Stop()
	for {
		to, moved, ch, err := w.Check()
		switch {
		case err != nil:
			log.Printf("public address: %v", err)
		case to != "":
			log.Printf("public address is now %s: moved tunnels %v (%d error(s) here)", to, moved, len(ch.Errors))
			for _, p := range ch.Peers {
				if !p.OK {
					log.Printf("public address: %s didn't take it (%s); run its setup command there", p.Peer, p.Error)
				}
			}
		}
		// A new IP, here or from a restored backup: the main servers move
		// the tunnels they set up here.
		manage.TellMasters(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
