package probe

import (
	"testing"
	"time"
)

func TestSteadyRateLeavesOutTheRamp(t *testing.T) {
	t0 := time.Unix(1000, 0)
	// 1 MB in the first second (slow start), then 10 MB/s for four seconds.
	s := []sample{{0, t0}, {1e6, t0.Add(time.Second)}}
	for i := 1; i <= 4; i++ {
		s = append(s, sample{1e6 + int64(i)*10e6, t0.Add(time.Duration(1+i) * time.Second)})
	}
	got, ok := steadyRate(s, t0.Add(Warmup(5*time.Second)))
	if !ok || got != 80e6 {
		t.Fatalf("steady rate %v (%v), want 80 Mbit/s", got, ok)
	}
	if _, ok := steadyRate(s[:2], t0.Add(time.Second)); ok {
		t.Fatal("a span under a second gave a rate")
	}
	if Warmup(10*time.Second) != 2500*time.Millisecond || Warmup(30*time.Second) != 3*time.Second {
		t.Fatal("warm-up is a quarter of the run, at most 3 s")
	}
}

func TestStalled(t *testing.T) {
	run := func(until, d time.Duration) []sample {
		var s []sample
		t0 := time.Unix(1000, 0)
		for at := time.Duration(0); at <= d; at += 200 * time.Millisecond {
			s = append(s, sample{int64(min(at, until) / time.Millisecond), t0.Add(at)})
		}
		return s
	}
	for _, c := range []struct {
		until, d time.Duration
		want     bool
	}{
		{time.Second, 4 * time.Second, true},      // pings, then a cut
		{0, 4 * time.Second, true},                // nothing at all
		{4 * time.Second, 4 * time.Second, false}, // to the end
		{3 * time.Second, 4 * time.Second, false}, // a pause at the end
		{8 * time.Second, 10 * time.Second, false},
		{2 * time.Second, 10 * time.Second, true},
	} {
		after, got := stalled(run(c.until, c.d), c.d)
		if got != c.want || got && after != c.until {
			t.Errorf("data until %v of %v: stalled %v after %v", c.until, c.d, got, after)
		}
	}
}
