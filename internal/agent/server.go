package agent

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"neotunnel/internal/neoexit"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"neotunnel/internal/config"
	"neotunnel/internal/engine"
	"neotunnel/internal/identity"
	"neotunnel/internal/instance"
	"neotunnel/internal/mtr"
	"neotunnel/internal/probe"
	"neotunnel/internal/safe"
	"neotunnel/internal/sysinfo"
	"neotunnel/internal/traffic"
	"neotunnel/internal/upgrade"
	"neotunnel/internal/version"
)

type Server struct {
	ID      *identity.Identity
	Probe   *probe.Server
	Started time.Time
	// Applied is called after a master pushed new state (the daemon re-runs
	// its reconcile loop).
	Applied func()
	// PeerMoved is called when a peer says its public IP is now address
	// (nil = not taken).
	PeerMoved func(peer, address string) error
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	// Called by peers on their master.
	mux.HandleFunc("POST /v1/register", s.register)
	mux.HandleFunc("GET /dl/{token}", s.download)
	mux.HandleFunc("POST /v1/peer/address", s.fromPeer(s.peerAddress))
	// Called by our master.
	mux.HandleFunc("GET /v1/status", s.fromMaster(s.status))
	mux.HandleFunc("POST /v1/apply", s.fromMaster(s.apply))
	mux.HandleFunc("POST /v1/probe", s.fromMaster(s.openProbe))
	mux.HandleFunc("POST /v1/bench/up", s.fromMaster(s.benchUp))
	mux.HandleFunc("POST /v1/bench/down", s.fromMaster(s.benchDown))
	mux.HandleFunc("POST /v1/upgrade", s.fromMaster(s.upgrade))
	mux.HandleFunc("POST /v1/traffic/exclude", s.fromMaster(s.excludeTraffic))
	mux.HandleFunc("POST /v1/restart", s.fromMaster(s.restart))
	mux.HandleFunc("POST /v1/mtr", s.fromMaster(s.mtr))
	mux.HandleFunc("POST /v1/safe/confirm", s.fromMaster(s.safeConfirm))
	mux.HandleFunc("POST /v1/leave", s.fromMaster(s.leave))
	mux.HandleFunc("POST /v1/restore", s.fromMaster(s.restore))
	mux.HandleFunc("POST /v1/neoexit/call", s.fromMaster(s.neoexitCall))
	mux.HandleFunc("POST /v1/neoexit/fetch", s.fromMaster(s.neoexitFetch))
	mux.HandleFunc("GET /v1/neoexit/cache/{version}/{name}", s.fromMaster(s.neoexitGet))
	mux.HandleFunc("PUT /v1/neoexit/cache/{version}/{name}", s.fromMaster(s.neoexitPut))
	mux.HandleFunc("POST /v1/neoexit/install", s.fromMaster(s.neoexitInstall))
	mux.HandleFunc("POST /v1/neoexit/uninstall", s.fromMaster(s.neoexitUninstall))
	mux.HandleFunc("POST /v1/scout/start", s.fromMaster(s.scoutStart))
	mux.HandleFunc("GET /v1/scout/report", s.fromMaster(s.scoutReport))
	mux.HandleFunc("POST /v1/scout/stop", s.fromMaster(s.scoutStop))
	return mux
}

// ListenAndServe serves the agent API on addr; see Serve.
func (s *Server) ListenAndServe(addr string) error {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	return s.Serve(l)
}

// Serve serves the agent API over TLS on l, veiled or as it is (see veil.go).
func (s *Server) Serve(l net.Listener) error {
	tc, err := s.ID.Server()
	if err != nil {
		l.Close()
		return err
	}
	srv := &http.Server{
		Handler:           s.Handler(),
		TLSConfig:         tc,
		ReadHeaderTimeout: 10 * time.Second,
		// Nodes before v0.8.15 leave a connection open after every call.
		IdleTimeout: 2 * time.Minute,
		ErrorLog:    log.New(io.Discard, "", 0), // scanners hitting the port are noise
	}
	return srv.ServeTLS(veilListener{l, s.ID.PublicString()}, "", "")
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

func readJSON(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(v)
}

type masterKey struct{}

// master is the public key of the master a request comes from.
func master(r *http.Request) string { k, _ := r.Context().Value(masterKey{}).(string); return k }

// fromMaster allows a request only if the client holds the key of one of
// our masters, and tells the handler which (see master).
func (s *Server) fromMaster(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key, err := identity.PeerKey(r.TLS.PeerCertificates)
		if err != nil {
			fail(w, http.StatusUnauthorized, err)
			return
		}
		st, err := config.Load()
		if err != nil {
			fail(w, http.StatusInternalServerError, err)
			return
		}
		ok := false
		for _, m := range st.Masters() {
			ok = ok || subtle.ConstantTimeCompare([]byte(m.Master.PublicKey), []byte(key)) == 1
		}
		if !ok {
			fail(w, http.StatusForbidden, errors.New("not my master"))
			return
		}
		noteContact(st, key)
		// This version reaches its main server: an upgrade to it holds.
		upgrade.Confirm()
		h(w, r.WithContext(context.WithValue(r.Context(), masterKey{}, key)))
	}
}

type peerName struct{}

// fromPeer allows a request only from a paired peer of this server, and
// tells the handler which (r.Context().Value(peerName{})).
func (s *Server) fromPeer(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key, err := identity.PeerKey(r.TLS.PeerCertificates)
		if err != nil {
			fail(w, http.StatusUnauthorized, err)
			return
		}
		st, err := config.Load()
		if err != nil {
			fail(w, http.StatusInternalServerError, err)
			return
		}
		name := ""
		for _, p := range st.Peers {
			if p.Paired() && subtle.ConstantTimeCompare([]byte(p.PublicKey), []byte(key)) == 1 {
				name = p.Name
			}
		}
		if name == "" {
			fail(w, http.StatusForbidden, errors.New("not my peer"))
			return
		}
		h(w, r.WithContext(context.WithValue(r.Context(), peerName{}, name)))
	}
}

// peerAddress: a peer's public IP changed; its tunnels move to the new one.
func (s *Server) peerAddress(w http.ResponseWriter, r *http.Request) {
	var req PeerAddressRequest
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if s.PeerMoved == nil {
		fail(w, http.StatusNotImplemented, errors.New("this server can't take a new address now"))
		return
	}
	if err := s.PeerMoved(r.Context().Value(peerName{}).(string), req.Address); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// validEnroll reports whether tok is p's current enrollment token.
func validEnroll(p config.Peer, tok string) bool {
	return p.EnrollToken != "" && tok != "" &&
		subtle.ConstantTimeCompare([]byte(p.EnrollToken), []byte(tok)) == 1 &&
		time.Now().Before(p.EnrollExpires)
}

func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	key, err := identity.PeerKey(r.TLS.PeerCertificates)
	if err != nil {
		fail(w, http.StatusUnauthorized, err)
		return
	}
	var req RegisterRequest
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	remote, _, _ := net.SplitHostPort(r.RemoteAddr)
	_, err = config.Update(func(st *config.State) error {
		p, ok := st.Peer(req.Name)
		if !ok {
			return errors.New("unknown peer")
		}
		if !validEnroll(*p, req.Token) {
			return errors.New("invalid or expired enrollment token; show a new connect command on the main server: " + instance.Current().Command + " peer connect " + req.Name)
		}
		p.PublicKey = key
		p.EnrollToken, p.EnrollExpires = "", time.Time{}
		p.AppliedRevision = req.Revision
		if p.Address == "" {
			p.Address = remote
		}
		if req.AgentPort != 0 {
			p.AgentPort = req.AgentPort
		}
		p.Version, p.Arch, p.LastSeen = req.Version, req.Arch, time.Now()
		p.ObfsAES, p.StreamTunnels, p.StreamTests, p.StreamFallback = req.ObfsAES, req.StreamTunnels, req.StreamTests, req.StreamFallback
		p.ObfsCarrier, p.SmartTunnels, p.ObfsFakeTCP = req.ObfsCarrier, req.SmartTunnels, req.ObfsFakeTCP
		if req.Country != "" {
			p.Country = req.Country
		}
		return nil
	})
	if err != nil {
		fail(w, http.StatusForbidden, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"ok": "registered"})
}

// download serves this binary to a peer holding a valid enrollment token, so
// the setup one-liner works without any external download site.
func (s *Server) download(w http.ResponseWriter, r *http.Request) {
	st, err := config.Load()
	if err != nil {
		http.Error(w, "error", http.StatusInternalServerError)
		return
	}
	tok := r.PathValue("token")
	ok := false
	for _, p := range st.Peers {
		ok = ok || validEnroll(p, tok)
	}
	if !ok {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	exe, err := os.Executable()
	if err != nil {
		http.Error(w, "error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeFile(w, r, exe)
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	st, err := config.Load()
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	out := LocalStatus(st, s.Started)
	// A master hears about its own tunnels, by its own names, and what it
	// must leave to the others.
	key := master(r)
	if m := st.MasterByKey(key); m != nil {
		out.Revision = m.Revision
		out.Dropped = m.Dropped
	}
	mine := out.Tunnels[:0]
	for _, t := range out.Tunnels {
		if t.master == key {
			t.Name = t.keyName
			mine = append(mine, t)
		}
	}
	out.Tunnels = mine
	out.Busy, out.BusyPorts = st.Busy(key)
	out.BusyPorts = append(out.BusyPorts, agentBusy(st)...)
	writeJSON(w, http.StatusOK, out)
}

// agentBusy are this node's agent ports, in BusyPorts' form, so a master
// never puts a TCP tunnel on them, and the ports other programs listen on
// here (X-UI's inbounds...), which a tunnel would fight them for.
func agentBusy(st *config.State) []string {
	var out []string
	for _, p := range st.AgentPorts() {
		out = append(out, fmt.Sprintf("tcp/%d", p))
	}
	return append(out, st.OtherListeners()...)
}

// LocalStatus reports this node's tunnels and counters.
func LocalStatus(st *config.State, started time.Time) Status {
	aes := sysinfo.AESNI()
	out := Status{Name: st.Self, Version: version.Version, Arch: version.Arch(), Address6: engine.PublicIPv6(), AESNI: &aes, ObfsAES: true, ObfsCarrier: true, Country: st.Country, StreamTunnels: true, StreamTests: true, StreamFallback: true, SmartTunnels: true, ObfsFakeTCP: true, Leave: true, AgentPort: st.ListenAgentPort(), RolledBack: upgrade.LastFailed().Version, NeoExit: neoexit.Local(), NeoExitState: neoexit.LocalState()}
	if st.Managed != nil {
		out.Revision = st.Managed.Revision
	}
	if !started.IsZero() {
		out.Uptime = int64(time.Since(started).Seconds())
	}
	ts, _ := st.Effective()
	for _, t := range ts {
		ls := engine.TunnelState(t.Name)
		out.Tunnels = append(out.Tunnels, TunnelStatus{
			Name: t.Name, Iface: engine.Ifname(t.Name), Kind: string(t.Kind),
			Up: ls.Up, MTU: ls.MTU, RxBytes: ls.RxBytes, TxBytes: ls.TxBytes,
			master: t.MasterKey, keyName: t.KeyName(),
		})
	}
	return out
}

func (s *Server) apply(w http.ResponseWriter, r *http.Request) {
	var req ApplyRequest
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	key := master(r)
	st, err := config.Update(func(st *config.State) error {
		m := st.MasterByKey(key)
		if m == nil {
			return errors.New("not my master")
		}
		if req.Revision < m.Revision {
			return fmt.Errorf("stale revision %d < %d", req.Revision, m.Revision)
		}
		if err := safe.HoldManaged(req.Hold, req.HoldSeconds, st, m, time.Now()); err != nil {
			return err
		}
		m.Revision, m.Tunnels, m.Forwards, m.Smart = req.Revision, req.Tunnels, req.Forwards, req.Smart
		m.PruneDropped()
		if ap, err := netip.ParseAddrPort(req.Master); err == nil && ap.Addr().IsValid() && ap.Port() != 0 {
			m.Master.Address = ap.String()
		}
		return nil
	})
	if err != nil {
		fail(w, http.StatusConflict, err)
		return
	}
	res := engine.Apply(st)
	resp := ApplyResponse{Revision: req.Revision}
	for _, e := range res.Errors {
		resp.Errors = append(resp.Errors, e.Error())
	}
	resp.Busy, resp.BusyPorts = st.Busy(key)
	resp.BusyPorts = append(resp.BusyPorts, agentBusy(st)...)
	if s.Applied != nil {
		s.Applied()
	}
	writeJSON(w, http.StatusOK, resp)
}

// safeConfirm keeps a safe change: the master and its panel can still reach
// us after it. 409 when the change isn't held here (this peer never got it,
// or already put back what it ran before).
func (s *Server) safeConfirm(w http.ResponseWriter, r *http.Request) {
	var req SafeConfirmRequest
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if !safe.ConfirmHold(req.ID) {
		fail(w, http.StatusConflict, errors.New("no such change is waiting here"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"kept": true})
}

func (s *Server) openProbe(w http.ResponseWriter, r *http.Request) {
	var req ProbeRequest
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	tok, ok := probe.ParseToken(req.Token)
	if !ok || req.Seconds <= 0 || req.Seconds > 900 {
		fail(w, http.StatusBadRequest, errors.New("bad probe request"))
		return
	}
	s.Probe.Open(tok, time.Duration(req.Seconds)*time.Second)
	writeJSON(w, http.StatusOK, map[string]int{"port": probe.DefaultPort})
}

func (s *Server) benchUp(w http.ResponseWriter, r *http.Request) {
	var req BenchUpRequest
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if req.TTL <= 0 || req.TTL > 1800 {
		req.TTL = 600
	}
	isSelf := func(n string) bool { return n == req.Self }
	specs, errs := engine.RenderTunnels(isSelf, req.Tunnels, engine.RouteSource)
	if len(errs) > 0 {
		fail(w, http.StatusBadRequest, errors.Join(errs...))
		return
	}
	for i := range specs {
		specs[i].Name = BenchIfname(specs[i].Tunnel)
		if specs[i].Parent != "" {
			specs[i].Parent = BenchIfname(strings.TrimPrefix(specs[i].Parent, engine.IfPrefix))
		}
	}
	names := make([]string, len(specs))
	for i, s := range specs {
		names[i] = s.Name
	}
	ttl := time.Duration(req.TTL) * time.Second
	if err := engine.ApplyBench(specs, ttl); err != nil {
		engine.RemoveBench(names) // what came up before the failure
		fail(w, http.StatusInternalServerError, err)
		return
	}
	streams, err := engine.ApplyStreamBench(isSelf, req.Tunnels, BenchIfname, ttl)
	if err != nil {
		engine.RemoveBench(append(names, streams...))
		fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, BenchUpResponse{Specs: specs, Streams: streams})
}

// localName is the name on this node of the tunnel a master calls name.
func localName(key, name string) string {
	if st, err := config.Load(); err == nil {
		if t, ok := st.ManagedFor(key, name); ok {
			return t.Name
		}
	}
	return name
}

// BenchIfname keeps temporary test interfaces apart from real tunnels.
func BenchIfname(tunnel string) string { return engine.BenchPrefix + tunnel }

func (s *Server) benchDown(w http.ResponseWriter, r *http.Request) {
	var req BenchDownRequest
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	engine.RemoveBench(req.Names)
	writeJSON(w, http.StatusOK, map[string]string{"ok": "removed"})
}

// upgrade replaces this binary with the one in the body, after checking its
// hash and that it runs, then exits so systemd restarts the new version.
func (s *Server) upgrade(w http.ResponseWriter, r *http.Request) {
	want := r.Header.Get("X-Sha256")
	exe, err := os.Executable()
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	exe, _ = filepath.EvalSymlinks(exe)
	tmp, err := os.CreateTemp(filepath.Dir(exe), ".neotunnel-new-*")
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(tmp, h), io.LimitReader(r.Body, 256<<20))
	tmp.Close()
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		fail(w, http.StatusBadRequest, fmt.Errorf("checksum mismatch"))
		return
	}
	os.Chmod(tmp.Name(), 0o755)
	out, err := exec.Command(tmp.Name(), "version").Output()
	if err != nil {
		fail(w, http.StatusBadRequest, fmt.Errorf("new binary does not run here (wrong architecture?): %v", err))
		return
	}
	// The old binary stays, to go back to if the new one never answers
	// (see package upgrade).
	kept := upgrade.Keep(exe) == nil
	if err := os.Rename(tmp.Name(), exe); err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	newVersion := strings.TrimSpace(string(out))
	writeJSON(w, http.StatusOK, map[string]string{"version": newVersion})
	go func() {
		time.Sleep(500 * time.Millisecond)
		if kept {
			if err := upgrade.Watch(exe, newVersion); err != nil {
				log.Printf("upgrade to %s: no way back if it fails: %v", newVersion, err)
			}
		}
		os.Exit(0) // systemd (Restart=always) starts the new binary
	}()
}

func (s *Server) excludeTraffic(w http.ResponseWriter, r *http.Request) {
	var req ExcludeRequest
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if err := traffic.RequestExclude(localName(master(r), req.Tunnel), req.Bytes); err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// mtr traces the path from this node to the target the master asks for.
func (s *Server) mtr(w http.ResponseWriter, r *http.Request) {
	var req MTRRequest
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	a, err := netip.ParseAddr(req.Target)
	if err != nil {
		fail(w, http.StatusBadRequest, fmt.Errorf("bad address %q", req.Target))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	res, err := mtr.Run(ctx, a, req.Rounds)
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// restart takes the named tunnels down and up again on this node.
func (s *Server) restart(w http.ResponseWriter, r *http.Request) {
	var req RestartRequest
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	names := make([]string, len(req.Tunnels))
	for i, n := range req.Tunnels {
		names[i] = localName(master(r), n)
	}
	engine.Restart(names, func() {
		if st, err := config.Load(); err == nil {
			engine.Apply(st)
		}
	})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
