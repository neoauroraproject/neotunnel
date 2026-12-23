package probe

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"net"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"neotunnel/internal/health"
)

type LatencyResult struct {
	Sent, Received int
	Min, Avg, Max  time.Duration
	P95            time.Duration
	Jitter         time.Duration // mean difference between consecutive RTTs
}

func (r LatencyResult) Loss() float64 {
	if r.Sent == 0 {
		return 0
	}
	return 100 * float64(r.Sent-r.Received) / float64(r.Sent)
}

// UDP packet: token(16) | seq(4) | sent unix-nanos(8) | padding
const udpHeader = tokenLen + 12

// Latency sends count probes of size bytes, interval apart, and waits up to
// timeout after the last one for stragglers.
func Latency(ctx context.Context, addr string, tok Token, count int, interval time.Duration, size int) (LatencyResult, error) {
	if size < udpHeader {
		size = udpHeader
	}
	c, err := net.Dial("udp", addr)
	if err != nil {
		return LatencyResult{}, err
	}
	defer c.Close()

	rtts := make([]time.Duration, count)
	got := make([]bool, count)
	var mu sync.Mutex
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 65536)
		for {
			n, err := c.Read(buf)
			if err != nil {
				return
			}
			if n < udpHeader {
				continue
			}
			seq := int(binary.BigEndian.Uint32(buf[tokenLen:]))
			sent := int64(binary.BigEndian.Uint64(buf[tokenLen+4:]))
			if seq >= 0 && seq < count {
				mu.Lock()
				if !got[seq] {
					got[seq] = true
					rtts[seq] = time.Duration(time.Now().UnixNano() - sent)
				}
				mu.Unlock()
			}
		}
	}()

	pkt := make([]byte, size)
	copy(pkt, tok[:])
	t := time.NewTicker(interval)
	defer t.Stop()
	sent := 0
	for i := 0; i < count; i++ {
		binary.BigEndian.PutUint32(pkt[tokenLen:], uint32(i))
		binary.BigEndian.PutUint64(pkt[tokenLen+4:], uint64(time.Now().UnixNano()))
		if _, err := c.Write(pkt); err == nil {
			sent++
		}
		select {
		case <-ctx.Done():
			c.Close()
			<-done
			return LatencyResult{}, ctx.Err()
		case <-t.C:
		}
	}
	// Wait for stragglers: at least 1s, or 3x the slowest RTT seen.
	wait := time.Second
	mu.Lock()
	for i, ok := range got {
		if ok && 3*rtts[i] > wait {
			wait = 3 * rtts[i]
		}
	}
	mu.Unlock()
	time.Sleep(min(wait, 3*time.Second))
	c.Close()
	<-done

	var seq []time.Duration
	for i := range got {
		if got[i] {
			seq = append(seq, rtts[i])
		}
	}
	r := summarize(sent, seq)
	if r.Received == 0 {
		return r, fmt.Errorf("no replies from %s (tunnel down or port blocked)", addr)
	}
	return r, nil
}

// PingLatency measures latency where there is no UDP to send probes on (a
// connection tunnel): count round trips by ping, interval apart, one at a
// time. A ping that fails counts as lost.
func PingLatency(ctx context.Context, ping func() (time.Duration, error), count int, interval time.Duration) (LatencyResult, error) {
	var seq []time.Duration
	var last error
	t := time.NewTicker(interval)
	defer t.Stop()
	for i := 0; i < count; i++ {
		if d, err := ping(); err == nil {
			seq = append(seq, d)
		} else {
			last = err
		}
		select {
		case <-ctx.Done():
			return LatencyResult{}, ctx.Err()
		case <-t.C:
		}
	}
	r := summarize(count, seq)
	if r.Received == 0 {
		return r, fmt.Errorf("no replies: %v", last)
	}
	return r, nil
}

// summarize is the result of sent probes whose round trips were seq, in
// the order they were sent.
func summarize(sent int, seq []time.Duration) LatencyResult {
	r := LatencyResult{Sent: sent, Received: len(seq)}
	if len(seq) == 0 {
		return r
	}
	var sum, jsum time.Duration
	for i, d := range seq {
		sum += d
		if i > 0 {
			jsum += time.Duration(math.Abs(float64(d - seq[i-1])))
		}
	}
	r.Avg = sum / time.Duration(len(seq))
	if len(seq) > 1 {
		r.Jitter = jsum / time.Duration(len(seq)-1)
	}
	sorted := append([]time.Duration(nil), seq...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	r.Min, r.Max = sorted[0], sorted[len(sorted)-1]
	r.P95 = sorted[int(math.Ceil(0.95*float64(len(sorted))))-1]
	return r
}

type Direction byte

const (
	Upload   Direction = 'U' // this node -> peer
	Download Direction = 'D' // peer -> this node
)

// Bandwidth runs streams parallel TCP connections for d and returns bits/s.
func Bandwidth(ctx context.Context, addr string, tok Token, dir Direction, d time.Duration, streams int) (float64, error) {
	return BandwidthLive(ctx, addr, tok, dir, d, streams, nil)
}

// BandwidthLive is Bandwidth that also reports the current rate (bits/s,
// over the last second) while it runs.
//
// The result leaves out the start of the run: TCP needs a number of round
// trips to open its window, and on a long path that ramp would pull the
// average far below what the link carries once it is up to speed. Uploads
// count the bytes the far end acknowledged where the kernel tells (Linux),
// not the bytes written: the first writes only fill socket buffers, which
// made the live rate jump high and then fall.
func BandwidthLive(ctx context.Context, addr string, tok Token, dir Direction, d time.Duration, streams int, report func(bps float64)) (float64, error) {
	dial := func(ctx context.Context) (net.Conn, error) {
		var dl net.Dialer
		return dl.DialContext(ctx, "tcp", addr)
	}
	return bandwidth(ctx, dial, false, tok, dir, d, streams, report)
}

// Dial opens one connection to a probe server.
type Dial func(ctx context.Context) (net.Conn, error)

// BandwidthOver is BandwidthLive on connections dial opens to the far probe
// server: the streams of a connection tunnel. A stream's write returns once
// its frame is on the session's socket, which keeps little unsent, so an
// upload counts the bytes written once the run is past its start.
func BandwidthOver(ctx context.Context, dial Dial, tok Token, dir Direction, d time.Duration, streams int, report func(bps float64)) (float64, error) {
	return bandwidth(ctx, dial, true, tok, dir, d, streams, report)
}

func bandwidth(ctx context.Context, dial Dial, written bool, tok Token, dir Direction, d time.Duration, streams int, report func(bps float64)) (float64, error) {
	if streams < 1 {
		streams = 1
	}
	// The test fills the tunnel on purpose; the loss it causes must not
	// make the daemon restart the tunnel or move its forwards.
	health.QuietFor(d + 30*time.Second)
	m := &meter{dir: dir, written: written}
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		total int64
		first error
	)
	start := time.Now()
	for i := 0; i < streams; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, err := stream(ctx, dial, tok, dir, d, m)
			mu.Lock()
			defer mu.Unlock()
			total += n
			if err != nil && first == nil {
				first = err
			}
		}()
	}
	finished := make(chan struct{})
	go func() { wg.Wait(); close(finished) }()

	// Sample what was delivered five times a second until the run ends.
	samples := []sample{{0, start}}
	t := time.NewTicker(200 * time.Millisecond)
	end := start.Add(d)
sampling:
	for {
		select {
		case <-finished:
			break sampling
		case now := <-t.C:
			if now.After(end) {
				break sampling
			}
			samples = append(samples, sample{m.delivered(), now})
			if report != nil {
				a, b := samples[max(0, len(samples)-6)], samples[len(samples)-1]
				report(float64(b.n-a.n) * 8 / b.at.Sub(a.at).Seconds())
			}
		}
	}
	t.Stop()
	<-finished
	if dir == Download || m.exact || m.written {
		if after, ok := stalled(samples, d); ok {
			return 0, &StallError{After: after, Bytes: samples[len(samples)-1].n}
		}
	}
	if total == 0 {
		if first == nil {
			first = fmt.Errorf("no data transferred")
		}
		return 0, first
	}
	rate := float64(total*8) / time.Since(start).Seconds()
	if steady, ok := steadyRate(samples, start.Add(Warmup(d))); ok && (dir == Download || m.exact || m.written) {
		rate = steady
	}
	if report != nil {
		report(rate)
	}
	return rate, nil
}

// StallError is a run whose data stood still before its end: something on
// the way lets a tunnel's pings through but cuts its traffic off.
type StallError struct {
	After time.Duration // when the last data moved
	Bytes int64         // what had moved by then
}

func (e *StallError) Error() string {
	return fmt.Sprintf("traffic stops: pings pass, but data stood still after %.1f s (%d kB moved)", e.After.Seconds(), e.Bytes/1000)
}

// stalled reports whether nothing moved in the last part of a run of length
// d (half of it, at most 3 s), and when the last data did.
func stalled(s []sample, d time.Duration) (time.Duration, bool) {
	if d < 2*time.Second || len(s) < 2 {
		return 0, false
	}
	last := s[len(s)-1]
	i := len(s) - 1
	for i > 0 && s[i-1].n == last.n {
		i--
	}
	if last.at.Sub(s[i].at) < min(3*time.Second, d/2) {
		return 0, false
	}
	return s[i].at.Sub(s[0].at), true
}

// Warmup is the start of a run of length d that its result leaves out.
func Warmup(d time.Duration) time.Duration { return min(3*time.Second, d/4) }

type sample struct {
	n  int64
	at time.Time
}

// steadyRate is the rate between the first sample at or after from and the
// last one, if they span at least a second.
func steadyRate(s []sample, from time.Time) (float64, bool) {
	i := 0
	for i < len(s) && s[i].at.Before(from) {
		i++
	}
	if i >= len(s) {
		return 0, false
	}
	a, b := s[i], s[len(s)-1]
	span := b.at.Sub(a.at).Seconds()
	if span < 1 || b.n <= a.n {
		return 0, false
	}
	return float64(b.n-a.n) * 8 / span, true
}

// meter counts what a run has delivered so far, over all its streams.
type meter struct {
	dir   Direction
	moved atomic.Int64 // bytes written (upload) or read (download)
	mu    sync.Mutex
	conns []*counted
	exact bool // the kernel reports acknowledged bytes
	// written: the bytes written are close to what arrived (see
	// BandwidthOver).
	written bool
}

type counted struct {
	c     net.Conn
	acked uint64
}

func (m *meter) track(c net.Conn) {
	m.mu.Lock()
	m.conns = append(m.conns, &counted{c: c})
	m.mu.Unlock()
}

// delivered is the bytes that reached the receiver: the bytes read for a
// download; for an upload the acknowledged bytes, or the written ones where
// the kernel can't tell.
func (m *meter) delivered() int64 {
	if m.dir == Download || m.written {
		return m.moved.Load()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var sum uint64
	for _, k := range m.conns {
		// A closed connection keeps the count it had.
		if n, ok := acked(k.c); ok {
			k.acked, m.exact = n, true
		}
		sum += k.acked
	}
	if !m.exact {
		return m.moved.Load()
	}
	return int64(sum)
}

func stream(ctx context.Context, dial Dial, tok Token, dir Direction, d time.Duration, m *meter) (int64, error) {
	dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	c, err := dial(dctx)
	cancel()
	if err != nil {
		return 0, err
	}
	defer c.Close()
	go func() { <-ctx.Done(); c.Close() }()
	m.track(c)

	hdr := make([]byte, tokenLen+5)
	copy(hdr, tok[:])
	hdr[tokenLen] = byte(dir)
	binary.BigEndian.PutUint32(hdr[tokenLen+1:], uint32(d.Milliseconds()))
	if _, err := c.Write(hdr); err != nil {
		return 0, err
	}
	switch dir {
	case Upload:
		buf := make([]byte, 128<<10)
		rand.Read(buf)
		deadline := time.Now().Add(d)
		c.SetWriteDeadline(deadline.Add(2 * time.Second))
		for time.Now().Before(deadline) {
			n, err := c.Write(buf)
			m.moved.Add(int64(n))
			if err != nil {
				break
			}
		}
		if cw, ok := c.(interface{ CloseWrite() error }); ok {
			cw.CloseWrite()
		}
		c.SetReadDeadline(time.Now().Add(10 * time.Second))
		var out [8]byte
		if _, err := io.ReadFull(c, out[:]); err != nil {
			return 0, fmt.Errorf("upload result: %w", err)
		}
		return int64(binary.BigEndian.Uint64(out[:])), nil
	default:
		c.SetReadDeadline(time.Now().Add(d + 5*time.Second))
		buf := make([]byte, 128<<10)
		var n int64
		for {
			k, err := c.Read(buf)
			n += int64(k)
			m.moved.Add(int64(k))
			if err != nil {
				if n > 0 || err == io.EOF {
					err = nil
				}
				return n, err
			}
		}
	}
}
