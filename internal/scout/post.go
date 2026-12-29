package scout

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// Post is the responder: the far server's side of a run. The initiator
// starts it (over the agent, or by hand over SSH) with the run id, key,
// how long to listen, and the initiator's public IP — the only address it
// answers. It opens a listener for every userspace port in the catalog it
// can bind, counts the signed frames that arrive on each, and replies to
// each so the initiator learns the return path too. Raw methods are served
// by the raw responder (raw_linux.go) when this runs as root on Linux.
type Post struct {
	run    RunID
	key    Key
	peer   netip.Addr // the only source we answer
	cancel context.CancelFunc

	mu    sync.Mutex
	seen  map[byte]*seen // by method id
	tcp   []int          // ports bound for TCP
	udp   []int          // ports bound for UDP
	busy  []string       // "tcp/443" we could not bind
	raw   rawResponder
	conns []io.Closer

	fetchOnce sync.Once
	fetched   chan struct{}
}

type seen struct {
	count atomic.Uint32
	bytes atomic.Uint64
}

// PostConfig starts a responder.
type PostConfig struct {
	Run      RunID
	Key      Key
	Peer     netip.Addr    // the initiator's public IP
	Duration time.Duration // how long to listen
}

// Report is what the responder saw, pulled by the initiator over the agent
// so it does not depend on the return path.
type Report struct {
	Run  string          `json:"run"`
	Seen map[string]Seen `json:"seen"` // by method name
	// Busy are ports the responder could not open because something else
	// already listens there ("tcp/443"); methods on them weren't tested.
	Busy []string `json:"busy,omitempty"`
}

// Seen is one method's tally on the responder.
type Seen struct {
	Count uint32 `json:"count"`
	Bytes uint64 `json:"bytes"`
}

// StartPost opens the responder and serves until the duration elapses or
// Stop is called.
func StartPost(cfg PostConfig) (*Post, error) {
	if cfg.Duration <= 0 || cfg.Duration > time.Hour {
		cfg.Duration = 30 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), cfg.Duration)
	p := &Post{run: cfg.Run, key: cfg.Key, peer: cfg.Peer, cancel: cancel, seen: map[byte]*seen{}, fetched: make(chan struct{})}
	for _, m := range Catalog {
		p.seen[m.ID] = &seen{}
	}
	tcpPorts, udpPorts := ports()
	for _, port := range tcpPorts {
		l, err := net.Listen("tcp", ":"+strconv.Itoa(port))
		if err != nil {
			p.busy = append(p.busy, "tcp/"+strconv.Itoa(port))
			continue
		}
		p.tcp = append(p.tcp, port)
		p.conns = append(p.conns, l)
		go p.serveTCP(ctx, l.(*net.TCPListener))
	}
	for _, port := range udpPorts {
		cs, all := listenUDP(port, cfg.Peer)
		if !all {
			p.busy = append(p.busy, "udp/"+strconv.Itoa(port))
		}
		if len(cs) > 0 {
			p.udp = append(p.udp, port)
		}
		for _, c := range cs {
			p.conns = append(p.conns, c)
			go p.serveUDP(ctx, c)
		}
	}
	p.raw = startRawResponder(ctx, p)
	go func() { <-ctx.Done(); p.closeAll() }()
	return p, nil
}

// listenUDP opens a socket on each of this server's addresses rather than
// one on all of them, so a reply leaves from the address the probe came to;
// a server with several would otherwise answer from its main one and look
// one-way. all is false when some address had the port taken.
func listenUDP(port int, peer netip.Addr) (cs []*net.UDPConn, all bool) {
	all = true
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip, ok := netip.AddrFromSlice(n.IP)
		if ip = ip.Unmap(); !ok || ip.Is4() != peer.Is4() || ip.IsLinkLocalUnicast() || ip.IsLoopback() != peer.IsLoopback() {
			continue
		}
		c, err := net.ListenUDP("udp", net.UDPAddrFromAddrPort(netip.AddrPortFrom(ip, uint16(port))))
		if err != nil {
			all = false
			continue
		}
		cs = append(cs, c)
	}
	return cs, all && len(cs) > 0
}

// Fetched is closed once the initiator has pulled the tally in-band: the
// run is over and nothing more will come.
func (p *Post) Fetched() <-chan struct{} { return p.fetched }

// Stop ends the responder early.
func (p *Post) Stop() { p.cancel() }

func (p *Post) closeAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		c.Close()
	}
	p.conns = nil
	if p.raw != nil {
		p.raw.Close()
	}
}

// Report returns what the responder has seen so far.
func (p *Post) Report() Report {
	r := Report{Run: p.run.String(), Seen: map[string]Seen{}, Busy: p.busy}
	for _, m := range Catalog {
		s := p.seen[m.ID]
		r.Seen[m.Name] = Seen{Count: s.count.Load(), Bytes: s.bytes.Load()}
	}
	return r
}

// count records a verified frame of n bytes for method id and reports
// whether it is the first (so a reply is worth sending even under load).
func (p *Post) count(id byte, n int) {
	if s := p.seen[id]; s != nil {
		s.count.Add(1)
		s.bytes.Add(uint64(n))
	}
}

func (p *Post) fromPeer(a net.Addr) bool {
	ap, err := netip.ParseAddrPort(a.String())
	if err != nil {
		return false
	}
	return ap.Addr().Unmap() == p.peer
}

func (p *Post) serveTCP(ctx context.Context, l *net.TCPListener) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		if !p.fromPeer(c.RemoteAddr()) {
			c.Close()
			continue
		}
		go p.handleTCP(ctx, c)
	}
}

// handleTCP reads the shaping prelude, then length-prefixed frames, and
// replies to each with the running received-count so the initiator learns
// the path back and the speed.
func (p *Post) handleTCP(ctx context.Context, c net.Conn) {
	defer c.Close()
	c.SetDeadline(time.Now().Add(40 * time.Second))
	br := make([]byte, 2)
	// The prelude: a 2-byte length then that many bytes, skipped.
	if _, err := io.ReadFull(c, br); err != nil {
		return
	}
	skip := int(binary.BigEndian.Uint16(br))
	if skip > 0 {
		if _, err := io.CopyN(io.Discard, c, int64(skip)); err != nil {
			return
		}
	}
	buf := make([]byte, 64<<10)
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
		f, err := Decode(buf[:n], p.key, p.run)
		if err == nil && f.Role == RoleReport {
			c.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if writeReport(c, p.Report(), f.Method, p.run, p.key) == nil {
				p.fetchOnce.Do(func() { close(p.fetched) })
			}
			return
		}
		if err != nil || f.Role != RoleProbe {
			continue
		}
		p.count(f.Method, n)
		// Reply the same size, carrying our received-count.
		reply := make([]byte, 2+n)
		binary.BigEndian.PutUint16(reply, uint16(n))
		copy(reply[2:], buf[:n])
		rf := Frame{Method: f.Method, Role: RoleReply, Run: p.run, Seq: f.Seq, Total: f.Total, Acked: p.seen[f.Method].count.Load()}
		rf.Encode(reply[2:], p.key)
		c.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if _, err := c.Write(reply); err != nil {
			return
		}
	}
}

func (p *Post) serveUDP(ctx context.Context, c *net.UDPConn) {
	buf := make([]byte, 64<<10)
	for {
		c.SetReadDeadline(time.Now().Add(time.Second))
		n, addr, err := c.ReadFromUDP(buf)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				select {
				case <-ctx.Done():
					return
				default:
					continue
				}
			}
			return
		}
		if !p.fromPeer(addr) {
			continue
		}
		// A UDP datagram is [1-byte prefix length][prefix][frame][pad].
		if n < 1 {
			continue
		}
		skip := 1 + int(buf[0])
		if skip+HeaderLen > n {
			continue
		}
		f, err := Decode(buf[skip:n], p.key, p.run)
		if err != nil || f.Role != RoleProbe {
			continue
		}
		p.count(f.Method, n)
		reply := make([]byte, n)
		copy(reply, buf[:n])
		rf := Frame{Method: f.Method, Role: RoleReply, Run: p.run, Seq: f.Seq, Total: f.Total, Acked: p.seen[f.Method].count.Load()}
		rf.Encode(reply[skip:], p.key)
		c.SetWriteDeadline(time.Now().Add(5 * time.Second))
		c.WriteToUDP(reply, addr)
	}
}

// ports lists the distinct TCP and UDP ports the userspace methods use.
func ports() (tcp, udp []int) {
	ts, us := map[int]bool{}, map[int]bool{}
	for _, m := range Catalog {
		switch m.Cat {
		case CatTCP:
			ts[m.Port] = true
		case CatUDP:
			us[m.Port] = true
		}
	}
	for p := range ts {
		tcp = append(tcp, p)
	}
	for p := range us {
		udp = append(udp, p)
	}
	sort.Ints(tcp)
	sort.Ints(udp)
	return tcp, udp
}

// rawResponder answers raw-IP methods; nil off Linux or without root.
type rawResponder interface{ Close() error }

var errNoRaw = errors.New("raw methods need root on Linux")
