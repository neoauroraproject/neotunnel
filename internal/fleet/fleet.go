// Package fleet is the master's view of its peers: pushing configuration,
// building setup keys for peers that can't be reached, and upgrades.
package fleet

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"neotunnel/internal/neoexit"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"neotunnel/internal/agent"
	"neotunnel/internal/config"
	"neotunnel/internal/engine"
	"neotunnel/internal/identity"
	"neotunnel/internal/instance"
	"neotunnel/internal/safe"
	"neotunnel/internal/setuplink"
	"neotunnel/internal/version"
)

const EnrollTTL = 24 * time.Hour

// Push sends the peer its current configuration. On success the peer's
// applied revision is recorded.
func Push(ctx context.Context, id *identity.Identity, st *config.State, peer string) (agent.ApplyResponse, error) {
	p, ok := st.Peer(peer)
	if !ok {
		return agent.ApplyResponse{}, fmt.Errorf("unknown peer %q", peer)
	}
	c, err := agent.ToPeer(id, *p)
	if err != nil {
		return agent.ApplyResponse{}, err
	}
	ts, fs := st.ForPeer(peer)
	// While a safe change waits for confirmation, the peer holds on to what
	// it ran before and puts it back unless the change is confirmed.
	hold, secs := safe.HoldFor(time.Now())
	resp, err := c.Apply(ctx, agent.ApplyRequest{Revision: st.Revision, Tunnels: ts, Forwards: fs, Smart: st.ForPeerSmart(peer), Hold: hold, HoldSeconds: secs, Master: agentAddress(st)})
	if err != nil {
		return resp, err
	}
	config.Update(func(s *config.State) error {
		if p, ok := s.Peer(peer); ok {
			p.AppliedRevision, p.LastSeen = resp.Revision, time.Now()
			if resp.Busy != nil || resp.BusyPorts != nil {
				p.Busy, p.BusyPorts = resp.Busy, resp.BusyPorts
			}
		}
		return nil
	})
	return resp, nil
}

// agentAddress is where peers reach this node's agent: its public address
// and agent port ("" while the address is unknown).
func agentAddress(st *config.State) string {
	a, err := netip.ParseAddr(st.Address)
	if err != nil {
		return ""
	}
	return net.JoinHostPort(a.Unmap().String(), strconv.Itoa(st.ListenAgentPort()))
}

// PushAll pushes to every peer, returning per-peer errors.
func PushAll(ctx context.Context, id *identity.Identity, st *config.State, peers []string) map[string]error {
	out := map[string]error{}
	for _, p := range peers {
		_, err := Push(ctx, id, st, p)
		out[p] = err
	}
	return out
}

// Setup is everything a peer needs to join or catch up.
type Setup struct {
	Peer    string `json:"peer"`
	Address string `json:"address"` // the peer's IP, for display
	Paired  bool   `json:"paired"`
	Key     string `json:"key"`   // signed setup key (NT1....)
	Apply   string `json:"apply"` // sudo neotunnel apply '<key>'
	// GitHub installs the public release, then applies (only while the
	// peer isn't paired).
	GitHub string `json:"github,omitempty"`
}

func randToken() string {
	b := make([]byte, 24)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// MakeSetup builds a signed setup key for peer carrying its full configuration.
// Unpaired peers also get a fresh enrollment token (valid EnrollTTL) and a
// one-liner that installs from GitHub and applies.
func MakeSetup(id *identity.Identity, peer string) (Setup, error) {
	var token string
	st, err := config.Update(func(s *config.State) error {
		p, ok := s.Peer(peer)
		if !ok {
			return fmt.Errorf("unknown peer %q", peer)
		}
		if !p.Paired() {
			if p.EnrollToken == "" || time.Now().After(p.EnrollExpires) {
				p.EnrollToken = randToken()
			}
			p.EnrollExpires = time.Now().Add(EnrollTTL)
			token = p.EnrollToken
		}
		return nil
	})
	if err != nil {
		return Setup{}, err
	}
	if st.Address == "" {
		return Setup{}, fmt.Errorf("this node's public address is unknown; set it with: neotunnel node --address <ip>")
	}
	ts, fs := st.ForPeer(peer)
	key, err := setuplink.Encode(id, setuplink.Payload{
		Issued:      time.Now().UTC(),
		Master:      config.MasterRef{Name: st.Self, Address: net.JoinHostPort(st.Address, strconv.Itoa(st.ListenAgentPort()))},
		Peer:        peer,
		EnrollToken: token,
		Revision:    st.Revision,
		Instance:    instance.Current().Name,
		Tunnels:     ts,
		Forwards:    fs,
	})
	if err != nil {
		return Setup{}, err
	}
	p, _ := st.Peer(peer)
	s := Setup{
		Peer: peer, Address: p.Address, Paired: p.Paired(), Key: key,
		Apply: fmt.Sprintf("sudo %s apply '%s'", instance.Current().Command, key),
	}
	if token != "" {
		// A named instance's peers install the same instance, beside any
		// default NeoTunnel there.
		inst := ""
		if in := instance.Current(); in.Named() {
			inst = "--instance " + in.Name + " "
		}
		s.GitHub = fmt.Sprintf("curl -fsSL %s | sudo bash -s -- %s--no-panel --no-menu && %s", version.InstallURL, inst, s.Apply)
	}
	return s, nil
}

// DetectAddress guesses this node's public address as the source the kernel
// would use to reach target (or a well-known address).
func DetectAddress(target string) string {
	a, err := netip.ParseAddr(target)
	if err != nil {
		a = netip.MustParseAddr("1.1.1.1")
	}
	src, err := engine.RouteSource(a)
	if err != nil {
		return ""
	}
	return src.String()
}

// Upgrade pushes this binary to a peer, then waits for the peer to restart
// on it and records the version it reports, so the panel stops offering the
// upgrade as soon as it took.
func Upgrade(ctx context.Context, id *identity.Identity, st *config.State, peer string) (string, error) {
	p, ok := st.Peer(peer)
	if !ok {
		return "", fmt.Errorf("unknown peer %q", peer)
	}
	c, err := agent.ToPeer(id, *p)
	if err != nil {
		return "", err
	}
	v, err := c.Upgrade(ctx)
	if err != nil {
		return "", err
	}
	time.Sleep(time.Second) // the peer exits half a second after answering
	for ctx.Err() == nil {
		if s, err := Refresh(ctx, id, st, peer); err == nil {
			return s.Version, nil
		}
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
	return v, fmt.Errorf("%s accepted %s but has not come back yet; it should within a minute", peer, v)
}

// Refresh asks a peer for its status and records its version and when it
// was last seen.
func Refresh(ctx context.Context, id *identity.Identity, st *config.State, peer string) (agent.Status, error) {
	p, ok := st.Peer(peer)
	if !ok {
		return agent.Status{}, fmt.Errorf("unknown peer %q", peer)
	}
	c, err := agent.ToPeer(id, *p)
	if err != nil {
		return agent.Status{}, err
	}
	// Long enough for the client to fall back from a dead route (a tunnel
	// that is up but carries nothing) to the next one.
	sctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	s, err := c.Status(sctx)
	if err != nil {
		return s, err
	}
	neoexit.SetPeer(peer, s.NeoExit, s.NeoExitState)
	behind := false
	cur, _ := config.Update(func(st *config.State) error {
		if p, ok := st.Peer(peer); ok {
			p.Version, p.Arch, p.LastSeen = s.Version, s.Arch, time.Now()
			if s.AgentPort != 0 {
				p.AgentPort = s.AgentPort // the peer's own port, from now on
			}
			// What the peer says it runs is the truth, also when a push
			// answered too late to be recorded.
			if s.Revision <= st.Revision {
				p.AppliedRevision = s.Revision
			}
			behind = s.Revision < st.Revision
			p.Busy, p.BusyPorts = s.Busy, s.BusyPorts
			p.Dropped = s.Dropped
			if s.Address6 != "" {
				p.Address6 = s.Address6
			}
			if s.AESNI != nil {
				p.AESNI = s.AESNI
			}
			p.ObfsAES = s.ObfsAES
			p.ObfsCarrier = s.ObfsCarrier
			if s.Country != "" {
				p.Country = s.Country
			}
			p.StreamTunnels = s.StreamTunnels
			p.StreamTests = s.StreamTests
			p.StreamFallback = s.StreamFallback
			p.SmartTunnels, p.ObfsFakeTCP = s.SmartTunnels, s.ObfsFakeTCP
			p.RolledBack = s.RolledBack
		}
		return nil
	})
	// A change that couldn't reach the peer when it was made (a filtered
	// moment, the peer restarting) is sent again here, every minute, until
	// the peer has it; nobody has to press "send again".
	if behind && cur != nil {
		pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if _, err := Push(pctx, id, cur, peer); err != nil {
			return s, fmt.Errorf("resync: %w", err)
		}
	}
	return s, nil
}

// RefreshAll refreshes every paired peer at once.
func RefreshAll(ctx context.Context, id *identity.Identity) {
	st, err := config.Load()
	if err != nil {
		return
	}
	var wg sync.WaitGroup
	for _, p := range st.Peers {
		if !p.Paired() {
			continue
		}
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			Refresh(ctx, id, st, name)
		}(p.Name)
	}
	wg.Wait()
}
