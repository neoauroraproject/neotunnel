package web

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"neotunnel/internal/bench"
	"neotunnel/internal/config"
	"neotunnel/internal/events"
	"neotunnel/internal/manage"
	"neotunnel/internal/speedlog"
	"neotunnel/internal/webhook"
)

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func readJSON(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v)
}

// maxUpload bounds an uploaded backup file (graphs history included).
const maxUpload = 64 << 20

func readUpload(r *http.Request) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r.Body, maxUpload+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxUpload {
		return nil, errors.New("the file is too large for a NeoTunnel backup")
	}
	return data, nil
}

// reply sends v, or the error as a 400.
func reply(w http.ResponseWriter, v any, err error) {
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) routes(m *http.ServeMux) {
	b := s.Backend
	s.safeRoutes(m)
	s.updateRoutes(m)
	s.guardRoutes(m)
	s.telegramRoutes(m)
	s.adRoutes(m)
	s.eventRoutes(m)
	s.neoexitRoutes(m)
	s.scoutRoutes(m)
	m.HandleFunc("GET /api/overview", s.authed(func(w http.ResponseWriter, r *http.Request) {
		ov, err := b.Overview()
		reply(w, ov, err)
	}))

	m.HandleFunc("POST /api/peers", s.authed(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Name, Address string }
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		setup, err := b.AddPeer(req.Name, req.Address)
		reply(w, setup, err)
	}))
	m.HandleFunc("DELETE /api/peers/{name}", s.changing(func(w http.ResponseWriter, r *http.Request) {
		ch, err := b.RemovePeer(r.PathValue("name"))
		reply(w, ch, err)
	}))
	m.HandleFunc("POST /api/masters/{name}/forget", s.changing(func(w http.ResponseWriter, r *http.Request) {
		ch, err := b.ForgetMaster(r.PathValue("name"))
		reply(w, ch, err)
	}))
	m.HandleFunc("POST /api/masters/{name}/keep", s.changing(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Keep bool }
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		reply(w, map[string]bool{"ok": true}, b.KeepMaster(r.PathValue("name"), req.Keep))
	}))
	m.HandleFunc("DELETE /api/gone/{name}", s.changing(func(w http.ResponseWriter, r *http.Request) {
		reply(w, map[string]bool{"ok": true}, b.DismissGone(r.PathValue("name")))
	}))
	m.HandleFunc("POST /api/settings/forget-masters", s.changing(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Days int }
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		reply(w, map[string]bool{"ok": true}, b.SetForgetDays(req.Days))
	}))
	m.HandleFunc("POST /api/tunnels/{name}/drop", s.changing(func(w http.ResponseWriter, r *http.Request) {
		ch, err := b.DropTunnel(r.PathValue("name"))
		reply(w, ch, err)
	}))
	m.HandleFunc("POST /api/peers/{name}/restore", s.changing(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Names []string }
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		reply(w, map[string]bool{"ok": true}, b.RestoreTunnels(r.PathValue("name"), req.Names))
	}))
	m.HandleFunc("GET /api/peers/{name}/setup", s.authed(func(w http.ResponseWriter, r *http.Request) {
		setup, err := b.PeerSetup(r.PathValue("name"))
		reply(w, setup, err)
	}))
	m.HandleFunc("POST /api/peers/{name}/sync", s.authed(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, manage.Change{Peers: b.SyncPeers([]string{r.PathValue("name")})})
	}))
	m.HandleFunc("POST /api/sync", s.authed(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, manage.Change{Peers: b.SyncPeers(nil)})
	}))
	m.HandleFunc("POST /api/peers/{name}/upgrade", s.authed(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
		defer cancel()
		v, err := b.UpgradePeer(ctx, r.PathValue("name"))
		reply(w, map[string]string{"version": v}, err)
	}))

	m.HandleFunc("POST /api/tunnels", s.changing(func(w http.ResponseWriter, r *http.Request) {
		var req manage.TunnelRequest
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		ch, err := b.CreateTunnel(req)
		reply(w, ch, err)
	}))
	m.HandleFunc("DELETE /api/tunnels/{name}", s.changing(func(w http.ResponseWriter, r *http.Request) {
		ch, err := b.RemoveTunnel(r.PathValue("name"))
		reply(w, ch, err)
	}))
	m.HandleFunc("DELETE /api/smart/{name}", s.changing(func(w http.ResponseWriter, r *http.Request) {
		ch, err := b.RemoveSmart(r.PathValue("name"))
		reply(w, ch, err)
	}))
	m.HandleFunc("POST /api/smart/{name}/order", s.changing(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Members []string `json:"members"`
			Pinned  string   `json:"pinned"`
		}
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		ch, err := b.SmartOrder(r.PathValue("name"), req.Members, req.Pinned)
		reply(w, ch, err)
	}))
	m.HandleFunc("POST /api/smart/{name}/settings", s.changing(func(w http.ResponseWriter, r *http.Request) {
		var req manage.SmartSettings
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		ch, err := b.SetSmart(r.PathValue("name"), req)
		reply(w, ch, err)
	}))
	m.HandleFunc("POST /api/smart/{name}/forwards", s.changing(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Forwards []manage.ForwardRef `json:"forwards"`
		}
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		ch, err := b.SmartTakeForwards(r.PathValue("name"), req.Forwards)
		reply(w, ch, err)
	}))
	m.HandleFunc("POST /api/smart/{name}/suggest", s.changing(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Accept bool `json:"accept"`
		}
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		ch, err := b.SmartSuggest(r.PathValue("name"), req.Accept)
		reply(w, ch, err)
	}))
	m.HandleFunc("GET /api/smart/{name}/history", s.authed(func(w http.ResponseWriter, r *http.Request) {
		v, err := b.SmartHistory(r.PathValue("name"), r.URL.Query().Get("range"))
		reply(w, v, err)
	}))
	m.HandleFunc("PATCH /api/tunnels/{name}", s.changing(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			manage.Settings
			Port uint16 `json:"port"`
		}
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		name := r.PathValue("name")
		s.change(w, r, "tunnel "+name+" settings", func() (manage.Change, error) { return b.UpdateTunnel(name, req.Settings, req.Port) })
	}))
	m.HandleFunc("GET /api/ports/random", s.authed(func(w http.ResponseWriter, r *http.Request) {
		p, err := b.RandomPort(r.URL.Query().Get("proto"))
		reply(w, map[string]uint16{"port": p}, err)
	}))
	m.HandleFunc("POST /api/tunnels/{name}/restart", s.authed(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		reply(w, map[string]bool{"ok": true}, b.RestartTunnel(ctx, r.PathValue("name")))
	}))
	m.HandleFunc("GET /api/tunnels/{name}/mikrotik", s.authed(func(w http.ResponseWriter, r *http.Request) {
		text, err := b.MikroTik(r.PathValue("name"))
		reply(w, map[string]string{"commands": text}, err)
	}))
	m.HandleFunc("POST /api/tunnels/{name}/limits", s.changing(func(w http.ResponseWriter, r *http.Request) {
		var req manage.Limits
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		name := r.PathValue("name")
		s.change(w, r, "tunnel "+name+" on/off and limits", func() (manage.Change, error) { return b.SetLimits(name, req) })
	}))
	m.HandleFunc("POST /api/tunnels/{name}/traffic", s.authed(func(w http.ResponseWriter, r *http.Request) {
		if s.jobs.running() || !s.checking.TryLock() {
			fail(w, http.StatusConflict, "یک تست دیگر در حال اجراست؛ چند ثانیه بعد دوباره امتحان کنید")
			return
		}
		defer s.checking.Unlock()
		ctx, cancel := context.WithTimeout(r.Context(), 100*time.Second)
		defer cancel()
		res, err := b.TryTraffic(ctx, r.PathValue("name"))
		reply(w, res, err)
	}))
	m.HandleFunc("POST /api/tunnels/{name}/mtu", s.authed(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
		defer cancel()
		rep, err := b.ProbeMTU(ctx, r.PathValue("name"))
		reply(w, rep, err)
	}))

	m.HandleFunc("GET /api/tunnels/{name}/nightly", s.authed(func(w http.ResponseWriter, r *http.Request) {
		es := speedlog.Of(r.PathValue("name"))
		if es == nil {
			es = []speedlog.Entry{}
		}
		writeJSON(w, http.StatusOK, es)
	}))
	m.HandleFunc("POST /api/tunnels/{name}/mtr", s.authed(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()
		rep, err := b.MTR(ctx, r.PathValue("name"), 10)
		reply(w, rep, err)
	}))

	m.HandleFunc("GET /api/traffic", s.authed(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, b.Traffic())
	}))
	m.HandleFunc("GET /api/metrics", s.authed(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		var keys []string
		if k := q.Get("keys"); k != "" {
			keys = strings.Split(k, ",")
		}
		v, err := b.Metrics(q.Get("range"), keys)
		reply(w, v, err)
	}))
	m.HandleFunc("POST /api/traffic/reset", s.authed(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Tunnel string }
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		reply(w, map[string]bool{"ok": true}, b.ResetTraffic(req.Tunnel))
	}))

	m.HandleFunc("GET /api/system", s.authed(func(w http.ResponseWriter, r *http.Request) {
		si, err := b.System()
		reply(w, si, err)
	}))
	m.HandleFunc("POST /api/system/boost", s.authed(func(w http.ResponseWriter, r *http.Request) {
		reply(w, map[string]bool{"ok": true}, b.Boost())
	}))
	m.HandleFunc("POST /api/system/restart", s.authed(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		if s.Restart != nil {
			go func() {
				time.Sleep(time.Second)
				s.Restart()
			}()
		}
	}))
	m.HandleFunc("GET /api/backup", s.authed(func(w http.ResponseWriter, r *http.Request) {
		data, err := b.Backup()
		if err != nil {
			fail(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Disposition", `attachment; filename="neotunnel-backup-`+time.Now().Format("2006-01-02")+`.json"`)
		w.Header().Set("Cache-Control", "no-store")
		w.Write(data)
	}))
	m.HandleFunc("POST /api/backup/inspect", s.authed(func(w http.ResponseWriter, r *http.Request) {
		data, err := readUpload(r)
		if err != nil {
			fail(w, http.StatusBadRequest, err.Error())
			return
		}
		p, err := b.InspectBackup(data)
		reply(w, p, err)
	}))
	m.HandleFunc("POST /api/backup/restore", s.authed(func(w http.ResponseWriter, r *http.Request) {
		data, err := readUpload(r)
		if err != nil {
			fail(w, http.StatusBadRequest, err.Error())
			return
		}
		res, err := b.Restore(data, r.URL.Query().Get("address"))
		reply(w, res, err)
		if err == nil && s.Restart != nil {
			// The daemon holds the old key: start again with the restored one.
			go func() {
				time.Sleep(time.Second)
				s.Restart()
			}()
		}
	}))

	m.HandleFunc("GET /api/settings/fetch", s.authed(func(w http.ResponseWriter, r *http.Request) {
		v, err := b.FetchSettings()
		reply(w, v, err)
	}))
	m.HandleFunc("POST /api/settings/fetch", s.authed(func(w http.ResponseWriter, r *http.Request) {
		var req config.Fetch
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		ch, err := b.SetFetch(req)
		reply(w, ch, err)
	}))
	m.HandleFunc("POST /api/settings/fetch/test", s.authed(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Host string }
		readJSON(r, &req)
		ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
		defer cancel()
		writeJSON(w, http.StatusOK, b.TestFetch(ctx, req.Host))
	}))

	m.HandleFunc("GET /api/settings/cert", s.authed(func(w http.ResponseWriter, r *http.Request) {
		v, err := b.PanelCert(r.URL.Query().Get("domain"))
		reply(w, v, err)
	}))
	m.HandleFunc("POST /api/settings/cert", s.authed(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Mode, Domain, Cert, Key string }
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		switch req.Mode {
		case config.CertACME:
			ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
			defer cancel()
			v, err := b.IssueCert(ctx, req.Domain)
			reply(w, v, err)
		case config.CertCustom:
			v, err := b.SetCustomCert(req.Domain, req.Cert, req.Key)
			reply(w, v, err)
		case "self":
			if err := b.RemoveCert(); err != nil {
				fail(w, http.StatusBadRequest, err.Error())
				return
			}
			v, err := b.PanelCert("")
			reply(w, v, err)
		default:
			fail(w, http.StatusBadRequest, "bad request")
		}
	}))

	m.HandleFunc("POST /api/forwards", s.changing(func(w http.ResponseWriter, r *http.Request) {
		var req manage.ForwardRequest
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		ch, err := b.AddForward(req)
		reply(w, ch, err)
	}))
	m.HandleFunc("POST /api/forwards/update", s.changing(func(w http.ResponseWriter, r *http.Request) {
		var req manage.ForwardRequest
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		s.change(w, r, "forward "+req.Ports+" on "+req.Tunnel, func() (manage.Change, error) { return b.UpdateForward(req) })
	}))
	m.HandleFunc("POST /api/forwards/plan", s.changing(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Tunnel  string           `json:"tunnel"`
			Ports   string           `json:"ports"`
			Plan    *config.PortPlan `json:"plan"`
			Restart bool             `json:"restart"`
		}
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		ch, err := b.SetPortPlan(req.Tunnel, req.Ports, req.Plan, req.Restart)
		reply(w, ch, err)
	}))
	m.HandleFunc("POST /api/forwards/renew", s.changing(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Tunnel string `json:"tunnel"`
			Ports  string `json:"ports"`
			Days   int    `json:"days"`
			Reset  bool   `json:"reset"`
		}
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		ch, err := b.RenewPort(req.Tunnel, req.Ports, req.Days, req.Reset)
		reply(w, ch, err)
	}))
	// The webhook's address and secret (the secret is shown to the owner,
	// who has to give it to the receiver).
	m.HandleFunc("GET /api/settings/webhook", s.authed(func(w http.ResponseWriter, r *http.Request) {
		st, err := config.Load()
		var wh config.Webhook
		if err == nil && st.Panel != nil && st.Panel.Webhook != nil {
			wh = *st.Panel.Webhook
		}
		reply(w, wh, err)
	}))
	m.HandleFunc("POST /api/settings/webhook", s.authed(func(w http.ResponseWriter, r *http.Request) {
		var req config.Webhook
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		req.URL = strings.TrimSpace(req.URL)
		if err := webhook.Check(req); err != nil {
			fail(w, http.StatusBadRequest, err.Error())
			return
		}
		_, err := config.Update(func(s *config.State) error {
			if s.Panel == nil {
				return errors.New("the panel isn't set up")
			}
			if req.URL == "" {
				s.Panel.Webhook = nil
			} else {
				s.Panel.Webhook = &req
			}
			return nil
		})
		reply(w, map[string]bool{"ok": true}, err)
	}))
	m.HandleFunc("POST /api/settings/webhook/test", s.authed(func(w http.ResponseWriter, r *http.Request) {
		var req config.Webhook
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		if err := webhook.Check(req); err != nil || req.URL == "" {
			fail(w, http.StatusBadRequest, "give the webhook's address and secret first")
			return
		}
		st, _ := config.Load()
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		err := webhook.Post(ctx, req, webhook.Payload{Node: st.Self, Test: true, Event: events.Event{At: time.Now().Unix(), Kind: "test"}})
		reply(w, map[string]bool{"ok": true}, err)
	}))
	// The network's history: each change, with a rollback to before it.
	m.HandleFunc("GET /api/history", s.authed(func(w http.ResponseWriter, r *http.Request) {
		h := config.History()
		if h == nil {
			h = []config.Snapshot{}
		}
		writeJSON(w, http.StatusOK, h)
	}))
	m.HandleFunc("POST /api/history/rollback", s.changing(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ ID string }
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		s.change(w, r, "rollback", func() (manage.Change, error) { return manage.Rollback(req.ID) })
	}))
	m.HandleFunc("GET /api/tokens", s.authed(func(w http.ResponseWriter, r *http.Request) {
		v, err := s.tok.views()
		reply(w, v, err)
	}))
	m.HandleFunc("POST /api/tokens", s.authed(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Name, Scope string }
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		tok, v, err := s.tok.add(req.Name, req.Scope)
		reply(w, struct {
			TokenView
			Token string `json:"token"`
		}{v, tok}, err)
	}))
	m.HandleFunc("POST /api/tokens/remove", s.authed(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ ID string }
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		reply(w, map[string]bool{"ok": true}, s.tok.remove(req.ID))
	}))
	m.HandleFunc("GET /api/forwards/clients", s.authed(func(w http.ResponseWriter, r *http.Request) {
		rep, err := b.PortClients(r.URL.Query().Get("key"))
		reply(w, rep, err)
	}))
	m.HandleFunc("GET /api/forwards/history", s.authed(func(w http.ResponseWriter, r *http.Request) {
		h, err := b.PortHistory(r.URL.Query().Get("key"))
		if err != nil || r.URL.Query().Get("format") != "csv" {
			reply(w, h, err)
			return
		}
		// For a spreadsheet: one day a row, bytes and gigabytes (the
		// panel's, 2^30).
		name := strings.NewReplacer("/", "-", ",", "_", " ", "").Replace(h.Key)
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="port-`+name+`-`+time.Now().Format("2006-01-02")+`.csv"`)
		w.Header().Set("Cache-Control", "no-store")
		cw := csv.NewWriter(w)
		cw.Write([]string{"date", "download_bytes", "upload_bytes", "total_bytes", "download_gb", "upload_gb", "total_gb"})
		gb := func(n uint64) string { return strconv.FormatFloat(float64(n)/(1<<30), 'f', 3, 64) }
		for _, d := range h.Days {
			cw.Write([]string{d.Date, strconv.FormatUint(d.Rx, 10), strconv.FormatUint(d.Tx, 10), strconv.FormatUint(d.Rx+d.Tx, 10), gb(d.Rx), gb(d.Tx), gb(d.Rx + d.Tx)})
		}
		cw.Flush()
	}))
	m.HandleFunc("POST /api/forwards/order", s.authed(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Keys []string }
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		reply(w, map[string]bool{"ok": true}, manage.SetPortOrder(req.Keys))
	}))
	m.HandleFunc("POST /api/pools", s.authed(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			config.AddressPool
			Was string `json:"was"`
		}
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		reply(w, map[string]bool{"ok": true}, manage.SavePool(req.AddressPool, req.Was))
	}))
	m.HandleFunc("POST /api/pools/remove", s.authed(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Name string }
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		reply(w, map[string]bool{"ok": true}, manage.RemovePool(req.Name))
	}))
	m.HandleFunc("POST /api/forwards/remove", s.changing(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Tunnel, Ports string }
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		ch, err := b.RemoveForward(req.Tunnel, req.Ports)
		reply(w, ch, err)
	}))

	m.HandleFunc("POST /api/check", s.authed(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			manage.TunnelRequest
			All   bool `json:"all"`
			Speed bool `json:"speed"`
			SpeedOptions
		}
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		if s.jobs.running() || !s.checking.TryLock() {
			fail(w, http.StatusConflict, "یک تست دیگر در حال اجراست؛ چند ثانیه بعد دوباره امتحان کنید")
			return
		}
		defer s.checking.Unlock()
		limit := 45 * time.Second
		var speed *SpeedOptions
		if req.Speed {
			speed = &req.SpeedOptions
			limit += 2 * speed.length()
		}
		ctx, cancel := context.WithTimeout(r.Context(), limit)
		defer cancel()
		res, err := b.Check(ctx, req.TunnelRequest, req.All, speed)
		reply(w, res, err)
	}))
	m.HandleFunc("POST /api/jobs", s.authed(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Kind, Target string
			Only         []string
			SpeedOptions
			// Smart makes a smart tunnel to Target (Kind "smart").
			Smart *manage.SmartRequest
		}
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		j, err := s.jobs.start(req.Kind, req.Target, func(ctx context.Context, log func(string), live func(string, float64), partial func(bench.Result)) ([]bench.Result, error) {
			if req.Kind == "smart" && req.Smart != nil {
				req.Smart.Peer = req.Target
				return b.CreateSmart(ctx, *req.Smart, log, partial)
			}
			if req.Kind == "test" {
				return b.TestTunnel(ctx, req.Target, req.SpeedOptions, log, live)
			}
			return b.Bench(ctx, req.Target, req.Only, req.SpeedOptions, log, live, partial)
		})
		if err != nil {
			fail(w, http.StatusConflict, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, j.view())
	}))
	m.HandleFunc("GET /api/jobs", s.authed(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, s.jobs.list())
	}))
	m.HandleFunc("GET /api/jobs/{id}", s.authed(func(w http.ResponseWriter, r *http.Request) {
		j, ok := s.jobs.get(r.PathValue("id"))
		if !ok {
			fail(w, http.StatusNotFound, "not found")
			return
		}
		writeJSON(w, http.StatusOK, j.view())
	}))
	m.HandleFunc("POST /api/jobs/{id}/cancel", s.authed(func(w http.ResponseWriter, r *http.Request) {
		s.jobs.cancel(r.PathValue("id"))
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))

	m.HandleFunc("POST /api/labels", s.changing(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Kind, Name, Label string }
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		ch, err := b.SetLabel(req.Kind, req.Name, req.Label)
		reply(w, ch, err)
	}))
	m.HandleFunc("POST /api/peers/{name}/address", s.changing(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Address string }
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		ch, err := b.SetPeerAddress(r.PathValue("name"), req.Address)
		reply(w, ch, err)
	}))
	m.HandleFunc("POST /api/settings/node", s.authed(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Name, Address string }
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		ch, err := b.SetNode(req.Name, req.Address)
		reply(w, ch, err)
	}))
	m.HandleFunc("POST /api/settings/defaults", s.authed(func(w http.ResponseWriter, r *http.Request) {
		var req config.Defaults
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		reply(w, map[string]bool{"ok": true}, b.SetDefaults(req))
	}))
	m.HandleFunc("POST /api/settings/user", s.authed(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ User string }
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		reply(w, map[string]bool{"ok": true}, b.SetUser(req.User))
	}))
	m.HandleFunc("POST /api/settings/password", s.authed(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Current, Next string }
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		reply(w, map[string]bool{"ok": true}, b.ChangePassword(req.Current, req.Next))
	}))
	m.HandleFunc("POST /api/settings/port", s.authed(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Port int }
		if readJSON(r, &req) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		url, err := b.SetPanelPort(req.Port)
		reply(w, map[string]string{"url": url}, err)
		if err == nil && s.Restart != nil {
			go func() {
				time.Sleep(time.Second)
				s.Restart()
			}()
		}
	}))
}
