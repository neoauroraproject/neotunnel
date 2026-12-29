package web

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"neotunnel/internal/manage"
	"neotunnel/internal/scout"
)

// The panel side of the connectivity tester (see package scout). One run
// at a time; the page polls it like a job. When no agent answers on the
// far server the run waits in the "waiting" phase, showing the command
// that installs and starts the responder there, and goes on by itself once
// the responder answers (or when the operator says to).

type scoutJob struct {
	mu      sync.Mutex
	running bool
	target  string
	phase   string // agent, waiting, testing
	command string // to run on the far server, while waiting
	res     *scout.RunResult
	errText string
	started time.Time
	cancel  context.CancelFunc
	goOn    chan struct{}
}

// scoutView is what the page polls.
type scoutView struct {
	Running bool             `json:"running"`
	Target  string           `json:"target,omitempty"`
	Phase   string           `json:"phase,omitempty"`
	Command string           `json:"command,omitempty"`
	Result  *scout.RunResult `json:"result,omitempty"`
	// Source is "neoscout" when Result comes from the standalone tester.
	Source  string `json:"source,omitempty"`
	Error   string `json:"error,omitempty"`
	Started int64  `json:"started,omitempty"`
	// Neoscout is the version of the standalone tester on this server.
	Neoscout string `json:"neoscout,omitempty"`
}

func (s *Server) scout() *scoutJob {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.scoutState == nil {
		s.scoutState = &scoutJob{}
	}
	return s.scoutState
}

func (j *scoutJob) view(n *manage.Neoscout) scoutView {
	j.mu.Lock()
	defer j.mu.Unlock()
	v := scoutView{Running: j.running, Target: j.target, Phase: j.phase, Command: j.command, Result: j.res, Error: j.errText}
	if !j.started.IsZero() {
		v.Started = j.started.Unix()
	}
	if n != nil {
		v.Neoscout = n.Version
		if n.Last != nil && !j.running && n.Last.Started.After(j.started) {
			v.Result, v.Source, v.Error = n.Last, "neoscout", ""
		}
	}
	return v
}

func (s *Server) scoutRoutes(m *http.ServeMux) {
	b := s.Backend
	view := func(w http.ResponseWriter) { writeJSON(w, http.StatusOK, s.scout().view(b.Neoscout())) }
	m.HandleFunc("GET /api/scout", s.authed(func(w http.ResponseWriter, r *http.Request) { view(w) }))
	m.HandleFunc("POST /api/scout/stop", s.authed(func(w http.ResponseWriter, r *http.Request) {
		j := s.scout()
		j.mu.Lock()
		if j.cancel != nil {
			j.cancel()
		}
		j.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))
	m.HandleFunc("POST /api/scout/go", s.authed(func(w http.ResponseWriter, r *http.Request) {
		j := s.scout()
		j.mu.Lock()
		if j.running && j.phase == "waiting" {
			select {
			case j.goOn <- struct{}{}:
			default:
			}
		}
		j.mu.Unlock()
		view(w)
	}))
	m.HandleFunc("POST /api/scout", s.authed(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Target string   `json:"target"` // a server's name, or an IP
			PerMs  int      `json:"per_ms"`
			Only   []string `json:"only"`
		}
		if readJSON(r, &req) != nil || strings.TrimSpace(req.Target) == "" {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		per := time.Duration(req.PerMs) * time.Millisecond
		if per <= 0 {
			per = 2 * time.Second
		}
		per = min(max(per, 500*time.Millisecond), 10*time.Second)
		j := s.scout()
		j.mu.Lock()
		if j.running {
			j.mu.Unlock()
			fail(w, http.StatusConflict, "یک تست در حال اجراست")
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
		goOn := make(chan struct{}, 1)
		j.running, j.target, j.phase, j.command = true, strings.TrimSpace(req.Target), "", ""
		j.res, j.errText, j.started, j.cancel, j.goOn = nil, "", time.Now(), cancel, goOn
		j.mu.Unlock()

		set := func(f func()) { j.mu.Lock(); f(); j.mu.Unlock() }
		go func() {
			defer cancel()
			res, err := b.Scout(ctx, req.Target, scout.RunOptions{PerMethod: per, Only: req.Only}, manage.ScoutHooks{
				Phase:  func(p string) { set(func() { j.phase = p }) },
				Manual: func(c string) { set(func() { j.command = c }) },
				Go:     goOn,
			})
			set(func() {
				j.running, j.phase, j.command = false, "", ""
				switch {
				case errors.Is(err, context.Canceled): // stopped by the operator
				case err != nil:
					j.errText = err.Error()
				default:
					j.res = &res
				}
			})
		}()
		view(w)
	}))
}
