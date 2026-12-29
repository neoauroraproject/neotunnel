package scout

import (
	"context"
	"errors"
	"io"
	"log"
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
// how long to listen, and the initiator's public IP, the only address it
// answers.
//
// Servers are rarely empty: a panel holds 443, sshd 22, a tunnel 4789. As
// root on Linux that doesn't stop a test. UDP and raw IP are read off the
// network card, whoever has the port and whatever the firewall says. For
// TCP a temporary rule brings the test's own connections, and only those
// (this initiator, from the test's source ports), to a listener here; the
// program on the port and everybody's connections to it stay as they are.
// Each taken TCP port also gets a stand-in port, for paths where the rule
// can't tell the test apart.
type Post struct {
	run    RunID
	key    Key
	seal   *sealer
	peer   netip.Addr // the only source we answer
	ctx    context.Context
	cancel context.CancelFunc

	seen  map[byte]*seen // by method id
	busy  []string       // "tcp/443": taken, and not testable
	taken []string       // taken by another program, tested or not
	ports map[string]int // "tcp/443" -> the stand-in port
	raw   rawResponder
	undo  func()

	mu        sync.Mutex
	conns     map[io.Closer]bool
	closed    bool
	stopOnce  sync.Once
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
	Proto int             `json:"proto"` // Version of the responder
	Run   string          `json:"run"`
	Seen  map[string]Seen `json:"seen"` // by method name
	// Busy are ports another program has and the responder could not get
	// at ("tcp/443"); Taken are all that another program has; Ports are the
	// stand-ins for them.
	Busy  []string       `json:"busy,omitempty"`
	Taken []string       `json:"taken,omitempty"`
	Ports map[string]int `json:"ports,omitempty"`
}

// Seen is one method's tally on the responder.
type Seen struct {
	Count uint32 `json:"count"`
	Bytes uint64 `json:"bytes"`
}

// Test connections come from these source ports, which kernels don't hand
// out on their own, so a rule can tell them from everything else.
const (
	testPortFrom = 61000
	testPortTo   = 61999
)

// standIns are tried first for a taken TCP port: ports that are common for
// HTTPS, so a filter or a provider's firewall is likely to know them.
var standIns = []int{2053, 2083, 2087, 2096, 8880, 2052}

// StartPost opens the responder and serves until the duration elapses or
// Stop is called.
func StartPost(cfg PostConfig) (*Post, error) {
	if cfg.Duration <= 0 || cfg.Duration > time.Hour {
		cfg.Duration = 30 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), cfg.Duration)
	p := &Post{run: cfg.Run, key: cfg.Key, seal: newSealer(cfg.Run, cfg.Key), peer: cfg.Peer, ctx: ctx, cancel: cancel,
		seen: map[byte]*seen{}, ports: map[string]int{}, conns: map[io.Closer]bool{}, fetched: make(chan struct{})}
	for _, m := range Catalog {
		p.seen[m.ID] = &seen{}
	}
	p.raw = startRawResponder(ctx, p)
	tcpPorts, udpPorts := ports()

	var listening []int
	redirect := map[int]int{}
	listen := func(port int) bool {
		l, err := net.Listen("tcp", ":"+strconv.Itoa(port))
		if err != nil {
			return false
		}
		listening = append(listening, l.Addr().(*net.TCPAddr).Port)
		p.keep(l)
		go p.serveTCP(l)
		return true
	}
	for _, port := range tcpPorts {
		if listen(port) {
			continue
		}
		p.taken = append(p.taken, portName(CatTCP, port))
		for _, alt := range append(append([]int{}, standIns...), 0) {
			if p.standsIn(alt) || !listen(alt) {
				continue
			}
			redirect[port] = listening[len(listening)-1]
			p.ports[portName(CatTCP, port)] = redirect[port]
			break
		}
	}
	undo, redirected := openPaths(p.peer, listening, redirect)
	p.undo = undo
	if !redirected {
		for port := range redirect {
			p.busy = append(p.busy, portName(CatTCP, port))
		}
		sort.Strings(p.busy)
	}

	for _, port := range udpPorts {
		cs, all := listenUDP(port, cfg.Peer)
		if !all {
			p.taken = append(p.taken, portName(CatUDP, port))
			if p.raw == nil {
				p.busy = append(p.busy, portName(CatUDP, port))
			}
		}
		for _, c := range cs {
			p.keep(c)
			// With the raw responder answering, these only keep the kernel
			// from saying "port unreachable".
			go p.serveUDP(c, p.raw != nil)
		}
	}
	go func() { <-ctx.Done(); p.Stop() }()
	return p, nil
}

func (p *Post) standsIn(port int) bool {
	for _, a := range p.ports {
		if a == port {
			return true
		}
	}
	return false
}

func portName(c Cat, port int) string {
	switch c {
	case CatTCP:
		return "tcp/" + strconv.Itoa(port)
	case CatUDP:
		return "udp/" + strconv.Itoa(port)
	}
	return ""
}

// listenUDP opens a socket on each of this server's addresses rather than
// one on all of them, so a reply leaves from the address the probe came to;
// a server with several would otherwise answer from its main one and look
// one-way. all is false when some address had the port taken.
func listenUDP(port int, peer netip.Addr) (cs []*net.UDPConn, all bool) {
	all = true
	done := map[netip.Addr]bool{}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip, ok := netip.AddrFromSlice(n.IP)
		// The same address can be on several interfaces (point-to-point
		// tunnels do that); it is one address to listen on.
		if ip = ip.Unmap(); !ok || done[ip] || ip.Is4() != peer.Is4() || ip.IsLinkLocalUnicast() || ip.IsLoopback() != peer.IsLoopback() {
			continue
		}
		done[ip] = true
		c, err := net.ListenUDP("udp", net.UDPAddrFromAddrPort(netip.AddrPortFrom(ip, uint16(port))))
		if err != nil {
			all = false
			continue
		}
		cs = append(cs, c)
	}
	return cs, all && len(cs) > 0
}

// keep closes c when the responder stops.
func (p *Post) keep(c io.Closer) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		c.Close()
		return
	}
	p.conns[c] = true
}

func (p *Post) drop(c io.Closer) {
	p.mu.Lock()
	delete(p.conns, c)
	p.mu.Unlock()
	c.Close()
}

// Fetched is closed once the initiator has pulled the tally in-band: the
// run is over and nothing more will come.
func (p *Post) Fetched() <-chan struct{} { return p.fetched }

// Stop ends the responder and takes its firewall rules away before it
// returns.
func (p *Post) Stop() {
	p.stopOnce.Do(func() {
		p.cancel()
		p.mu.Lock()
		p.closed = true
		for c := range p.conns {
			c.Close()
		}
		p.conns = nil
		p.mu.Unlock()
		if p.raw != nil {
			p.raw.Close()
		}
		if p.undo != nil {
			p.undo()
		}
	})
}

// Report returns what the responder has seen so far.
func (p *Post) Report() Report {
	r := Report{Proto: Version, Run: p.run.String(), Seen: map[string]Seen{}, Busy: p.busy, Taken: p.taken, Ports: p.ports}
	for _, m := range Catalog {
		s := p.seen[m.ID]
		r.Seen[m.Name] = Seen{Count: s.count.Load(), Bytes: s.bytes.Load()}
	}
	return r
}

// count records a verified frame of n bytes for a method and returns its
// running count.
func (p *Post) count(id byte, n int) uint32 {
	s := p.seen[id]
	if s == nil {
		return 0
	}
	s.bytes.Add(uint64(n))
	return s.count.Add(1)
}

// reply is the packet that answers b when b is a probe of m, or nil.
func (p *Post) reply(m Method, b []byte) []byte {
	f, n, ok := p.seal.parse(m, b)
	if !ok || f.Role != RoleProbe {
		return nil
	}
	f.Acked = p.count(m.ID, len(b))
	f.Role = RoleReply
	return p.seal.packet(m, f, n)
}

func (p *Post) fromPeer(a net.Addr) bool {
	ap, err := netip.ParseAddrPort(a.String())
	return err == nil && ap.Addr().Unmap() == p.peer
}

func (p *Post) serveTCP(l net.Listener) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		if !p.fromPeer(c.RemoteAddr()) {
			c.Close()
			continue
		}
		p.keep(c)
		go func() {
			defer p.drop(c)
			p.handleTCP(c)
		}()
	}
}

// handleTCP answers a method's stream in its own shape, each frame with the
// running received-count, so the initiator learns the path back and the
// speed.
func (p *Post) handleTCP(c net.Conn) {
	c.SetDeadline(time.Now().Add(40 * time.Second))
	t := newStream(c, p.seal)
	if t.accept() != nil {
		return
	}
	for {
		b, err := t.read()
		if err != nil {
			return
		}
		f, err := Decode(b, p.key, p.run)
		if err != nil {
			continue
		}
		switch f.Role {
		case RoleReport, RolePeek:
			if t.write(packReport(p.Report(), f, p.run, p.key)) == nil && f.Role == RoleReport {
				p.fetchOnce.Do(func() { close(p.fetched) })
			}
			return
		case RoleProbe:
			f.Acked = p.count(f.Method, len(b))
			f.Role = RoleReply
			f.Encode(b, p.key)
			if t.write(b) != nil {
				return
			}
		}
	}
}

func (p *Post) serveUDP(c *net.UDPConn, discard bool) {
	port := c.LocalAddr().(*net.UDPAddr).Port
	buf := make([]byte, 64<<10)
	for {
		n, addr, err := c.ReadFromUDP(buf)
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil || discard || !p.fromPeer(addr) {
			if err != nil {
				time.Sleep(10 * time.Millisecond)
			}
			continue
		}
		for _, m := range onPort[port] {
			if out := p.reply(m, buf[:n]); out != nil {
				c.WriteToUDP(out, addr)
				break
			}
		}
	}
}

// onPort and onProto find the methods a packet may belong to.
var onPort, onProto = func() (map[int][]Method, map[int][]Method) {
	u, r := map[int][]Method{}, map[int][]Method{}
	for _, m := range Catalog {
		switch m.Cat {
		case CatUDP:
			u[m.Port] = append(u[m.Port], m)
		case CatRaw:
			r[m.Proto] = append(r[m.Proto], m)
		}
	}
	return u, r
}()

// ports lists the distinct TCP and UDP ports the userspace methods use.
func ports() (tcp, udp []int) {
	seen := map[string]bool{}
	for _, m := range Catalog {
		if n := portName(m.Cat, m.Port); n != "" && !seen[n] {
			seen[n] = true
			if m.Cat == CatTCP {
				tcp = append(tcp, m.Port)
			} else {
				udp = append(udp, m.Port)
			}
		}
	}
	sort.Ints(tcp)
	sort.Ints(udp)
	return tcp, udp
}

// rawResponder answers UDP and raw IP straight off the network card; nil
// off Linux or without root.
type rawResponder interface{ Close() error }

var errNoRaw = errors.New("raw methods need root on Linux")

func logf(format string, a ...any) { log.Printf("scout: "+format, a...) }
