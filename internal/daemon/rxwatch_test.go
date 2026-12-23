package daemon

import (
	"testing"
	"time"
)

func TestRxWatchBusy(t *testing.T) {
	var rx, tx uint64
	w := newRxWatch()
	w.read = func(string) (uint64, uint64, bool) { return rx, tx, true }
	t0 := time.Unix(1000, 0)
	if w.busy("nt-a", t0) {
		t.Fatal("busy on the first look")
	}
	// 2 MB in 8 s: 2 Mbit/s.
	rx += 2e6
	if !w.busy("nt-a", t0.Add(8*time.Second)) {
		t.Fatal("2 Mbit/s not busy")
	}
	// Probes and keepalives only: 2 KB in 8 s.
	rx += 2000
	if w.busy("nt-a", t0.Add(16*time.Second)) {
		t.Fatal("keepalives counted as traffic")
	}
	// Probes every 200 ms measure from a mark at least rxSpan old.
	t1 := t0.Add(16 * time.Second)
	for i := 1; i <= 5; i++ {
		rx += 50000 // 2 Mbit/s
		if !w.busy("nt-a", t1.Add(time.Duration(i)*200*time.Millisecond)) {
			t.Fatalf("probe %d: 2 Mbit/s not busy", i)
		}
	}
	// A counter that went back (the interface was remade) starts over.
	rx = 10
	if w.busy("nt-a", t1.Add(5*time.Second)) {
		t.Fatal("busy after the counter reset")
	}
	// An old mark says nothing about now.
	rx += 1e9
	if w.busy("nt-a", t1.Add(5*time.Minute)) {
		t.Fatal("busy from a stale mark")
	}
}

func TestCrowded(t *testing.T) {
	busy := round{name: "active", path: "de", sent: 5, got: 3, rx: true}
	fine := round{name: "active", path: "de", sent: 5, got: 5, rx: true}
	for _, c := range []struct {
		what string
		r, o round
		want bool
	}{
		{"loses probes beside a busy tunnel that does too", round{name: "wg", path: "de", sent: 5, got: 2}, busy, true},
		{"loses probes, the busy one doesn't: throttled", round{name: "wg", path: "de", sent: 5, got: 2}, fine, false},
		{"nothing comes back, nor for a busy one", round{name: "wg", path: "de", sent: 5}, busy, true},
		{"nothing comes back, a busy one is fine: blocked", round{name: "wg", path: "de", sent: 5}, fine, false},
		{"another server", round{name: "wg", path: "nl", sent: 5, got: 2}, busy, false},
		{"busy itself", round{name: "wg", path: "de", sent: 5, got: 2, tx: true}, fine, true},
		{"idle server", round{name: "wg", path: "de", sent: 5, got: 2}, round{name: "active", path: "de", sent: 5, got: 2}, false},
	} {
		if got := crowded(c.r, []round{c.r, c.o}); got != c.want {
			t.Errorf("%s: %v", c.what, got)
		}
	}
}

func TestRestartGapGrows(t *testing.T) {
	for n, want := range map[int]time.Duration{0: restartGap, 1: restartGap, 2: 2 * restartGap, 4: 8 * restartGap, 40: restartGapMax} {
		if got := gapAfter(n); got != want {
			t.Errorf("after %d restarts: %v, want %v", n, got, want)
		}
	}
}
