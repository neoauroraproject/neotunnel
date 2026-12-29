package scout

import (
	"context"
	"errors"
	"math/rand/v2"
	"net"
	"os"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"
)

// RunOptions tune a run.
type RunOptions struct {
	// PerMethod is how long each method transfers; the methods run in
	// parallel, first the packets and then the TCP streams, so the suite
	// takes about twice this long.
	PerMethod time.Duration
	// FrameSize is the size of each frame's bytes (header plus padding).
	FrameSize int
	// Only limits the run to these method names (empty = all).
	Only []string
	// maxFrames stops a method after this many frames (0 = until
	// PerMethod is over); Wait knocks with it.
	maxFrames uint32
}

// dialTimeout is how long a TCP method may take to connect.
func (o RunOptions) dialTimeout() time.Duration {
	if o.maxFrames > 0 {
		return o.PerMethod
	}
	return 5 * time.Second
}

func (o *RunOptions) fill() {
	if o.PerMethod <= 0 {
		o.PerMethod = 2 * time.Second
	}
	if o.FrameSize < HeaderLen {
		o.FrameSize = 1200
	}
}

// packetEvery paces the UDP and raw methods. They measure what arrives, not
// speed, and must not drown each other.
const packetEvery = 10 * time.Millisecond

// grace is how long replies may still come after the last packet.
const grace = 400 * time.Millisecond

// clientView is what the initiator learns about a method from its own
// side: the replies it got back, the highest received-count a reply
// reported (the far end confirming our frames over the return path), and
// the bytes and timing for speed.
type clientView struct {
	mu        sync.Mutex
	sent      uint32
	down      uint32
	farAck    uint32
	rxBytes   uint64
	firstRTT  time.Duration
	lastReply time.Time
	start     time.Time
	err       string
}

// got records a verified reply of n bytes.
func (v *clientView) got(f Frame, n int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.lastReply = time.Now()
	v.down++
	v.rxBytes += uint64(n)
	if v.down == 1 {
		v.firstRTT = v.lastReply.Sub(v.start)
	}
	v.farAck = max(v.farAck, f.Acked)
}

// Run tests every method (or those in opts.Only) from this server to the
// peer at peerIP. report, when not nil, pulls the responder's tally over
// the agent channel so uploads are known even when the return path is
// filtered. The raw-IP methods run when this is a Linux build with the
// privilege to open raw sockets; otherwise they are skipped.
func Run(ctx context.Context, peerIP string, run RunID, key Key, opts RunOptions, report func() (Report, error)) RunResult {
	opts.fill()
	res := RunResult{Run: run.String(), PeerIP: peerIP, Started: time.Now()}
	seal := newSealer(run, key)

	var methods []Method
	for _, m := range Catalog {
		if len(opts.Only) == 0 || slices.Contains(opts.Only, m.Name) {
			methods = append(methods, m)
		}
	}
	views := make([]*clientView, len(methods))
	for i := range views {
		views[i] = &clientView{}
	}
	// all runs the methods pick chooses, at once.
	all := func(raw rawTester, pick func(i int) (Method, bool)) {
		var wg sync.WaitGroup
		for i := range methods {
			if m, ok := pick(i); ok {
				wg.Add(1)
				go func() {
					defer wg.Done()
					runMethod(ctx, peerIP, seal, m, opts, raw, views[i])
				}()
			}
		}
		wg.Wait()
	}

	// Packets first, on a quiet path: the streams fill the line, and what
	// got lost to that would look like filtering.
	raw, _ := newRawTester(peerIP, seal)
	all(raw, func(i int) (Method, bool) { return methods[i], methods[i].Cat != CatTCP })
	if raw != nil {
		raw.Close()
	}
	all(nil, func(i int) (Method, bool) { return methods[i], methods[i].Cat == CatTCP })

	// The far end's own tally: over the agent when we have it, else in-band
	// over a TCP method that got through.
	var rep Report
	alt := map[int]int{}
	pull := func(role byte) {
		if ctx.Err() != nil {
			return
		}
		if report != nil {
			if r, err := report(); err == nil {
				rep, res.Tallied = r, true
				return
			}
		}
		for i, m := range methods {
			if m.Cat != CatTCP || views[i].down == 0 {
				continue
			}
			if p := alt[i]; p != 0 {
				m.Port = p
			}
			if r, err := fetchReport(ctx, peerIP, seal, m, role); err == nil {
				rep, res.Tallied = r, true
				return
			}
		}
	}
	pull(RolePeek)

	// A port another program has over there, and whose connections did not
	// reach the responder: once more, on its stand-in.
	for i, m := range methods {
		if p := rep.Ports[portName(m.Cat, m.Port)]; p != 0 && m.Cat == CatTCP && views[i].down == 0 {
			alt[i] = p
			views[i] = &clientView{}
		}
	}
	if len(alt) > 0 {
		all(nil, func(i int) (Method, bool) {
			m := methods[i]
			m.Port = alt[i]
			return m, m.Port != 0
		})
	}
	pull(RoleReport)

	res.Methods = make([]MethodResult, len(methods))
	for i, m := range methods {
		v, name := views[i], portName(m.Cat, m.Port)
		mr := MethodResult{Name: m.Name, Title: m.Title, Label: m.Label, Cat: m.Cat, Port: m.Port, Proto: m.Proto, Build: m.Build, Err: v.err,
			Sent: v.sent, DownCount: v.down, Down: v.down > 0, Taken: slices.Contains(rep.Taken, name)}
		// Upload: the far end's own tally if we have it, else what its
		// replies carried back.
		mr.UpCount = v.farAck
		if s, ok := rep.Seen[m.Name]; ok {
			mr.UpCount = s.Count
		}
		mr.Up = mr.UpCount > 0
		if alt[i] != 0 && (mr.Up || mr.Down) {
			mr.Alt = alt[i]
		}
		if mr.Taken { // a tunnel can't have that port either
			mr.Build.Port = mr.Alt
		}
		// Durable: replies were still arriving in the last third.
		mr.Durable = v.down > 0 && v.lastReply.After(v.start.Add(opts.PerMethod*2/3))
		if v.down > 0 {
			mr.RTTms = float64(v.firstRTT.Microseconds()) / 1000
		}
		if m.Cat == CatTCP {
			if v.down > 4 {
				mr.Mbps = float64(v.rxBytes*8) / 1e6 / opts.PerMethod.Seconds()
			}
		} else if v.sent > 0 {
			mr.Lossy = mr.Down && float64(v.down) < 0.8*float64(v.sent)
		}
		// Another program holds this port over there: whatever answered was
		// not the responder, so the method says nothing about the path.
		if mr.Skipped = !mr.Up && !mr.Down && slices.Contains(rep.Busy, name); mr.Skipped {
			mr.Err = ""
		}
		mr.grade()
		res.Methods[i] = mr
	}
	res.pickBest()
	res.Took = time.Since(res.Started).Seconds()
	return res
}

func (r *RunResult) pickBest() {
	var best *MethodResult
	for i := range r.Methods {
		m := &r.Methods[i]
		if m.Build.Mode == "" || m.Grade < GradeStable {
			continue
		}
		if best == nil || best.Lossy && !m.Lossy ||
			best.Lossy == m.Lossy && (m.Grade > best.Grade || m.Grade == best.Grade && m.Mbps > best.Mbps) {
			best = m
		}
	}
	if best != nil {
		r.Best = best.Name
	}
}

// runMethod transfers one method for opts.PerMethod and records in v what
// the initiator saw.
func runMethod(ctx context.Context, peerIP string, s *sealer, m Method, opts RunOptions, raw rawTester, v *clientView) {
	v.start = time.Now()
	switch {
	case m.Cat == CatTCP:
		runTCP(ctx, peerIP, s, m, opts, v)
	case m.Cat == CatUDP:
		runUDP(ctx, peerIP, s, m, opts, v)
	case raw == nil:
		v.err = "نیاز به لینوکس، root و IPv4 دارد"
	default:
		if err := raw.probe(ctx, m, opts, v); err != nil {
			v.err = err.Error()
		}
	}
}

// dialTest connects from one of the test's source ports, so the responder
// can tell the connection from others to the same port.
func dialTest(ctx context.Context, addr string, timeout time.Duration) (net.Conn, error) {
	var err error
	for range 8 {
		var c net.Conn
		d := net.Dialer{Timeout: timeout, LocalAddr: &net.TCPAddr{Port: testPortFrom + rand.IntN(testPortTo-testPortFrom+1)}}
		if c, err = d.DialContext(ctx, "tcp", addr); err == nil {
			return c, nil
		}
		var se *os.SyscallError // the source port is in use
		if !errors.As(err, &se) || se.Syscall != "bind" && se.Syscall != "connect" || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) {
			break
		}
	}
	return nil, err
}

func runTCP(ctx context.Context, peerIP string, s *sealer, m Method, opts RunOptions, v *clientView) {
	c, err := dialTest(ctx, net.JoinHostPort(peerIP, strconv.Itoa(m.Port)), opts.dialTimeout())
	if err != nil {
		v.err = err.Error()
		return
	}
	defer c.Close()
	v.start = time.Now()
	deadline := v.start.Add(opts.PerMethod)
	c.SetDeadline(deadline)
	t := newStream(c, s)
	if err := t.dial(m); err != nil {
		v.err = err.Error()
		return
	}

	// Read replies while we send.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			b, err := t.read()
			if err != nil {
				return
			}
			if f, err := Decode(b, s.key, s.run); err == nil && f.Role == RoleReply {
				v.got(f, len(b))
			}
		}
	}()

	frame := make([]byte, opts.FrameSize)
	var seq uint32
	for time.Now().Before(deadline) && ctx.Err() == nil {
		seq++
		Frame{Method: m.ID, Role: RoleProbe, Run: s.run, Seq: seq}.Encode(frame, s.key)
		if t.write(frame) != nil || opts.maxFrames > 0 && seq >= opts.maxFrames {
			break
		}
	}
	if opts.maxFrames == 0 {
		c.SetReadDeadline(time.Now().Add(grace))
	}
	<-done
	v.sent = seq
}

func runUDP(ctx context.Context, peerIP string, s *sealer, m Method, opts RunOptions, v *clientView) {
	d := net.Dialer{Timeout: opts.dialTimeout()}
	c, err := d.DialContext(ctx, "udp", net.JoinHostPort(peerIP, strconv.Itoa(m.Port)))
	if err != nil {
		v.err = err.Error()
		return
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(opts.PerMethod + grace))

	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 4096)
		for {
			n, err := c.Read(buf)
			if errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, net.ErrClosed) {
				return
			}
			if err != nil { // "port unreachable" from the far kernel ends nothing
				time.Sleep(time.Millisecond)
				continue
			}
			if f, _, ok := s.parse(m, buf[:n]); ok && f.Role == RoleReply {
				v.got(f, n)
			}
		}
	}()
	decoy := func() { c.Write(randBytes(40 + rand.IntN(400))) }
	for range m.junk {
		decoy()
		sleep(ctx, packetEvery/2)
	}
	pace(ctx, opts, v, func(seq uint32) {
		if m.junk > 0 && seq%5 == 0 {
			decoy()
		}
		c.Write(s.packet(m, Frame{Method: m.ID, Role: RoleProbe, Seq: seq}, opts.FrameSize))
	})
	<-done
}

// pace calls send every packetEvery for as long as a method runs.
func pace(ctx context.Context, opts RunOptions, v *clientView, send func(seq uint32)) {
	tick := time.NewTicker(packetEvery)
	defer tick.Stop()
	end := time.Now().Add(opts.PerMethod)
	for seq := uint32(1); time.Now().Before(end) && ctx.Err() == nil; seq++ {
		send(seq)
		v.sent = seq
		if opts.maxFrames > 0 && seq >= opts.maxFrames {
			return
		}
		<-tick.C
	}
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
