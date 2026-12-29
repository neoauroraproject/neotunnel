package manage

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"neotunnel/internal/agent"
	"neotunnel/internal/config"
	"neotunnel/internal/engine"
	"neotunnel/internal/identity"
	"neotunnel/internal/scout"
)

// Scout runs the connectivity tester from this server to another: a server
// added here, or any address. For a paired server it asks the agent there
// to run the responder. When the agent can't (it is unreachable, which can
// happen in the very situation the tester is for, it is an older version,
// or the server isn't ours at all), it hands out one command that installs
// and starts the standalone tester there, and goes on by itself as soon as
// that answers.

// scoutInstallURL installs neoscout, and runs it with the arguments given.
const scoutInstallURL = "https://raw.githubusercontent.com/neoauroraproject/neoscout/main/install.sh"

// scoutManualFor is how long a responder started by hand listens, and how
// long the run waits for it.
const scoutManualFor = 15 * time.Minute

// ScoutTarget is where a run goes: a server's name here, or an IP.
type ScoutTarget struct {
	Name    string // "" when it is a bare address
	Address string
}

// ScoutHooks follow a run that takes minutes and may need the operator.
type ScoutHooks struct {
	// Phase tells what the run is doing now: "agent", "waiting", "testing".
	Phase func(string)
	// Manual gets the command to run on the far server.
	Manual func(command string)
	// Go, when it fires, starts the test without waiting for the far
	// server to answer: on a path that lets nothing back it never will.
	Go <-chan struct{}
}

// ScoutCommand is the one line that installs the tester on a server and
// starts its responder. It brings curl along when the server has none (a
// minimal Ubuntu 26.04 has neither curl nor wget).
func ScoutCommand(code string) string {
	return "sudo bash -c 'set -o pipefail; command -v curl >/dev/null || { apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq curl ca-certificates; }; " +
		"curl -fsSL " + scoutInstallURL + " | sh -s -- post --code " + code + "'"
}

// scoutCode is what `scout post` needs to run the responder for a run.
type scoutCode struct {
	Run     string `json:"r"`
	Key     string `json:"k"`
	PeerIP  string `json:"p"` // the initiator's public IP
	Seconds int    `json:"s"`
}

// encodeCode packs a manual-responder code.
func encodeCode(c scoutCode) string {
	b, _ := json.Marshal(c)
	return "SC2." + base64.RawURLEncoding.EncodeToString(b)
}

// DecodeScoutCode unpacks a `scout post` code into its run, key, initiator
// IP and duration.
func DecodeScoutCode(s string) (run scout.RunID, key scout.Key, peerIP string, seconds int, err error) {
	var c scoutCode
	raw, ok := strings.CutPrefix(s, "SC2.")
	if !ok {
		return run, key, "", 0, errors.New("this code is not from this version of the tester; update both servers")
	}
	b, e := base64.RawURLEncoding.DecodeString(raw)
	if e != nil {
		return run, key, "", 0, errors.New("bad scout code")
	}
	if e := json.Unmarshal(b, &c); e != nil {
		return run, key, "", 0, errors.New("bad scout code")
	}
	if run, err = scout.ParseRunID(c.Run); err != nil {
		return
	}
	if key, err = scout.ParseKey(c.Key); err != nil {
		return
	}
	return run, key, c.PeerIP, c.Seconds, nil
}

// scoutTarget resolves what the operator picked: a server's name, or an IP
// (which is that server when one has it).
func scoutTarget(st *config.State, target string) (ScoutTarget, *config.Peer, error) {
	target = strings.TrimSpace(target)
	p, ok := st.Peer(target)
	if !ok {
		for i := range st.Peers {
			if st.Peers[i].Address == target {
				p, ok = &st.Peers[i], true
				break
			}
		}
	}
	if ok {
		if p.Address == "" {
			return ScoutTarget{}, nil, fmt.Errorf("%s has no known address", p.Name)
		}
		return ScoutTarget{Name: p.Name, Address: p.Address}, p, nil
	}
	a, err := netip.ParseAddr(target)
	if err != nil {
		return ScoutTarget{}, nil, fmt.Errorf("%q is neither a server here nor an IP address", target)
	}
	if a = a.Unmap(); a.IsUnspecified() || a.IsLoopback() || a.IsMulticast() || a.Zone() != "" {
		return ScoutTarget{}, nil, fmt.Errorf("%s is not another server's address", a)
	}
	return ScoutTarget{Address: a.String()}, nil, nil
}

// scoutSource is the address the far server sees this one come from: the
// source of the route to it, unless that is private (a cloud server behind
// 1:1 NAT), when it is the public address set for this server.
func scoutSource(st *config.State, to netip.Addr) (string, error) {
	src, err := engine.RouteSource(to)
	if err == nil && !src.IsPrivate() {
		return src.String(), nil
	}
	if a, e := netip.ParseAddr(st.Address); e == nil && a.Is4() == to.Is4() {
		return a.String(), nil
	}
	if err == nil {
		return src.String(), nil
	}
	return "", errors.New("this server has no public address set; run: neotunnel node --address <ip>")
}

// Scout tests methods (all, or opts.Only) from this server to target.
func Scout(ctx context.Context, id *identity.Identity, target string, opts scout.RunOptions, h ScoutHooks) (scout.RunResult, error) {
	phase := func(s string) {
		if h.Phase != nil {
			h.Phase(s)
		}
	}
	st, err := Node()
	if err != nil {
		return scout.RunResult{}, err
	}
	t, p, err := scoutTarget(st, target)
	if err != nil {
		return scout.RunResult{}, err
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", t.Address)
	if err != nil || len(ips) == 0 {
		return scout.RunResult{}, fmt.Errorf("could not resolve %s: %v", t.Address, err)
	}
	to := ips[0].Unmap()
	ourIP, err := scoutSource(st, to)
	if err != nil {
		return scout.RunResult{}, err
	}
	run, key := scout.NewRunID(), scout.NewKey()
	finish := func(report func() (scout.Report, error)) (scout.RunResult, error) {
		phase("testing")
		res := scout.Run(ctx, to.String(), run, key, opts, report)
		res.Peer = t.Name
		if ctx.Err() != nil {
			return scout.RunResult{}, ctx.Err()
		}
		return res, nil
	}

	if p != nil && p.Paired() {
		phase("agent")
		c, err := agent.ToPeerFor(id, *p, 10*time.Second)
		if err == nil {
			var rep scout.Report
			rep, err = c.ScoutStart(ctx, run, key, ourIP, 180)
			if err == nil && rep.Proto != scout.Version {
				sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				c.ScoutStop(sctx)
				cancel()
				return scout.RunResult{}, fmt.Errorf("the tester on %s is another version; update NeoTunnel on both servers", p.Name)
			}
			if err != nil && strings.Contains(err.Error(), "is another version") {
				return scout.RunResult{}, err
			}
		}
		if err == nil {
			defer func() {
				sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				c.ScoutStop(sctx)
			}()
			return finish(func() (scout.Report, error) {
				rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
				return c.ScoutReport(rctx)
			})
		}
		if ctx.Err() != nil {
			return scout.RunResult{}, ctx.Err()
		}
	}

	if h.Manual == nil {
		return scout.RunResult{}, fmt.Errorf("the agent on %s did not answer", t.Address)
	}
	h.Manual(ScoutCommand(encodeCode(scoutCode{Run: run.String(), Key: key.String(), PeerIP: ourIP, Seconds: int(scoutManualFor.Seconds())})))
	phase("waiting")
	wctx, cancel := context.WithTimeout(ctx, scoutManualFor)
	defer cancel()
	up := make(chan bool, 1)
	go func() { up <- scout.Wait(wctx, to.String(), run, key) }()
	select {
	case ok := <-up:
		if ctx.Err() != nil {
			return scout.RunResult{}, ctx.Err()
		}
		if !ok {
			return scout.RunResult{}, fmt.Errorf("the command was not run on %s in time, or nothing gets back from it", t.Address)
		}
	case <-h.Go:
		cancel()
		<-up
	}
	return finish(nil)
}

// RunResponder runs the responder on this server for a manual run started
// with a code from Scout; it answers until the duration ends.
func RunResponder(run scout.RunID, key scout.Key, peerIP string, seconds int) (*scout.Post, error) {
	ip, err := netip.ParseAddr(peerIP)
	if err != nil {
		return nil, fmt.Errorf("bad initiator IP %q", peerIP)
	}
	return scout.StartPost(scout.PostConfig{Run: run, Key: key, Peer: ip.Unmap(), Duration: time.Duration(seconds) * time.Second})
}

// Neoscout is the standalone tester (github.com/neoauroraproject/neoscout)
// when it is installed beside NeoTunnel: its version, and the last run made
// with it, which the panel shows like one of its own.
type Neoscout struct {
	Version string           `json:"version"`
	Last    *scout.RunResult `json:"last,omitempty"`
}

var (
	neoscoutBin  = "/usr/local/bin/neoscout"
	neoscoutLast = "/var/lib/neoscout/last.json"

	neoscoutMu   sync.Mutex
	neoscoutMod  time.Time
	neoscoutSeen string
)

// FindNeoscout reports the standalone tester on this server, or nil.
func FindNeoscout() *Neoscout {
	fi, err := os.Stat(neoscoutBin)
	if err != nil || !fi.Mode().IsRegular() {
		return nil
	}
	neoscoutMu.Lock()
	defer neoscoutMu.Unlock()
	if !fi.ModTime().Equal(neoscoutMod) { // ask a new binary once, not at every poll
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		out, _ := exec.CommandContext(ctx, neoscoutBin, "version").Output()
		neoscoutMod, neoscoutSeen = fi.ModTime(), ""
		if f := strings.Fields(string(out)); len(f) == 2 && f[0] == filepath.Base(neoscoutBin) {
			neoscoutSeen = f[1]
		}
	}
	n := &Neoscout{Version: neoscoutSeen}
	if fi, err := os.Stat(neoscoutLast); err == nil && fi.Size() < 256<<10 {
		if b, err := os.ReadFile(neoscoutLast); err == nil {
			var r scout.RunResult
			if json.Unmarshal(b, &r) == nil && len(r.Methods) > 0 {
				n.Last = &r
			}
		}
	}
	return n
}
