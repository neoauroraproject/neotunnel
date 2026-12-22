package manage

import (
	"strings"
	"testing"
	"time"

	"neotunnel/internal/config"
)

func TestCleanLabel(t *testing.T) {
	for _, c := range []struct{ in, id, want string }{
		{"  آلمان   هتزنر ", "germany", "آلمان هتزنر"},
		{"germany", "germany", ""}, // the ID itself: stored empty
		{"", "t1", ""},
		{"6to4 Germany #1", "t1", "6to4 Germany #1"},
	} {
		got, err := CleanLabel(c.in, c.id)
		if err != nil || got != c.want {
			t.Errorf("CleanLabel(%q) = %q, %v; want %q", c.in, got, err, c.want)
		}
	}
	if _, err := CleanLabel(strings.Repeat("ا", MaxLabel+1), "t1"); err == nil {
		t.Error("an over-long label was accepted")
	}
	if _, err := CleanLabel("a\x00b", "t1"); err == nil {
		t.Error("a control character was accepted")
	}
}

func TestCountryAndGone(t *testing.T) {
	defer func(d string) { config.Dir = d }(config.Dir)
	addrState(t, false)
	if _, err := config.Update(func(s *config.State) error {
		s.Peers[0].Country = "DE"
		s.AddGone(config.Peer{Name: "ru", PublicKey: "K"}, time.Now())
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := SetCountry("de", "nl"); err != nil {
		t.Fatal(err)
	}
	st, _ := config.Load()
	if p, _ := st.Peer("de"); p.Flag() != "NL" || p.Country != "DE" {
		t.Fatalf("flag %q (detected %q), want NL over DE", p.Flag(), p.Country)
	}
	if err := SetCountry("de", "auto"); err != nil {
		t.Fatal(err)
	}
	st, _ = config.Load()
	if p, _ := st.Peer("de"); p.Flag() != "DE" {
		t.Fatalf("after auto the flag is %q, want the detected DE", p.Flag())
	}
	if SetCountry("de", "Germany") == nil || SetCountry("nobody", "DE") == nil {
		t.Fatal("a bad country or an unknown server was accepted")
	}
	if err := SetCountry("", "ir"); err != nil {
		t.Fatal(err)
	}
	if st, _ = config.Load(); st.Flag() != "IR" {
		t.Fatalf("this server's flag is %q, want IR", st.Flag())
	}
	if err := DismissGone("ru"); err != nil {
		t.Fatal(err)
	}
	if st, _ = config.Load(); len(st.Gone) != 0 {
		t.Fatalf("the removed server still waits: %v", st.Gone)
	}
	if DismissGone("ru") == nil {
		t.Fatal("dismissing twice gave no error")
	}
}
