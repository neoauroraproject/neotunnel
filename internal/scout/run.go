package scout

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"strconv"
	"sync"
	"time"
)

// RunOptions tune a run.
type RunOptions struct {
	// PerMethod is how long each method transfers; the methods run in
	// parallel, so the suite takes about this long plus the report pull.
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

// clientView is what the initiator learns about a method from its own
// side: the replies it got back, the highest received-count a reply
// reported (the far end confirming our frames over the return path), and
// the bytes and timing for speed.
type clientView struct {
	down      uint32
	farAck    uint32
	rxBytes   uint64
	txBytes   uint64
	firstRTT  time.Duration
	lastReply time.Time
	start     time.Time
	err       string
}

// Run tests every method (or those in opts.Only) from this server to the
// peer at peerIP, in parallel. report, when not nil, pulls the responder's
// tally over the agent channel so uploads are known even when the return
// path is filtered. The raw-IP methods run when this is a Linux build with
// the privilege to open raw sockets; otherwise they are skipped.
func Run(ctx context.Context, peerIP string, run RunID, key Key, opts RunOptions, report func() (Report, error)) RunResult {
	opts.fill()
	res := RunResult{Run: run.String(), PeerIP: peerIP, Started: time.Now()}
	raw, _ := newRawTester(peerIP)
	if raw != nil {
		defer raw.Close()
	}

	methods := Catalog
	if len(opts.Only) > 0 {
		pick := map[string]bool{}
		for _, n := range opts.Only {
			pick[n] = true
		}
		methods = nil
		for _, m := range Catalog {
			if pick[m.Name] {
				methods = append(methods, m)
			}
		}
	}

	views := make([]clientView, len(methods))
	var wg sync.WaitGroup
	// Userspace methods run all at once; raw methods share one packet
	// socket, so they run one after another (in their own goroutine, so
	// the suite still finishes in about PerMethod plus the raw passes).
	for i, m := range methods {
		if m.Cat == CatRaw {
			continue
		}
		wg.Add(1)
		go func(i int, m Method) {
			defer wg.Done()
			views[i] = runMethod(ctx, peerIP, run, key, m, opts, raw)
		}(i, m)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i, m := range methods {
			if m.Cat != CatRaw {
				continue
			}
			views[i] = runMethod(ctx, peerIP, run, key, m, opts, raw)
		}
	}()
	wg.Wait()

	// Authoritative upload tally from the far end: over the agent when we
	// have it, else in-band over a TCP method that got through.
	var rep Report
	haveRep := false
	if report != nil {
		if r, err := report(); err == nil {
			rep, haveRep = r, true
		}
	}
	for i, m := range methods {
		if haveRep || ctx.Err() != nil {
			break
		}
		if m.Cat == CatTCP && views[i].down > 0 {
			if r, err := fetchReport(ctx, peerIP, run, key, m); err == nil {
				rep, haveRep = r, true
			}
		}
	}
	busy := map[string]bool{}
	for _, b := range rep.Busy {
		busy[b] = true
	}

	res.Methods = make([]MethodResult, len(methods))
	for i, m := range methods {
		v := views[i]
		mr := MethodResult{Name: m.Name, Title: m.Title, Label: m.Label, Cat: m.Cat, Port: m.Port, Proto: m.Proto, Build: m.Build, Err: v.err}
		mr.DownCount = v.down
		mr.Down = v.down > 0
		// Upload: the far end's own tally if we have it, else what its
		// replies carried back.
		up := v.farAck
		if haveRep {
			if s, ok := rep.Seen[m.Name]; ok {
				up = s.Count
			}
		}
		mr.UpCount = up
		mr.Up = up > 0
		// Durable: replies were still arriving in the last third.
		if !v.start.IsZero() && !v.lastReply.IsZero() {
			cutoff := v.start.Add(opts.PerMethod * 2 / 3)
			mr.Durable = v.lastReply.After(cutoff)
		}
		if v.rxBytes > 0 && v.down > 4 {
			secs := opts.PerMethod.Seconds()
			if secs > 0 {
				mr.Mbps = float64(v.rxBytes*8) / 1e6 / secs
			}
			mr.RTTms = float64(v.firstRTT.Microseconds()) / 1000
		}
		// Another program holds this port over there: whatever answered was
		// not the responder, so the method says nothing about the path.
		if mr.Skipped = !mr.Up && !mr.Down && busy[m.busyName()]; mr.Skipped {
			mr.Err = ""
		}
		mr.grade()
		res.Methods[i] = mr
	}
	if haveRep {
		res.Tallied = true
	}
	res.pickBest()
	res.Took = time.Since(res.Started).Seconds()
	return res
}

func (r *RunResult) pickBest() {
	best := -1
	for i := range r.Methods {
		m := &r.Methods[i]
		if m.Build.Mode == "" || m.Grade < GradeStable {
			continue
		}
		if best < 0 || m.Grade > r.Methods[best].Grade ||
			(m.Grade == r.Methods[best].Grade && m.Mbps > r.Methods[best].Mbps) {
			best = i
		}
	}
	if best >= 0 {
		r.Best = r.Methods[best].Name
	}
}

// busyName is how the responder names this method's port when it is taken.
func (m Method) busyName() string {
	switch m.Cat {
	case CatTCP:
		return "tcp/" + strconv.Itoa(m.Port)
	case CatUDP:
		return "udp/" + strconv.Itoa(m.Port)
	}
	return ""
}

// runMethod transfers one method for opts.PerMethod and returns what the
// initiator saw.
func runMethod(ctx context.Context, peerIP string, run RunID, key Key, m Method, opts RunOptions, raw rawTester) clientView {
	var v clientView
	v.start = time.Now()
	switch m.Cat {
	case CatTCP:
		runTCP(ctx, peerIP, run, key, m, opts, &v)
	case CatUDP:
		runUDP(ctx, peerIP, run, key, m, opts, &v)
	case CatRaw:
		if raw == nil {
			v.err = "در این سیستم پشتیبانی نمی‌شود (نیاز به لینوکس و root)"
			return v
		}
		n, err := raw.probe(m, run, key, 200)
		if err != nil {
			v.err = err.Error()
		}
		v.down = n
		v.farAck = n
		if n > 0 {
			v.lastReply = time.Now()
		}
	}
	return v
}

func runTCP(ctx context.Context, peerIP string, run RunID, key Key, m Method, opts RunOptions, v *clientView) {
	d := net.Dialer{Timeout: opts.dialTimeout()}
	c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(peerIP, strconv.Itoa(m.Port)))
	if err != nil {
		v.err = err.Error()
		return
	}
	defer c.Close()
	deadline := time.Now().Add(opts.PerMethod)
	c.SetDeadline(deadline)

	if err := openShape(c, m); err != nil {
		v.err = err.Error()
		return
	}

	// Read replies while we send.
	done := make(chan struct{})
	go func() {
		defer close(done)
		br := make([]byte, 2)
		buf := make([]byte, opts.FrameSize+64)
		for {
			if _, err := io.ReadFull(c, br); err != nil {
				return
			}
			n := int(binary.BigEndian.Uint16(br))
			if n < HeaderLen || n > len(buf) {
				return
			}
			if _, err := io.ReadFull(c, buf[:n]); err != nil {
				return
			}
			f, err := Decode(buf[:n], key, run)
			if err != nil || f.Role != RoleReply {
				continue
			}
			v.down++
			v.rxBytes += uint64(n) + 2
			if v.down == 1 {
				v.firstRTT = time.Since(v.start)
			}
			if f.Acked > v.farAck {
				v.farAck = f.Acked
			}
			v.lastReply = time.Now()
		}
	}()

	frame := make([]byte, opts.FrameSize)
	out := make([]byte, 2+opts.FrameSize)
	binary.BigEndian.PutUint16(out, uint16(opts.FrameSize))
	var seq uint32
	for time.Now().Before(deadline) {
		seq++
		fr := Frame{Method: m.ID, Role: RoleProbe, Run: run, Seq: seq}
		fr.Encode(frame, key)
		copy(out[2:], frame)
		if _, err := c.Write(out); err != nil {
			break
		}
		v.txBytes += uint64(len(out))
		if opts.maxFrames > 0 && seq >= opts.maxFrames {
			break
		}
	}
	if opts.maxFrames == 0 {
		c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	}
	<-done
}

// openShape sends a TCP method's shaping prelude, length-prefixed, maybe
// split into two writes.
func openShape(c net.Conn, m Method) error {
	var prelude []byte
	if m.tcpPrelude != nil {
		prelude = m.tcpPrelude()
	}
	hdr := make([]byte, 2)
	binary.BigEndian.PutUint16(hdr, uint16(len(prelude)))
	if _, err := c.Write(hdr); err != nil {
		return err
	}
	return writeMaybeSplit(c, prelude, m.tcpSplit)
}

func writeMaybeSplit(c net.Conn, b []byte, split int) error {
	if split <= 0 || split >= len(b) {
		_, err := c.Write(b)
		return err
	}
	// Cut near the middle so a name in the hello straddles the two writes.
	cut := len(b) / 2
	if _, err := c.Write(b[:cut]); err != nil {
		return err
	}
	time.Sleep(15 * time.Millisecond)
	_, err := c.Write(b[cut:])
	return err
}

func runUDP(ctx context.Context, peerIP string, run RunID, key Key, m Method, opts RunOptions, v *clientView) {
	d := net.Dialer{Timeout: opts.dialTimeout()}
	c, err := d.DialContext(ctx, "udp", net.JoinHostPort(peerIP, strconv.Itoa(m.Port)))
	if err != nil {
		v.err = err.Error()
		return
	}
	defer c.Close()
	deadline := time.Now().Add(opts.PerMethod)

	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, opts.FrameSize+64)
		for {
			c.SetReadDeadline(deadline)
			n, err := c.Read(buf)
			if err != nil {
				return
			}
			if n < 1 {
				continue
			}
			skip := 1 + int(buf[0])
			if skip+HeaderLen > n {
				continue
			}
			f, err := Decode(buf[skip:n], key, run)
			if err != nil || f.Role != RoleReply {
				continue
			}
			v.down++
			v.rxBytes += uint64(n)
			if v.down == 1 {
				v.firstRTT = time.Since(v.start)
			}
			if f.Acked > v.farAck {
				v.farAck = f.Acked
			}
			v.lastReply = time.Now()
		}
	}()

	var seq uint32
	for time.Now().Before(deadline) {
		seq++
		var prefix []byte
		if m.udpPrefix != nil {
			prefix = m.udpPrefix(seq)
		}
		if len(prefix) > 255 {
			prefix = prefix[:255]
		}
		dg := make([]byte, 1+len(prefix)+opts.FrameSize)
		dg[0] = byte(len(prefix))
		copy(dg[1:], prefix)
		fr := Frame{Method: m.ID, Role: RoleProbe, Run: run, Seq: seq}
		fr.Encode(dg[1+len(prefix):], key)
		if _, err := c.Write(dg); err != nil {
			break
		}
		v.txBytes += uint64(len(dg))
		if opts.maxFrames > 0 && seq >= opts.maxFrames {
			break
		}
		time.Sleep(2 * time.Millisecond) // ~500 datagrams a second
	}
	<-done
}
