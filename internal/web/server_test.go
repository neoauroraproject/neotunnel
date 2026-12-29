package web_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"neotunnel/internal/bench"
	"neotunnel/internal/clients"
	"neotunnel/internal/config"
	"neotunnel/internal/fleet"
	"neotunnel/internal/manage"
	"neotunnel/internal/metrics"
	"neotunnel/internal/neoexit"
	"neotunnel/internal/safe"
	"neotunnel/internal/scout"
	"neotunnel/internal/traffic"
	"neotunnel/internal/web"
)

// stub is a Backend that only knows one login; the tests exercise the HTTP
// layer (paths, sessions, CSRF, lockout), not the operations.
type stub struct{}

func (stub) Overview() (web.Overview, error)                          { return web.Overview{}, nil }
func (stub) AddPeer(string, string) (fleet.Setup, error)              { return fleet.Setup{}, nil }
func (stub) RemovePeer(string) (manage.Change, error)                 { return manage.Change{}, nil }
func (stub) ForgetMaster(string) (manage.Change, error)               { return manage.Change{}, nil }
func (stub) KeepMaster(string, bool) error                            { return nil }
func (stub) SetForgetDays(int) error                                  { return nil }
func (stub) DismissGone(string) error                                 { return nil }
func (stub) DropTunnel(string) (manage.Change, error)                 { return manage.Change{}, nil }
func (stub) RestoreTunnels(string, []string) error                    { return nil }
func (stub) PeerSetup(string) (fleet.Setup, error)                    { return fleet.Setup{}, nil }
func (stub) SyncPeers([]string) []manage.PeerSync                     { return nil }
func (stub) UpgradePeer(context.Context, string) (string, error)      { return "", nil }
func (stub) CreateTunnel(manage.TunnelRequest) (manage.Change, error) { return manage.Change{}, nil }
func (stub) RemoveTunnel(string) (manage.Change, error)               { return manage.Change{}, nil }
func (stub) CreateSmart(context.Context, manage.SmartRequest, func(string), func(bench.Result)) ([]bench.Result, error) {
	return nil, nil
}
func (stub) RemoveSmart(string) (manage.Change, error)                  { return manage.Change{}, nil }
func (stub) SmartOrder(string, []string, string) (manage.Change, error) { return manage.Change{}, nil }
func (stub) SetSmart(string, manage.SmartSettings) (manage.Change, error) {
	return manage.Change{}, nil
}
func (stub) SmartTakeForwards(string, []manage.ForwardRef) (manage.Change, error) {
	return manage.Change{}, nil
}
func (stub) SmartSuggest(string, bool) (manage.Change, error)           { return manage.Change{}, nil }
func (stub) SmartHistory(string, string) (web.SmartHistory, error)      { return web.SmartHistory{}, nil }
func (stub) AddForward(manage.ForwardRequest) (manage.Change, error)    { return manage.Change{}, nil }
func (stub) UpdateForward(manage.ForwardRequest) (manage.Change, error) { return manage.Change{}, nil }
func (stub) RandomPort(string) (uint16, error)                          { return 40000, nil }

func (stub) RestartTunnel(context.Context, string) error { return nil }
func (stub) MikroTik(string) (string, error)             { return "", nil }

func (stub) SetLimits(string, manage.Limits) (manage.Change, error) { return manage.Change{}, nil }
func (stub) SetLabel(string, string, string) (manage.Change, error) { return manage.Change{}, nil }
func (stub) SetPortPlan(string, string, *config.PortPlan, bool) (manage.Change, error) {
	return manage.Change{}, nil
}
func (stub) RenewPort(string, string, int, bool) (manage.Change, error) { return manage.Change{}, nil }
func (stub) PortHistory(string) (web.PortHistory, error)                { return web.PortHistory{}, nil }
func (stub) PortClients(string) (clients.Report, error)                 { return clients.Report{}, nil }
func (stub) MTR(context.Context, string, int) (manage.MTRReport, error) {
	return manage.MTRReport{}, nil
}
func (stub) Scout(context.Context, string, scout.RunOptions, manage.ScoutHooks) (scout.RunResult, error) {
	return scout.RunResult{}, nil
}
func (stub) Neoscout() *manage.Neoscout { return nil }

func (stub) Check(context.Context, manage.TunnelRequest, bool, *web.SpeedOptions) ([]bench.Result, error) {
	return nil, nil
}

func (stub) UpdateTunnel(string, manage.Settings, uint16) (manage.Change, error) {
	return manage.Change{}, nil
}
func (stub) SetDefaults(config.Defaults) error { return nil }
func (stub) ProbeMTU(context.Context, string) (web.MTUReport, error) {
	return web.MTUReport{}, nil
}
func (stub) Metrics(string, []string) (metrics.View, error)           { return metrics.View{}, nil }
func (stub) Traffic() map[string]traffic.Summary                      { return nil }
func (stub) ResetTraffic(string) error                                { return nil }
func (stub) System() (web.SystemInfo, error)                          { return web.SystemInfo{}, nil }
func (stub) Boost() error                                             { return nil }
func (stub) Backup() ([]byte, error)                                  { return nil, nil }
func (stub) SetUser(string) error                                     { return nil }
func (stub) RemoveForward(string, string) (manage.Change, error)      { return manage.Change{}, nil }
func (stub) SetNode(string, string) (manage.Change, error)            { return manage.Change{}, nil }
func (stub) TryTraffic(context.Context, string) (bench.Result, error) { return bench.Result{}, nil }
func (stub) TestTunnel(context.Context, string, web.SpeedOptions, func(string), func(string, float64)) ([]bench.Result, error) {
	return nil, nil
}
func (stub) Bench(context.Context, string, []string, web.SpeedOptions, func(string), func(string, float64), func(bench.Result)) ([]bench.Result, error) {
	return nil, nil
}
func (stub) Login(user, pass string) bool        { return user == "admin" && pass == "right-password" }
func (stub) ChangePassword(string, string) error { return nil }
func (stub) SetPanelPort(int) (string, error)    { return "", nil }
func (stub) Safely(_ string, fn func() (manage.Change, error)) (manage.Change, *web.SafeView, error) {
	ch, err := fn()
	return ch, &web.SafeView{ID: "x"}, err
}
func (stub) SafeStatus() (*web.SafeView, *safe.Outcome) { return nil, nil }
func (stub) KeepSafe(string) (*safe.Outcome, error)     { return nil, nil }
func (stub) UndoSafe(string) (*safe.Outcome, error)     { return nil, nil }

func (stub) InspectBackup([]byte) (web.BackupPreview, error)         { return web.BackupPreview{}, nil }
func (stub) Restore([]byte, string) (web.RestoreResult, error)       { return web.RestoreResult{}, nil }
func (stub) SetPeerAddress(string, string) (manage.Change, error)    { return manage.Change{}, nil }
func (stub) FetchSettings() (web.FetchView, error)                   { return web.FetchView{}, nil }
func (stub) SetFetch(config.Fetch) (manage.Change, error)            { return manage.Change{}, nil }
func (stub) TestFetch(context.Context, string) web.FetchTest         { return web.FetchTest{} }
func (stub) PanelCert(string) (web.CertView, error)                  { return web.CertView{}, nil }
func (stub) IssueCert(context.Context, string) (web.CertView, error) { return web.CertView{}, nil }
func (stub) SetCustomCert(string, string, string) (web.CertView, error) {
	return web.CertView{}, nil
}
func (stub) RemoveCert() error { return nil }

func newPanel(t *testing.T) http.Handler {
	t.Helper()
	return (&web.Server{Backend: stub{}, Path: "/secret"}).Handler()
}

func do(h http.Handler, method, path, body string, cookies []*http.Cookie, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.RemoteAddr = "203.0.113.9:5555"
	for _, c := range cookies {
		req.AddCookie(c)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func login(t *testing.T, h http.Handler) []*http.Cookie {
	t.Helper()
	rec := do(h, "POST", "/secret/api/login", `{"user":"admin","password":"right-password"}`, nil, nil)
	if rec.Code != 200 {
		t.Fatalf("login: %d %s", rec.Code, rec.Body)
	}
	return rec.Result().Cookies()
}

func TestSecretPath(t *testing.T) {
	h := newPanel(t)
	if rec := do(h, "GET", "/", "", nil, nil); rec.Code != 404 {
		t.Errorf("root: %d, want 404", rec.Code)
	}
	if rec := do(h, "GET", "/secret/", "", nil, nil); rec.Code != 200 || !strings.Contains(rec.Body.String(), "app.js") {
		t.Errorf("panel page: %d", rec.Code)
	}
	if rec := do(h, "GET", "/secret/assets/app.css", "", nil, nil); rec.Code != 200 {
		t.Errorf("assets: %d", rec.Code)
	}
}

func TestAPIRequiresLogin(t *testing.T) {
	h := newPanel(t)
	if rec := do(h, "GET", "/secret/api/overview", "", nil, nil); rec.Code != 401 {
		t.Fatalf("overview without session: %d", rec.Code)
	}
	c := login(t, h)
	if rec := do(h, "GET", "/secret/api/overview", "", c, nil); rec.Code != 200 {
		t.Fatalf("overview with session: %d", rec.Code)
	}
	// State-changing calls need the X-NeoTunnel header (CSRF guard).
	body := `{"peer":"edge","mode":"6to4"}`
	if rec := do(h, "POST", "/secret/api/tunnels", body, c, nil); rec.Code != 403 {
		t.Errorf("POST without header: %d, want 403", rec.Code)
	}
	if rec := do(h, "POST", "/secret/api/tunnels", body, c, map[string]string{"X-NeoTunnel": "1"}); rec.Code != 200 {
		t.Errorf("POST with header: %d %s", rec.Code, rec.Body)
	}
	do(h, "POST", "/secret/api/logout", "", c, map[string]string{"X-NeoTunnel": "1"})
	if rec := do(h, "GET", "/secret/api/overview", "", c, nil); rec.Code != 401 {
		t.Errorf("session survived logout: %d", rec.Code)
	}
}

func TestLoginLockout(t *testing.T) {
	h := newPanel(t)
	for i := 0; i < 5; i++ {
		if rec := do(h, "POST", "/secret/api/login", `{"user":"admin","password":"nope"}`, nil, nil); rec.Code != 401 {
			t.Fatalf("attempt %d: %d", i, rec.Code)
		}
	}
	if rec := do(h, "POST", "/secret/api/login", `{"user":"admin","password":"right-password"}`, nil, nil); rec.Code != 429 {
		t.Errorf("correct password during lockout: %d, want 429", rec.Code)
	}
}

func TestCookieFlags(t *testing.T) {
	c := login(t, newPanel(t))[0]
	if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode || c.Path != "/secret/" {
		t.Errorf("weak session cookie: %+v", c)
	}
}

// A program with an API token uses the API without a session or the
// panel's header, within its token's scope.
func TestAPIToken(t *testing.T) {
	defer func(d string) { config.Dir = d }(config.Dir)
	config.Dir = t.TempDir()
	config.Update(func(s *config.State) error { s.Panel = &config.Panel{User: "admin"}; return nil })
	h := newPanel(t)
	c := login(t, h)
	rec := do(h, "POST", "/secret/api/tokens", `{"name":"bot","scope":"ports"}`, c, map[string]string{"X-NeoTunnel": "1"})
	var made struct{ Token string }
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &made) != nil || made.Token == "" {
		t.Fatalf("make token: %d %s", rec.Code, rec.Body)
	}
	bearer := map[string]string{"Authorization": "Bearer " + made.Token}
	if rec := do(h, "GET", "/secret/api/overview", "", nil, bearer); rec.Code != 200 {
		t.Errorf("overview with a token: %d %s", rec.Code, rec.Body)
	}
	if rec := do(h, "POST", "/secret/api/forwards/renew", `{"tunnel":"t1","ports":"443","days":30}`, nil, bearer); rec.Code != 200 {
		t.Errorf("renew with a ports token: %d %s", rec.Code, rec.Body)
	}
	for _, r := range [][2]string{{"POST", "/secret/api/tunnels"}, {"GET", "/secret/api/backup"}, {"POST", "/secret/api/tokens"}, {"POST", "/secret/api/settings/password"}} {
		if rec := do(h, r[0], r[1], `{}`, nil, bearer); rec.Code != 403 {
			t.Errorf("%s %s with a ports token: %d", r[0], r[1], rec.Code)
		}
	}
	if rec := do(h, "GET", "/secret/api/overview", "", nil, map[string]string{"Authorization": "Bearer nt_wrong"}); rec.Code != 401 {
		t.Errorf("wrong token: %d", rec.Code)
	}
}

func (stub) NeoExitServers() []manage.ExitServer { return nil }
func (stub) NeoExitInstall(context.Context, string, string) (neoexit.Installed, error) {
	return neoexit.Installed{}, nil
}
func (stub) NeoExitUninstall(context.Context, string) error { return nil }
func (stub) NeoExitCall(context.Context, string, string, string, []byte) (int, []byte, error) {
	return 0, nil, nil
}
