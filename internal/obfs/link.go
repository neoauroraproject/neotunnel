package obfs

import (
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"neotunnel/internal/config"
	"neotunnel/internal/mmsg"
	"neotunnel/internal/offload"
	"neotunnel/internal/tun"
)

// Config describes this node's end of a NeoObfs tunnel.
type Config struct {
	Name      string // interface name
	Tunnel    string // tunnel name (keys are bound to it)
	Secret    string
	Side      int
	Remote    netip.AddrPort // where the far end listens
	Port      uint16         // where this end listens
	Padding   int
	Keepalive time.Duration // 0 = off
	// AES uses AES-128-GCM instead of XChaCha20: both ends have AES
	// instructions, and both must say the same (see package doc).
	AES bool
	// Carrier is how datagrams travel: "" plain UDP, CarrierDNS as DNS
	// queries (see dns.go), CarrierFakeTCP inside TCP segments (see
	// faketcp_linux.go). Both ends must say the same.
	Carrier string
	// Local is this server's address, which the DNS carrier listens on (its
	// port 53 is often taken on other addresses by a local resolver).
	Local netip.Addr
	// FECK and FECM send M parity datagrams after every K data ones (0 =
	// off); see fec.go. Only the sending end's setting matters.
	FECK, FECM int
}

const (
	batch = 64 // datagrams per receive
	// groBatch is the receives in a batch when the kernel merges datagrams:
	// each can hold a full 64 KB burst, so fewer are needed.
	groBatch = 16
	maxSegs  = 128 // packets one super-packet is cut into, at most
	// maxDatagram is the largest datagram received (the largest inner MTU
	// is 9000).
	maxDatagram = 9216 + Overhead + 255 + DNSOverhead + FECOverhead
)

// useGRO lets the kernel merge a burst of datagrams into one receive, which
// costs far less than one trip up its network stack each. A variable for the
// benchmark (see TestBenchEnd).
var useGRO = true

// openTUN opens the interface with a virtio-net header and offload, so it
// hands out and takes TCP super-packets (see package offload); plain when
// the kernel can't.
func openTUN(name string) (*os.File, bool, error) {
	if f, err := tun.OpenVnet(name); err == nil {
		if tun.SetOffload(f, true) == nil {
			return f, true, nil
		}
		f.Close()
	}
	f, err := tun.Open(name)
	return f, false, err
}

// Link is a running tunnel end: a TUN interface and a UDP socket.
type Link struct {
	cfg   Config
	tun   *os.File
	vnet  bool // tun has a virtio-net header and offload
	conn  *net.UDPConn
	out   *net.UDPConn // where datagrams leave from: conn, or the DNS carrier's own socket
	r, w  *mmsg.Conn   // batched receives on conn and sends on out
	pre   int          // room in front of each datagram for the carrier (DNSOverhead)
	fake  *fakeTCP     // the FakeTCP carrier, which replaces conn, out, r and w
	noGSO bool         // UDP GSO failed once (outbound only)
	codec *codec
	peer  atomic.Pointer[netip.AddrPort]
	sent  atomic.Int64 // unix nanos of the last datagram sent
	fec   *fecSender   // nil without FEC
	fecr  *fecReceiver
	// sealFn seals a data packet in b (outbound only); see outbound.
	sealFn func(b, pkt []byte, ts uint32) []byte
	pbuf   []byte // a parity datagram being sealed (under fec.mu)
	path   pathProbe
	done   chan struct{}
	wg     sync.WaitGroup

	BadDatagrams atomic.Uint64
	Rebuilt      atomic.Uint64 // data packets FEC rebuilt
}

func keys(c Config) (send, recv []byte, err error) {
	if send, err = config.DeriveKey(c.Secret, c.Tunnel, fmt.Sprintf("obfs %d>%d", c.Side, 1-c.Side), 32); err != nil {
		return
	}
	recv, err = config.DeriveKey(c.Secret, c.Tunnel, fmt.Sprintf("obfs %d>%d", 1-c.Side, c.Side), 32)
	return
}

// Start opens the interface and socket and starts moving packets.
func Start(c Config) (*Link, error) {
	send, recv, err := keys(c)
	if err != nil {
		return nil, err
	}
	cd, err := newCodec(send, recv, c.Padding)
	if err != nil {
		return nil, err
	}
	if c.AES {
		s, err1 := config.DeriveKey(c.Secret, c.Tunnel, fmt.Sprintf("obfs-aes %d>%d", c.Side, 1-c.Side), 32)
		r, err2 := config.DeriveKey(c.Secret, c.Tunnel, fmt.Sprintf("obfs-aes %d>%d", 1-c.Side, c.Side), 32)
		if err := errors.Join(err1, err2); err != nil {
			return nil, err
		}
		if err := cd.useAES(s, r); err != nil {
			return nil, err
		}
	}
	if c.Carrier != "" && c.Carrier != CarrierDNS && c.Carrier != CarrierFakeTCP {
		return nil, fmt.Errorf("unknown carrier %q", c.Carrier)
	}
	if c.Carrier == CarrierFakeTCP {
		return startFake(c, cd)
	}
	network := "udp4"
	if c.Remote.Addr().Is6() {
		network = "udp6"
	}
	conn, out, err := listen(network, c)
	if err != nil {
		return nil, err
	}
	closeAll := func() {
		conn.Close()
		if out != conn {
			out.Close()
		}
	}
	mmsg.AllowFragments(out)
	mmsg.SetBuffers(conn, mmsg.SocketBuffer)
	if out != conn {
		mmsg.SetBuffers(out, mmsg.SocketBuffer)
	}
	r, err1 := mmsg.New(conn, batch)
	w, err2 := mmsg.New(out, maxSegs)
	if err := errors.Join(err1, err2); err != nil {
		closeAll()
		return nil, err
	}
	tf, vnet, err := openTUN(c.Name)
	if err != nil {
		closeAll()
		return nil, err
	}
	l := &Link{cfg: c, tun: tf, vnet: vnet, conn: conn, out: out, r: r, w: w, codec: cd, fecr: newFECReceiver(), done: make(chan struct{})}
	if c.Carrier == CarrierDNS {
		l.pre = DNSOverhead
	}
	remote := c.Remote
	l.peer.Store(&remote)
	l.run()
	return l, nil
}

// startFake starts a link on the FakeTCP carrier.
func startFake(c Config, cd *codec) (*Link, error) {
	tf, vnet, err := openTUN(c.Name)
	if err != nil {
		return nil, err
	}
	l := &Link{cfg: c, tun: tf, vnet: vnet, codec: cd, fecr: newFECReceiver(), done: make(chan struct{}), pre: FakeTCPOverhead}
	remote := c.Remote
	l.peer.Store(&remote)
	if l.fake, err = newFakeTCP(c.Name, c.Port, c.Side == 0, &l.peer); err != nil {
		tf.Close()
		return nil, fmt.Errorf("FakeTCP carrier: %w", err)
	}
	l.path.init()
	l.wg.Add(1)
	go l.probePath()
	l.run()
	return l, nil
}

// run starts the goroutines that move packets.
func (l *Link) run() {
	c := l.cfg
	if c.FECK > 0 && c.FECM > 0 {
		l.fec = newFECSender(c.FECK, c.FECM)
		l.wg.Add(1)
		go l.fecTicker()
	}
	l.wg.Add(2)
	go l.outbound()
	go l.inbound()
	if c.Keepalive > 0 {
		l.wg.Add(1)
		go l.keepalive()
	}
}

// Close stops the link; its interface disappears.
func (l *Link) Close() {
	select {
	case <-l.done:
		return
	default:
	}
	close(l.done)
	l.tun.Close()
	if l.fake != nil {
		l.fake.Close()
	} else {
		l.conn.Close()
		if l.out != l.conn {
			l.out.Close()
		}
	}
	l.wg.Wait()
}

// listen opens the socket datagrams arrive on and the one they leave from:
// the same one for plain UDP. The DNS carrier listens on the server's own
// address (a resolver on 127.0.0.53 keeps the wildcard from port 53) and
// sends its queries from a port of their own, like a DNS client.
func listen(network string, c Config) (in, out *net.UDPConn, err error) {
	if c.Carrier != CarrierDNS {
		conn, err := net.ListenUDP(network, &net.UDPAddr{Port: int(c.Port)})
		if err != nil {
			return nil, nil, fmt.Errorf("listen on UDP %d: %w", c.Port, err)
		}
		return conn, conn, nil
	}
	local := c.Local
	in, err = net.ListenUDP(network, net.UDPAddrFromAddrPort(netip.AddrPortFrom(local, c.Port)))
	if err != nil && local.IsValid() {
		// Behind a 1:1 NAT the public address isn't on the server: listen on
		// the address its packets to the far end leave from.
		if probe, err2 := net.DialUDP(network, nil, net.UDPAddrFromAddrPort(c.Remote)); err2 == nil {
			local = probe.LocalAddr().(*net.UDPAddr).AddrPort().Addr()
			probe.Close()
			in, err = net.ListenUDP(network, net.UDPAddrFromAddrPort(netip.AddrPortFrom(local, c.Port)))
		}
	}
	if err != nil {
		return nil, nil, fmt.Errorf("listen on UDP %d for the DNS carrier: %w", c.Port, err)
	}
	out, err = net.ListenUDP(network, net.UDPAddrFromAddrPort(netip.AddrPortFrom(local, 0)))
	if err != nil {
		in.Close()
		return nil, nil, err
	}
	return in, out, nil
}

// frame wraps a sealed datagram that starts at b[l.pre:] in the carrier.
func (l *Link) frame(b []byte, d []byte) []byte {
	switch {
	case l.pre == 0:
		return d
	case l.fake != nil:
		return l.fake.frame(b, len(d))
	}
	return l.codec.dnsFrame(b, len(d))
}

func (l *Link) closed() bool {
	select {
	case <-l.done:
		return true
	default:
		return false
	}
}

// send seals pkt into buf (room(len(pkt)) + l.pre bytes) and sends it.
func (l *Link) send(typ byte, pkt []byte, buf []byte) {
	d := l.frame(buf, l.codec.seal(buf[l.pre:], typ, pkt, uint32(time.Now().Unix())))
	var err error
	if l.fake != nil {
		if !l.fake.ready() {
			return
		}
		err = l.fake.writeOne(d, *l.peer.Load())
	} else {
		_, err = l.out.WriteToUDPAddrPort(d, *l.peer.Load())
	}
	if err == nil {
		l.sent.Store(time.Now().UnixNano())
	}
}

// parity sends one FEC parity datagram; called under fec.mu.
func (l *Link) parity(p []byte) {
	if n := l.pre + l.codec.room(len(p)); cap(l.pbuf) < n {
		l.pbuf = make([]byte, n)
	}
	l.send(typeParity, p, l.pbuf[:cap(l.pbuf)])
}

// fecTicker sends the parities of a block that is slow to fill.
func (l *Link) fecTicker() {
	defer l.wg.Done()
	t := time.NewTicker(fecFlush / 2)
	defer t.Stop()
	for {
		select {
		case <-l.done:
			return
		case <-t.C:
			l.fec.tick(l.parity)
		}
	}
}

// outbound: TUN -> encrypt -> UDP. Packets are read straight into the
// datagram buffer behind room for the nonce and header, so sealing is in
// place. A TCP super-packet is cut into packets, each sealed into its own
// datagram, and they all go out in one system call.
func (l *Link) outbound() {
	defer l.wg.Done()
	buf := make([]byte, l.pre+l.codec.room(65535))
	off := l.pre + nonceLen + headerLen
	start := off
	if l.vnet {
		start -= offload.HdrLen
	}
	segs, sizes, out := make([][]byte, maxSegs), make([]int, maxSegs), make([][]byte, maxSegs)
	v6 := l.cfg.Remote.Addr().Is6()
	// With FEC, a copy of each packet sent (sealing encrypts it in place),
	// added to the block once the batch is out so no data waits on parity.
	type sent struct {
		seq uint64
		pkt []byte
	}
	var pending []sent
	copies := make([][]byte, maxSegs)
	l.sealFn = func(b, pkt []byte, ts uint32) []byte {
		seq := l.codec.next()
		if l.fec != nil {
			i := len(pending)
			copies[i] = append(copies[i][:0], pkt...)
			pending = append(pending, sent{seq, copies[i]})
		}
		return l.frame(b, l.codec.sealSeq(b[l.pre:], typeData, pkt, ts, seq))
	}
	for {
		n, err := l.tun.Read(buf[start : len(buf)-tagLen-l.codec.padding])
		if err != nil {
			if !l.closed() && !errors.Is(err, os.ErrClosed) {
				log.Printf("obfs %s: read: %v", l.cfg.Name, err)
			}
			return
		}
		pkt := buf[off : start+n]
		ts := uint32(time.Now().Unix())
		k := 1
		if !l.vnet {
			out[0] = l.seal(buf, pkt, ts)
		} else if h := offload.ParseHdr(buf[start:]); h.GSOType == offload.GSONone {
			if offload.Complete(pkt, h) != nil {
				continue
			}
			out[0] = l.seal(buf, pkt, ts)
		} else {
			nseg, size := offload.Segments(pkt, h)
			if nseg == 0 || nseg > maxSegs {
				continue
			}
			for i := range segs[:nseg] {
				if len(segs[i]) < l.pre+l.codec.room(size) {
					segs[i] = make([]byte, l.pre+l.codec.room(size))
				}
			}
			if k, err = offload.Segment(pkt, h, 0, segs, off, sizes); err != nil {
				continue
			}
			for i := range k {
				out[i] = l.seal(segs[i], segs[i][off:off+sizes[i]], ts)
			}
		}
		if l.write(out[:k], v6) == nil {
			l.sent.Store(time.Now().UnixNano())
		}
		if l.fec != nil {
			for _, d := range pending[:k] {
				l.fec.add(d.seq, d.pkt, l.parity)
			}
			pending = pending[:0]
		}
	}
}

// seal seals a data packet read into b, framed for the carrier.
func (l *Link) seal(b, pkt []byte, ts uint32) []byte { return l.sealFn(b, pkt, ts) }

// write sends the datagrams of one read: as one UDP GSO send when they are
// the same size (no padding), else in one sendmmsg.
func (l *Link) write(out [][]byte, v6 bool) error {
	to := *l.peer.Load()
	if l.fake != nil {
		if !l.fake.ready() {
			return errors.New("FakeTCP: not connected yet")
		}
		return l.fake.write(out, to)
	}
	if len(out) > 1 && !l.noGSO && sameSize(out) {
		if err := l.w.WriteGSO(out, to, v6); err == nil {
			return nil
		} else {
			l.noGSO = true
			log.Printf("obfs %s: UDP GSO unavailable (%v); sending datagrams one by one", l.cfg.Name, err)
		}
	}
	return l.w.Write(out, to, v6)
}

// sameSize: all of b but the last are as long as the first, the last no
// longer.
func sameSize(b [][]byte) bool {
	n := len(b[0])
	for _, d := range b[1 : len(b)-1] {
		if len(d) != n {
			return false
		}
	}
	return len(b[len(b)-1]) <= n
}

// inbound: UDP -> authenticate, decrypt -> TUN, a batch of datagrams per
// system call; consecutive TCP segments of a flow go to the interface as
// one super-packet. Any address that proves it holds the key becomes the
// far end, so a NAT rebinding doesn't break us.
func (l *Link) inbound() {
	defer l.wg.Done()
	n, size := batch, maxDatagram
	if l.fake != nil {
		// Whole IP packets, which the card may have merged.
		n, size = groBatch, 65535
	} else if useGRO && l.r.EnableGRO() {
		n, size = groBatch, 65535
	}
	bufs, sizes, from := make([][]byte, n), make([]int, n), make([]netip.AddrPort, n)
	for i := range bufs {
		bufs[i] = make([]byte, size)
	}
	off := nonceLen + headerLen
	var gro offload.Coalescer
	write := func(b []byte) error { l.tun.Write(b); return nil }
	// A packet FEC rebuilt goes to the interface on its own (behind an
	// empty virtio-net header when it has one).
	rebuilt := make([]byte, offload.HdrLen+65535)
	deliver := func(seq uint64, pkt []byte) {
		if !l.codec.win.accept(seq) {
			return // it arrived after all
		}
		l.Rebuilt.Add(1)
		if l.vnet {
			clear(rebuilt[:offload.HdrLen])
			n := copy(rebuilt[offload.HdrLen:], pkt)
			l.tun.Write(rebuilt[:offload.HdrLen+n])
		} else {
			l.tun.Write(pkt)
		}
	}
	var peer netip.AddrPort
	// one takes in one datagram (its carrier's wrapping gone) from.
	one := func(d []byte, from netip.AddrPort) {
		typ, pkt, seq, err := l.codec.openSeq(d)
		if err != nil {
			l.BadDatagrams.Add(1)
			return
		}
		peer = from
		if typ == typeParity {
			if l.vnet {
				gro.Flush(write) // what came before goes first
			}
			l.fecr.parity(pkt, deliver)
			return
		}
		if typ == typePathProbe || typ == typePathReply {
			l.pathDatagram(typ, pkt)
			return
		}
		if typ != typeData || len(pkt) == 0 {
			return
		}
		l.fecr.data(seq, pkt)
		if l.vnet {
			gro.Add(d[off-offload.HdrLen : off+len(pkt)])
		} else {
			l.tun.Write(pkt)
		}
	}
	for {
		var k int
		var err error
		if l.fake != nil {
			k, err = l.fake.read(bufs, sizes)
		} else {
			k, err = l.r.Read(bufs, sizes, from)
		}
		if err != nil {
			if !l.closed() {
				log.Printf("obfs %s: receive: %v", l.cfg.Name, err)
			}
			return
		}
		peer = netip.AddrPort{}
		for i := range k {
			if sizes[i] < 0 {
				l.BadDatagrams.Add(1)
				continue
			}
			if l.fake != nil {
				if !l.fake.datagrams(bufs[i][:sizes[i]], one) {
					l.BadDatagrams.Add(1)
				}
				continue
			}
			seg := l.r.Segment(i)
			if seg == 0 {
				seg = sizes[i]
			}
			for p := 0; p < sizes[i]; p += seg {
				d := bufs[i][p:min(p+seg, sizes[i])]
				if l.pre != 0 {
					var ok bool
					if d, ok = dnsPayload(d); !ok {
						l.BadDatagrams.Add(1)
						continue
					}
				}
				one(d, from[i])
			}
		}
		if l.vnet {
			gro.Flush(write)
		}
		if l.fake != nil {
			l.fake.acknowledge(*l.peer.Load())
		}
		if l.pre != 0 && l.fake == nil && peer.IsValid() {
			// DNS queries come from a port of their own; ours go to port 53.
			peer = netip.AddrPortFrom(peer.Addr(), l.cfg.Remote.Port())
		}
		if p := l.peer.Load(); peer.IsValid() && *p != peer {
			l.peer.Store(&peer)
		}
	}
}

// keepalive keeps NAT mappings open and lets the far end learn our address.
func (l *Link) keepalive() {
	defer l.wg.Done()
	buf := make([]byte, l.pre+l.codec.room(0))
	l.send(typeKeepalive, nil, buf)
	t := time.NewTicker(l.cfg.Keepalive / 2)
	defer t.Stop()
	for {
		select {
		case <-l.done:
			return
		case <-t.C:
			if time.Since(time.Unix(0, l.sent.Load())) >= l.cfg.Keepalive {
				l.send(typeKeepalive, nil, buf)
			}
		}
	}
}

// Manager runs the NeoObfs links of the daemon.
type Manager struct {
	mu    sync.Mutex
	links map[string]*Link
}

func NewManager() *Manager { return &Manager{links: map[string]*Link{}} }

// Sync starts, restarts (when changed) and stops links to match cfgs.
func (m *Manager) Sync(cfgs []Config) []error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var errs []error
	want := map[string]bool{}
	for _, c := range cfgs {
		want[c.Name] = true
		if cur, ok := m.links[c.Name]; ok {
			if cur.cfg == c {
				continue
			}
			cur.Close()
			delete(m.links, c.Name)
		}
		l, err := Start(c)
		if err != nil {
			errs = append(errs, fmt.Errorf("tunnel %s: %w", c.Tunnel, err))
			continue
		}
		m.links[c.Name] = l
	}
	for name, l := range m.links {
		if !want[name] {
			l.Close()
			delete(m.links, name)
		}
	}
	return errs
}

// Close stops every link.
func (m *Manager) Close() { m.Sync(nil) }
