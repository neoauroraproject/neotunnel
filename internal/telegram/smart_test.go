package telegram

import (
	"strings"
	"testing"
	"time"

	"neotunnel/internal/config"
	"neotunnel/internal/smart"
)

func TestSmartReport(t *testing.T) {
	config.Dir = t.TempDir()
	st := &config.State{Self: "ir", Smart: []config.Smart{{Name: "de", Label: "آلمان", Nodes: [2]string{"ir", "de1"}, Members: []string{"g1", "s1"}}},
		Tunnels: []config.Tunnel{{Name: "g1", Kind: config.KindGRE}, {Name: "s1", Kind: config.KindSIT, Label: "شش‌به‌چهار"}}}
	now := time.Now()
	for i, a := range []string{"g1", "g1", "s1"} {
		p := smart.Point{At: now.Add(-time.Duration(3-i) * smart.HistoryStep).Unix(), Active: a, Members: map[string]smart.MemberPoint{a: {Sent: 100, Got: 99, Avg: 82}}}
		if i == 2 {
			p.Down = 4
		}
		if err := smart.AppendPoint("de", p); err != nil {
			t.Fatal(err)
		}
	}
	smart.Save(smart.States{"de": {Active: "s1", Switches: []smart.Switch{{At: now.Add(-6 * time.Minute).Unix(), From: "g1", To: "s1", Kind: smart.KindDown}}}})
	got := smartReport(st, "24h")
	for _, want := range []string{"آلمان", "1 جابه‌جایی (1 قطعی)", "4 ثانیه قطع", "پینگ 82 ms", "افت 1.0٪", "GRE 67٪", "شش‌به‌چهار 33٪"} {
		if !strings.Contains(got, want) {
			t.Errorf("report lacks %q:\n%s", want, got)
		}
	}
	if r, ok := autoSmartReport(st, config.Telegram{}); !ok || r.Every != "weekly" {
		t.Errorf("no weekly smart report without one set up")
	}
	if _, ok := autoSmartReport(st, config.Telegram{Reports: []config.TelegramReport{{Every: "weekly"}}}); ok {
		t.Errorf("weekly smart report beside a weekly report")
	}
	if _, ok := autoSmartReport(st, config.Telegram{Mute: []string{"smart"}}); ok {
		t.Errorf("weekly smart report while smart alerts are muted")
	}
}
