package smart

import (
	"math"
	"testing"
	"time"

	"neotunnel/internal/config"
)

func TestHistoryRoundTrip(t *testing.T) {
	config.Dir = t.TempDir()
	now := time.Now().Truncate(time.Second)
	for i := 3; i >= 1; i-- {
		p := Point{At: now.Add(-time.Duration(i) * HistoryStep).Unix(), Active: "a", Members: map[string]MemberPoint{
			"a": {Sent: 300, Got: 297, Avg: 80, P95: 95},
			"b": {Sent: 150, Got: 150, Avg: 120, P95: 130},
		}}
		if i == 1 {
			p.Active, p.Down = "b", 30
		}
		if err := AppendPoint("de/../x", p); err != nil {
			t.Fatal(err)
		}
	}
	ps := ReadHistory("de/../x", now.Add(-24*time.Hour))
	if len(ps) != 3 {
		t.Fatalf("read %d points, want 3", len(ps))
	}
	s := Summarize(ps, []Switch{{At: now.Add(-time.Hour).Unix(), Kind: KindDown}, {At: now.Add(-48 * time.Hour).Unix(), Kind: KindBack}}, now.Add(-24*time.Hour))
	if s.Switches != 1 || s.ByKind[KindDown] != 1 {
		t.Errorf("switches %d %v, want the one in the stretch", s.Switches, s.ByKind)
	}
	if want := 100 * (1 - 30/(3*HistoryStep.Seconds())); math.Abs(s.Up-want) > 0.01 {
		t.Errorf("up %.3f, want %.3f", s.Up, want)
	}
	if s.Members[0].Name != "a" || math.Abs(s.Members[0].Share-200.0/3) > 0.01 {
		t.Errorf("members %+v: a was active 2 of 3 steps", s.Members)
	}
	if math.Abs(s.ActiveLoss-100*(6.0)/(750)) > 0.01 {
		t.Errorf("active loss %.3f", s.ActiveLoss)
	}
	PruneHistory(nil, now)
	if len(ReadHistory("de/../x", now.Add(-24*time.Hour))) != 0 {
		t.Error("history of a gone group kept")
	}
}

func TestTake(t *testing.T) {
	p := NewProbes()
	at := time.Now()
	for i, ms := range []int{10, 20, 10, 20} {
		p.Add("m", true, time.Duration(ms)*time.Millisecond, at.Add(time.Duration(i)*time.Second))
	}
	p.Add("m", false, 0, at.Add(5*time.Second))
	got := p.Take("m")
	if got.Sent != 5 || got.Got != 4 || got.Avg != 15 || got.Jitter != 10 || got.P95 != 20 {
		t.Errorf("take = %+v", got)
	}
	if again := p.Take("m"); again.Sent != 0 {
		t.Errorf("second take = %+v, want empty", again)
	}
}
