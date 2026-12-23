package daemon

import (
	"sync"
	"time"

	"neotunnel/internal/engine"
)

// A tunnel that receives users' traffic works, whatever its probes say:
// when that traffic fills the path, probes are lost in the queue with
// everything else in excess, and a tunnel restarted or left for that
// drops every connection it carries (UDP and raw tunnels do; TCP ones
// resend their probes, so they looked like the only ones that stay up).

const (
	// busyBps is the receive rate from which a tunnel counts as carrying
	// traffic: well above probes and keepalives.
	busyBps = 1e6
	// rxSpan is the shortest time a rate is worked out over; rxStale, the
	// longest (an older mark says nothing about now).
	rxSpan  = 2 * time.Second
	rxStale = time.Minute
)

// rxWatch follows interfaces' received bytes between calls.
type rxWatch struct {
	mu   sync.Mutex
	last map[string]rxMark
	// read gives an interface's received and sent bytes (engine.State by
	// default).
	read func(dev string) (rx, tx uint64, ok bool)
}

type rxMark struct {
	at     time.Time
	rx, tx uint64
}

func newRxWatch() *rxWatch {
	return &rxWatch{last: map[string]rxMark{}, read: func(dev string) (uint64, uint64, bool) {
		ls := engine.State(dev)
		return ls.RxBytes, ls.TxBytes, ls.Exists
	}}
}

// busy reports whether dev has received at least busyBps since its mark,
// and moves the mark on once rxSpan has passed (so probes every fraction
// of a second still measure over a few seconds).
func (w *rxWatch) busy(dev string, now time.Time) bool {
	rx, _ := w.load(dev, now)
	return rx
}

// load is busy for each direction: receiving, and sending.
func (w *rxWatch) load(dev string, now time.Time) (rxBusy, txBusy bool) {
	rx, tx, ok := w.read(dev)
	w.mu.Lock()
	defer w.mu.Unlock()
	if !ok {
		delete(w.last, dev)
		return false, false
	}
	m, seen := w.last[dev]
	dt := now.Sub(m.at)
	if !seen || rx < m.rx || tx < m.tx || dt > rxStale {
		w.last[dev] = rxMark{now, rx, tx}
		return false, false
	}
	if dt >= rxSpan {
		w.last[dev] = rxMark{now, rx, tx}
	}
	if dt <= 0 {
		return false, false
	}
	least := busyBps * dt.Seconds() / 8
	return float64(rx-m.rx) >= least, float64(tx-m.tx) >= least
}

// forget drops interfaces not in keep.
func (w *rxWatch) forget(keep map[string]bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for d := range w.last {
		if !keep[d] {
			delete(w.last, d)
		}
	}
}
