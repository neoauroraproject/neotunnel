package obfs

import (
	"encoding/binary"
	"net/netip"
	"sync"
	"time"
)

// The FakeTCP carrier's segments never travel in fragments, so one larger
// than the path takes is lost: pings pass and nothing else does. Each end
// therefore looks for the largest segment that arrives, with datagrams of
// its own that the far end answers. An older far end ignores them; the size
// ping found is used then. A datagram that still doesn't fit (the tunnel's
// MTU is set by hand, or can't be smaller for IPv6) goes in two segments.

const (
	typePathProbe = 4 // id(2) size(2), then zeros up to size
	typePathReply = 5 // id(2) size(2)

	pathMax   = 1500
	pathMin   = 1280
	pathTries = 4
	pathGap   = 100 * time.Millisecond
	pathWait  = 1200 * time.Millisecond
	// pathEvery is how often the size found is checked, or looked for again
	// when nothing answered; every pathGrow-th time a larger one is tried.
	pathEvery = time.Minute
	pathGrow  = 10
)

// OnPathMTU is called with the size of the largest IP packet that reaches
// remote inside the FakeTCP carrier. Set it before starting links.
var OnPathMTU func(remote netip.Addr, mtu int)

type pathProbe struct {
	mu     sync.Mutex
	id     uint16
	answer chan struct{} // the running probe was answered
}

func (p *pathProbe) init() { p.answer = make(chan struct{}, 1) }

// pathOverhead is what an IP packet of the carrier has around a probe.
func (l *Link) pathOverhead() int {
	ip := 20
	if l.cfg.Remote.Addr().Unmap().Is6() {
		ip = 40
	}
	return ip + FakeTCPOverhead + Overhead
}

// probePath keeps the path measured while the link runs.
func (l *Link) probePath() {
	defer l.wg.Done()
	last := 0
	for round := 0; ; round++ {
		for !l.fake.ready() {
			if !l.pause(200 * time.Millisecond) {
				return
			}
		}
		if last > 0 && round%pathGrow != 0 && l.passes(last) {
			if !l.pause(pathEvery) {
				return
			}
			continue
		}
		m := searchPath(l.passes)
		if m > 0 && m < last {
			m = searchPath(l.passes) // smaller than before: loss, perhaps
		}
		if l.closed() {
			return
		}
		if m > 0 {
			last = m
			l.fake.setPath(m)
			if OnPathMTU != nil {
				OnPathMTU(l.cfg.Remote.Addr().Unmap(), m)
			}
		}
		if !l.pause(pathEvery) {
			return
		}
	}
}

// searchPath finds the largest size that passes, 0 when not even pathMin
// does (the far end doesn't answer probes).
func searchPath(passes func(size int) bool) int {
	if passes(pathMax) {
		return pathMax
	}
	if !passes(pathMin) {
		return 0
	}
	lo, hi := pathMin, pathMax
	for hi-lo > 1 {
		if mid := (lo + hi) / 2; passes(mid) {
			lo = mid
		} else {
			hi = mid
		}
	}
	return lo
}

// passes reports whether an IP packet of size bytes gets to the far end.
func (l *Link) passes(size int) bool {
	l.path.mu.Lock()
	l.path.id++
	id := l.path.id
	select {
	case <-l.path.answer:
	default:
	}
	l.path.mu.Unlock()
	pkt := make([]byte, size-l.pathOverhead())
	binary.BigEndian.PutUint16(pkt, id)
	binary.BigEndian.PutUint16(pkt[2:], uint16(size))
	buf := make([]byte, l.pre+l.codec.room(len(pkt)))
	for i := range pathTries {
		d := l.codec.sealPad(buf[l.pre:], typePathProbe, pkt, uint32(time.Now().Unix()), l.codec.next(), 0)
		if l.fake.ready() {
			l.fake.sendProbe(buf, len(d), *l.peer.Load())
		}
		wait := pathGap
		if i == pathTries-1 {
			wait = pathWait
		}
		t := time.NewTimer(wait)
		select {
		case <-l.path.answer:
			t.Stop()
			return true
		case <-l.done:
			t.Stop()
			return false
		case <-t.C:
		}
	}
	return false
}

// pathDatagram answers a probe, or takes the answer to one of ours.
func (l *Link) pathDatagram(typ byte, pkt []byte) {
	if l.fake == nil || len(pkt) < 4 {
		return
	}
	if typ == typePathProbe {
		l.send(typePathReply, pkt[:4], make([]byte, l.pre+l.codec.room(4)))
		return
	}
	l.path.mu.Lock()
	defer l.path.mu.Unlock()
	if binary.BigEndian.Uint16(pkt) == l.path.id {
		select {
		case l.path.answer <- struct{}{}:
		default:
		}
	}
}

// pause waits d; false when the link closed.
func (l *Link) pause(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-l.done:
		return false
	case <-t.C:
		return true
	}
}
