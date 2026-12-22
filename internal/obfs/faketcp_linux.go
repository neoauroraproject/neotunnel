package obfs

// The FakeTCP carrier: for paths that block or slow down UDP, each NeoObfs
// datagram travels as the payload of a TCP segment of what looks like one
// long TCP connection between the two ends (a SYN, SYN-ACK, ACK handshake,
// then PSH-ACK segments whose sequence and acknowledgement numbers follow
// the bytes sent, with timestamps). Nothing is ever resent or held back:
// it is still a datagram link, so the TCP inside the tunnel doesn't run on
// top of another TCP.
//
// The segments don't touch the kernel's TCP. They are sent on a raw socket
// and taken in from an AF_PACKET socket (with a filter for the far end's
// address and our port), which sees them before the firewall; an nftables
// rule (see fakeScript) then drops them before the kernel's TCP would
// answer with a reset, and keeps connection tracking off the ones we send.
//
// Each segment's payload is a 2-byte length and the datagram: when the
// network card merges segments in a row (GRO), the datagrams still come
// apart. Side 0 opens the connection; side 1 answers.

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"neotunnel/internal/mmsg"
)

const (
	tcpFlagFIN = 0x01
	tcpFlagSYN = 0x02
	tcpFlagRST = 0x04
	tcpFlagPSH = 0x08
	tcpFlagACK = 0x10

	// fakeHdr is a data segment's TCP header: 20 bytes and a timestamp
	// option (NOP, NOP, kind 8 length 10).
	fakeHdr = 32
	// fakeWindow is the window every segment advertises (scaled by 2^7).
	fakeWindow = 1024
	// synEvery is how often an unanswered SYN is sent again; a connection
	// that heard nothing for rehandshake is opened again (a middlebox may
	// have forgotten it).
	synEvery    = time.Second
	rehandshake = 60 * time.Second
	// fakeWarnAfter is how long the opener waits for a SYN-ACK before the
	// log says nothing answers.
	fakeWarnAfter = 15 * time.Second
)

// fakeTCP is one end of the carrier.
type fakeTCP struct {
	name   string // the link's, for the log
	local  netip.Addr
	port   uint16 // ours
	client bool
	v6     bool
	peer   *atomic.Pointer[netip.AddrPort]

	rxf, txf *os.File
	rx, tx   *mmsg.Conn
	txc      interface {
		Write(func(fd uintptr) bool) error
	}

	sndNxt atomic.Uint32 // the next sequence number we send
	rcvNxt atomic.Uint32 // what we acknowledge
	tsEcr  atomic.Uint32 // the far end's last timestamp
	est    atomic.Bool   // the handshake is done
	lastRx atomic.Int64  // unix nanos of the last segment from the far end

	mu       sync.Mutex
	iss      uint32
	lastSyn  time.Time
	waitFrom time.Time // the first unanswered SYN since the last handshake
	warned   bool      // the log has said nothing answers
	lastLog  time.Time // the last handshake the log noted (side 1)
	ctl      []byte    // a control segment being built (under mu)

	done chan struct{}
	wg   sync.WaitGroup
}

// newFakeTCP opens the sockets of a carrier on port to peer's address.
func newFakeTCP(name string, port uint16, client bool, peer *atomic.Pointer[netip.AddrPort]) (*fakeTCP, error) {
	remote := peer.Load().Addr().Unmap()
	v6 := remote.Is6()
	local, err := routeSource(remote)
	if err != nil {
		return nil, err
	}
	f := &fakeTCP{name: name, local: local, port: port, client: client, v6: v6, peer: peer, done: make(chan struct{}), ctl: make([]byte, 64)}
	if err := f.openTX(); err != nil {
		return nil, err
	}
	if err := f.openRX(remote); err != nil {
		f.txf.Close()
		return nil, err
	}
	var b [4]byte
	rand.Read(b[:])
	f.iss = binary.BigEndian.Uint32(b[:])
	f.sndNxt.Store(f.iss + 1)
	if client {
		f.wg.Add(1)
		go f.opener()
	}
	return f, nil
}

// routeSource is the address packets to remote leave from: what the
// checksum is over, and what the raw socket is bound to.
func routeSource(remote netip.Addr) (netip.Addr, error) {
	network := "udp4"
	if remote.Is6() {
		network = "udp6"
	}
	c, err := net.DialUDP(network, nil, net.UDPAddrFromAddrPort(netip.AddrPortFrom(remote, 9)))
	if err != nil {
		return netip.Addr{}, fmt.Errorf("no route to %s: %w", remote, err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).AddrPort().Addr().Unmap(), nil
}

// openTX opens the raw socket segments leave from: the kernel adds the IP
// header (and, for IPv6, the checksum); it takes nothing in.
func (f *fakeTCP) openTX() error {
	fam := unix.AF_INET
	if f.v6 {
		fam = unix.AF_INET6
	}
	fd, err := unix.Socket(fam, unix.SOCK_RAW|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, unix.IPPROTO_TCP)
	if err != nil {
		return fmt.Errorf("raw TCP socket: %w", err)
	}
	fail := func(err error) error { unix.Close(fd); return err }
	// Every TCP packet the server gets would be copied to it: take none.
	if err := attachBPF(fd, []unix.SockFilter{{Code: unix.BPF_RET | unix.BPF_K, K: 0}}); err != nil {
		return fail(err)
	}
	if f.v6 {
		if err := unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_CHECKSUM, 16); err != nil {
			return fail(fmt.Errorf("IPV6_CHECKSUM: %w", err))
		}
		sa := &unix.SockaddrInet6{Addr: f.local.As16()}
		if err := unix.Bind(fd, sa); err != nil {
			return fail(fmt.Errorf("bind %s: %w", f.local, err))
		}
	} else if err := unix.Bind(fd, &unix.SockaddrInet4{Addr: f.local.As4()}); err != nil {
		return fail(fmt.Errorf("bind %s: %w", f.local, err))
	}
	f.txf = os.NewFile(uintptr(fd), "faketcp-tx")
	mmsg.SetBuffers(f.txf, mmsg.SocketBuffer)
	f.tx, err = mmsg.New(f.txf, maxSegs)
	if err != nil {
		f.txf.Close()
		return err
	}
	rc, err := f.txf.SyscallConn()
	if err != nil {
		f.txf.Close()
		return err
	}
	f.txc = rc
	return nil
}

// openRX opens the packet socket segments from remote to our port arrive
// on, before the firewall drops them.
func (f *fakeTCP) openRX(remote netip.Addr) error {
	proto := uint16(unix.ETH_P_IP)
	if f.v6 {
		proto = unix.ETH_P_IPV6
	}
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_DGRAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("packet socket: %w", err)
	}
	fail := func(err error) error { unix.Close(fd); return err }
	if err := attachBPF(fd, fakeFilter(remote, f.port)); err != nil {
		return fail(err)
	}
	if err := unix.Bind(fd, &unix.SockaddrLinklayer{Protocol: htons(proto)}); err != nil {
		return fail(fmt.Errorf("bind packet socket: %w", err))
	}
	f.rxf = os.NewFile(uintptr(fd), "faketcp-rx")
	mmsg.SetBuffers(f.rxf, mmsg.SocketBuffer)
	f.rx, err = mmsg.New(f.rxf, batch)
	if err != nil {
		f.rxf.Close()
		return err
	}
	return nil
}

func htons(v uint16) uint16 { return v<<8 | v>>8 }

func attachBPF(fd int, prog []unix.SockFilter) error {
	p := unix.SockFprog{Len: uint16(len(prog)), Filter: &prog[0]}
	if err := unix.SetsockoptSockFprog(fd, unix.SOL_SOCKET, unix.SO_ATTACH_FILTER, &p); err != nil {
		return fmt.Errorf("socket filter: %w", err)
	}
	return nil
}

// fakeFilter passes TCP packets from remote to port (whole IP packets, as
// a packet socket of type SOCK_DGRAM sees them), and no fragments.
func fakeFilter(remote netip.Addr, port uint16) []unix.SockFilter {
	const (
		ldB   = unix.BPF_LD | unix.BPF_B | unix.BPF_ABS
		ldH   = unix.BPF_LD | unix.BPF_H | unix.BPF_ABS
		ldW   = unix.BPF_LD | unix.BPF_W | unix.BPF_ABS
		ldHX  = unix.BPF_LD | unix.BPF_H | unix.BPF_IND
		ldxIP = unix.BPF_LDX | unix.BPF_B | unix.BPF_MSH
		jeq   = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
		jset  = unix.BPF_JMP | unix.BPF_JSET | unix.BPF_K
		ret   = unix.BPF_RET | unix.BPF_K
	)
	type ins = unix.SockFilter
	var p []ins
	// must: go on when the test holds, else drop. never: drop when it holds.
	var must, never []int
	load := func(code uint16, k uint32) { p = append(p, ins{Code: code, K: k}) }
	test := func(k uint32) { must = append(must, len(p)); p = append(p, ins{Code: jeq, K: k}) }
	if remote.Is4() {
		load(ldB, 9)
		test(unix.IPPROTO_TCP)
		load(ldW, 12)
		test(binary.BigEndian.Uint32(remote.AsSlice()))
		load(ldH, 6)
		never = append(never, len(p))
		p = append(p, ins{Code: jset, K: 0x1fff})
		load(ldxIP, 0)
		load(ldHX, 2)
		test(uint32(port))
	} else {
		load(ldB, 6)
		test(unix.IPPROTO_TCP)
		a := remote.As16()
		for i := 0; i < 4; i++ {
			load(ldW, uint32(8+4*i))
			test(binary.BigEndian.Uint32(a[4*i:]))
		}
		load(ldH, 42)
		test(uint32(port))
	}
	load(ret, 0x40000)
	load(ret, 0)
	drop := len(p) - 1
	for _, i := range must {
		p[i].Jf = uint8(drop - i - 1)
	}
	for _, i := range never {
		p[i].Jt = uint8(drop - i - 1)
	}
	return p
}

// opener (side 0) sends the SYN until it is answered, and again when the
// far end has gone quiet for a while.
func (f *fakeTCP) opener() {
	defer f.wg.Done()
	t := time.NewTicker(synEvery / 4)
	defer t.Stop()
	for {
		f.mu.Lock()
		quiet := time.Since(time.Unix(0, f.lastRx.Load())) > rehandshake
		if f.est.Load() && quiet && time.Since(f.lastSyn) > rehandshake {
			f.est.Store(false)
		}
		if !f.est.Load() && f.waitFrom.IsZero() {
			f.waitFrom = time.Now()
		}
		if !f.est.Load() && !f.warned && time.Since(f.waitFrom) > fakeWarnAfter {
			f.warned = true
			to := *f.peer.Load()
			log.Printf("obfs %s: FakeTCP: no answer from %s to the handshake (SYN) from %s for %s; TCP port %d may be blocked on the way or by the far server's provider firewall, or the far server isn't running this tunnel", f.name, to, f.local, fakeWarnAfter, to.Port())
		}
		if !f.est.Load() && time.Since(f.lastSyn) >= synEvery {
			var b [4]byte
			rand.Read(b[:])
			f.iss, f.lastSyn = binary.BigEndian.Uint32(b[:]), time.Now()
			f.sendCtl(tcpFlagSYN, f.iss, 0, *f.peer.Load())
		}
		f.mu.Unlock()
		select {
		case <-f.done:
			return
		case <-t.C:
		}
	}
}

func tsNow() uint32 { return uint32(time.Now().UnixMilli()) }

// sendCtl sends a segment without payload (f.mu held).
func (f *fakeTCP) sendCtl(flags byte, seq, ack uint32, to netip.AddrPort) {
	f.writeOne(f.ctlSegment(flags, seq, ack, to), to)
}

// ctlSegment builds a segment without payload in f.ctl: a SYN or SYN-ACK
// carries the options a Linux client's does.
func (f *fakeTCP) ctlSegment(flags byte, seq, ack uint32, to netip.AddrPort) []byte {
	b := f.ctl[:0]
	opts := []byte{1, 1, 8, 10, 0, 0, 0, 0, 0, 0, 0, 0} // NOP NOP TS
	if flags&tcpFlagSYN != 0 {
		// MSS 1460, SACK permitted, timestamps, NOP, window scale 7.
		opts = []byte{2, 4, 0x05, 0xb4, 4, 2, 8, 10, 0, 0, 0, 0, 0, 0, 0, 0, 1, 3, 3, 7}
	}
	hl := 20 + len(opts)
	b = b[:hl]
	clear(b)
	f.header(b, hl, flags, seq, ack, to.Port())
	copy(b[20:], opts)
	ts := 4 // where TSval starts: after NOP, NOP, kind and length
	if flags&tcpFlagSYN != 0 {
		ts = 8 // after MSS (4), SACK permitted (2), kind and length
	}
	binary.BigEndian.PutUint32(b[20+ts:], tsNow())
	if flags&tcpFlagACK != 0 {
		binary.BigEndian.PutUint32(b[20+ts+4:], f.tsEcr.Load())
	}
	if flags&tcpFlagSYN != 0 && flags&tcpFlagACK == 0 {
		binary.BigEndian.PutUint16(b[14:], 64240) // a SYN's window is unscaled
	}
	f.checksum(b, to.Addr())
	return b
}

// header writes a TCP header of hl bytes.
func (f *fakeTCP) header(b []byte, hl int, flags byte, seq, ack uint32, dport uint16) {
	binary.BigEndian.PutUint16(b[0:], f.port)
	binary.BigEndian.PutUint16(b[2:], dport)
	binary.BigEndian.PutUint32(b[4:], seq)
	binary.BigEndian.PutUint32(b[8:], ack)
	b[12] = byte(hl/4) << 4
	b[13] = flags
	binary.BigEndian.PutUint16(b[14:], fakeWindow)
	b[16], b[17], b[18], b[19] = 0, 0, 0, 0
}

// frame writes the header of a data segment in front of the n-byte
// datagram at b[fakeHdr+2:] and returns the segment.
func (f *fakeTCP) frame(b []byte, n int, to netip.AddrPort) []byte {
	l := 2 + n
	seq := f.sndNxt.Add(uint32(l)) - uint32(l)
	f.header(b, fakeHdr, tcpFlagPSH|tcpFlagACK, seq, f.rcvNxt.Load(), to.Port())
	o := b[20:fakeHdr]
	o[0], o[1], o[2], o[3] = 1, 1, 8, 10
	binary.BigEndian.PutUint32(o[4:], tsNow())
	binary.BigEndian.PutUint32(o[8:], f.tsEcr.Load())
	binary.BigEndian.PutUint16(b[fakeHdr:], uint16(n))
	seg := b[:fakeHdr+l]
	f.checksum(seg, to.Addr())
	return seg
}

// checksum fills in an IPv4 segment's checksum (the kernel does IPv6's).
func (f *fakeTCP) checksum(seg []byte, dst netip.Addr) {
	if f.v6 {
		return
	}
	s, d := f.local.As4(), dst.Unmap().As4()
	sum := uint64(binary.BigEndian.Uint16(s[0:])) + uint64(binary.BigEndian.Uint16(s[2:])) +
		uint64(binary.BigEndian.Uint16(d[0:])) + uint64(binary.BigEndian.Uint16(d[2:])) +
		unix.IPPROTO_TCP + uint64(len(seg))
	sum += sum16(seg)
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	binary.BigEndian.PutUint16(seg[16:], ^uint16(sum))
}

// sum16 adds b up as big-endian 16-bit words, eight bytes at a time.
func sum16(b []byte) uint64 {
	var sum uint64
	for len(b) >= 8 {
		v := binary.BigEndian.Uint64(b)
		sum += v>>48 + v>>32&0xffff + v>>16&0xffff + v&0xffff
		b = b[8:]
	}
	for len(b) >= 2 {
		sum += uint64(binary.BigEndian.Uint16(b))
		b = b[2:]
	}
	if len(b) == 1 {
		sum += uint64(b[0]) << 8
	}
	return sum
}

func (f *fakeTCP) dst(to netip.AddrPort) netip.AddrPort {
	a := to.Addr()
	if !f.v6 {
		a = a.Unmap()
	}
	return netip.AddrPortFrom(a, 0) // a raw socket's port must be 0
}

// write sends segments made by frame (outbound only).
func (f *fakeTCP) write(segs [][]byte, to netip.AddrPort) error {
	return f.tx.Write(segs, f.dst(to), f.v6)
}

// writeOne sends one segment; safe from any goroutine.
func (f *fakeTCP) writeOne(seg []byte, to netip.AddrPort) error {
	var sa unix.Sockaddr
	if f.v6 {
		sa = &unix.SockaddrInet6{Addr: to.Addr().As16()}
	} else {
		sa = &unix.SockaddrInet4{Addr: to.Addr().Unmap().As4()}
	}
	var serr error
	err := f.txc.Write(func(fd uintptr) bool {
		serr = unix.Sendto(int(fd), seg, 0, sa)
		return !errors.Is(serr, unix.EAGAIN)
	})
	if err != nil {
		return err
	}
	return serr
}

// ready: the handshake is done, so segments may go out (a middlebox that
// follows TCP drops data before it).
func (f *fakeTCP) ready() bool { return f.est.Load() }

// read takes in up to len(bufs) IP packets.
func (f *fakeTCP) read(bufs [][]byte, sizes []int) (int, error) {
	return f.rx.Read(bufs, sizes, nil)
}

// datagrams takes one IP packet from the far end: it answers the
// handshake, follows the far end's numbers, and calls each for the
// datagrams the segment carries, from the address and port it came from.
func (f *fakeTCP) datagrams(pkt []byte, each func(d []byte, from netip.AddrPort)) bool {
	var src netip.Addr
	var seg []byte
	if f.v6 {
		if len(pkt) < 40+20 || pkt[6] != unix.IPPROTO_TCP {
			return false
		}
		src = netip.AddrFrom16([16]byte(pkt[8:24]))
		seg = pkt[40:min(len(pkt), 40+int(binary.BigEndian.Uint16(pkt[4:])))]
	} else {
		if len(pkt) < 20 {
			return false
		}
		ihl := int(pkt[0]&0xf) * 4
		total := int(binary.BigEndian.Uint16(pkt[2:]))
		if ihl < 20 || total > len(pkt) || total < ihl+20 || pkt[9] != unix.IPPROTO_TCP {
			return false
		}
		src = netip.AddrFrom4([4]byte(pkt[12:16]))
		seg = pkt[ihl:total]
	}
	if len(seg) < 20 {
		return false
	}
	hl := int(seg[12]>>4) * 4
	if hl < 20 || hl > len(seg) {
		return false
	}
	from := netip.AddrPortFrom(src, binary.BigEndian.Uint16(seg[0:]))
	flags := seg[13]
	seq, ack := binary.BigEndian.Uint32(seg[4:]), binary.BigEndian.Uint32(seg[8:])
	f.options(seg[20:hl])
	f.lastRx.Store(time.Now().UnixNano())
	switch {
	case flags&tcpFlagRST != 0:
		return true // a middlebox's, or a forgetful far end's: ignored
	case flags&tcpFlagSYN != 0 && flags&tcpFlagACK == 0:
		// The far end opens (again): answer it, and start our numbers over.
		f.mu.Lock()
		var b [4]byte
		rand.Read(b[:])
		f.iss = binary.BigEndian.Uint32(b[:])
		f.rcvNxt.Store(seq + 1)
		f.sndNxt.Store(f.iss + 1)
		f.sendCtl(tcpFlagSYN|tcpFlagACK, f.iss, seq+1, from)
		f.est.Store(true)
		if time.Since(f.lastLog) > 10*time.Minute {
			f.lastLog = time.Now()
			log.Printf("obfs %s: FakeTCP: handshake from %s, answered", f.name, from)
		}
		f.mu.Unlock()
		return true
	case flags&tcpFlagSYN != 0:
		f.mu.Lock()
		if f.client && ack == f.iss+1 {
			f.rcvNxt.Store(seq + 1)
			f.sndNxt.Store(f.iss + 1)
			f.sendCtl(tcpFlagACK, f.iss+1, seq+1, from)
			f.est.Store(true)
			if f.warned {
				log.Printf("obfs %s: FakeTCP: %s answers now; connected", f.name, from)
			}
			f.waitFrom, f.warned = time.Time{}, false
		}
		f.mu.Unlock()
		return true
	}
	p := seg[hl:]
	if !f.client && !f.est.Load() {
		// Data on a connection we lost (this end restarted): carry on with
		// it, rather than wait for the far end to open again.
		f.rcvNxt.Store(seq)
		f.est.Store(true)
	}
	if len(p) > 0 {
		if end := seq + uint32(len(p)); int32(end-f.rcvNxt.Load()) > 0 {
			f.rcvNxt.Store(end)
		}
	}
	for len(p) >= 2 {
		n := int(binary.BigEndian.Uint16(p))
		if n == 0 || 2+n > len(p) {
			return false
		}
		each(p[2:2+n], from)
		p = p[2+n:]
	}
	return true
}

// options notes the far end's timestamp, to echo it.
func (f *fakeTCP) options(o []byte) {
	for len(o) > 0 {
		switch o[0] {
		case 0:
			return
		case 1:
			o = o[1:]
			continue
		}
		if len(o) < 2 || int(o[1]) < 2 || int(o[1]) > len(o) {
			return
		}
		if o[0] == 8 && o[1] == 10 {
			f.tsEcr.Store(binary.BigEndian.Uint32(o[2:]))
		}
		o = o[o[1]:]
	}
}

func (f *fakeTCP) Close() {
	select {
	case <-f.done:
		return
	default:
	}
	close(f.done)
	f.rxf.Close()
	f.txf.Close()
	f.wg.Wait()
}
