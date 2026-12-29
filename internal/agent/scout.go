package agent

import (
	"errors"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"neotunnel/internal/scout"
)

// The agent side of the connectivity tester (see package scout). The
// master, usually the Iran server that turned "Iran access", asks its peer
// to run the responder; it then sends it real traffic in every shape and
// pulls the responder's tally here, over this same channel, which in that
// situation usually still answers.

// ScoutStartRequest starts the responder on a peer.
type ScoutStartRequest struct {
	Run     string `json:"run"`     // the run id (hex)
	Key     string `json:"key"`     // the run key (hex)
	PeerIP  string `json:"peer_ip"` // the initiator's public IP: the only source answered
	Seconds int    `json:"seconds"` // how long to listen
	Proto   int    `json:"proto"`   // the initiator's scout.Version
}

var (
	scoutMu   sync.Mutex
	scoutPost *scout.Post
)

func (s *Server) scoutStart(w http.ResponseWriter, r *http.Request) {
	var req ScoutStartRequest
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if req.Proto != scout.Version {
		fail(w, http.StatusBadRequest, errors.New("the tester here is another version; update NeoTunnel on both servers"))
		return
	}
	run, err := scout.ParseRunID(req.Run)
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	key, err := scout.ParseKey(req.Key)
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	peer, err := netip.ParseAddr(req.PeerIP)
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	scoutMu.Lock()
	if scoutPost != nil {
		scoutPost.Stop()
		scoutPost = nil
	}
	p, err := scout.StartPost(scout.PostConfig{Run: run, Key: key, Peer: peer.Unmap(), Duration: time.Duration(req.Seconds) * time.Second})
	if err != nil {
		scoutMu.Unlock()
		fail(w, http.StatusInternalServerError, err)
		return
	}
	scoutPost = p
	scoutMu.Unlock()
	writeJSON(w, http.StatusOK, p.Report())
}

func (s *Server) scoutReport(w http.ResponseWriter, r *http.Request) {
	scoutMu.Lock()
	p := scoutPost
	scoutMu.Unlock()
	if p == nil {
		fail(w, http.StatusNotFound, errors.New("no scout run on this server"))
		return
	}
	writeJSON(w, http.StatusOK, p.Report())
}

func (s *Server) scoutStop(w http.ResponseWriter, r *http.Request) {
	scoutMu.Lock()
	if scoutPost != nil {
		scoutPost.Stop()
		scoutPost = nil
	}
	scoutMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
