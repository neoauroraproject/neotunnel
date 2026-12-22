package daemon

import (
	"testing"
	"time"
)

func TestRxWatchBusy(t *testing.T) {
	var rx uint64
	w := newRxWatch()
	w.read = func(string) (uint64, bool) { return rx, true }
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
