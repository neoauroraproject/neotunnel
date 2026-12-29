//go:build linux

package scout

// Raw IP, both ways, and UDP on the responder. Packets go out on raw
// sockets and come in on a packet socket, which sees them before the
// firewall and whoever else has the port or the protocol: a kernel tunnel,
// a DNS server. The signed role tells our reply apart from the kernel's own
// echo of a probe.
//
// IPv4 only: a cut-off server's far peer is reached by its IPv4 address.

import (
	"context"
	"encoding/binary"
	"errors"
	"net/netip"
	"sync"

	"golang.org/x/sys/unix"
)

const protoUDP, protoTCP = 17, 6

// routeSrc is the local address packets to remote leave from.
func routeSrc(remote netip.Addr) ([4]byte, error) {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return [4]byte{}, err
	}
	defer unix.Close(fd)
	if err := unix.Connect(fd, &unix.SockaddrInet4{Addr: remote.As4(), Port: 9}); err != nil {
		return [4]byte{}, err
	}
	sa, err := unix.Getsockname(fd)
	if err != nil {
		return [4]byte{}, err
	}
	s4, ok := sa.(*unix.SockaddrInet4)
	if !ok {
		return [4]byte{}, errNoRaw
	}
	return s4.Addr, nil
}

// rawIO is one end's raw sockets toward one peer.
type rawIO struct {
	peer netip.Addr
	rx   int
	tx   map[int]int // IP protocol -> socket; the kernel adds the IP header
	stop chan struct{}
	done chan struct{}
	once sync.Once
}

func openRaw(peer netip.Addr, udp bool) (*rawIO, error) {
	if !peer.Is4() {
		return nil, errNoRaw
	}
	rx, err := unix.Socket(unix.AF_PACKET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, unix.ETH_P_IP>>8|unix.ETH_P_IP&0xff<<8)
	if err != nil {
		return nil, err
	}
	r := &rawIO{peer: peer, rx: rx, tx: map[int]int{}, stop: make(chan struct{}), done: make(chan struct{})}
	unix.SetsockoptTimeval(rx, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Usec: 200_000})
	unix.SetsockoptInt(rx, unix.SOL_SOCKET, unix.SO_RCVBUFFORCE, 4<<20)
	r.filter(udp)
	for proto := range onProto {
		r.open(proto)
	}
	if udp {
		r.open(protoUDP)
	}
	if len(r.tx) == 0 {
		unix.Close(rx)
		return nil, errNoRaw
	}
	return r, nil
}

func (r *rawIO) open(proto int) {
	if fd, err := unix.Socket(unix.AF_INET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, proto); err == nil {
		// Nobody reads this socket; don't let it fill with others' packets.
		unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVBUF, 1)
		r.tx[proto] = fd
	}
}

// filter keeps everything but the peer's packets out of the socket, and of
// its TCP all but FakeTCP's, so real traffic can't crowd the test out. The
// checks are repeated in handle; a kernel without it only works harder.
func (r *rawIO) filter(udp bool) {
	a := r.peer.As4()
	ld := func(code uint16, k uint32) unix.SockFilter { return unix.SockFilter{Code: code, K: k} }
	jeq := func(k uint32, t, f uint8) unix.SockFilter {
		return unix.SockFilter{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jt: t, Jf: f, K: k}
	}
	udpTo := uint8(7) // drop
	if udp {
		udpTo = 6 // accept
	}
	prog := []unix.SockFilter{
		ld(unix.BPF_LD|unix.BPF_W|unix.BPF_ABS, 12), // 0: source address
		jeq(binary.BigEndian.Uint32(a[:]), 0, 9),    // 1: else drop (11)
		ld(unix.BPF_LD|unix.BPF_B|unix.BPF_ABS, 9),  // 2: protocol
		jeq(protoUDP, udpTo, 0),                     // 3: accept (10) or drop (11)
		jeq(protoTCP, 0, 5),                         // 4: else accept (10)
		ld(unix.BPF_LDX|unix.BPF_B|unix.BPF_MSH, 0), // 5: x = IP header length
		ld(unix.BPF_LD|unix.BPF_H|unix.BPF_IND, 0),  // 6: source port
		jeq(fakeTCPFrom, 2, 0),                      // 7
		ld(unix.BPF_LD|unix.BPF_H|unix.BPF_IND, 2),  // 8: destination port
		jeq(fakeTCPFrom, 0, 1),                      // 9
		ld(unix.BPF_RET|unix.BPF_K, 1<<16),          // 10: accept
		ld(unix.BPF_RET|unix.BPF_K, 0),              // 11: drop
	}
	unix.SetsockoptSockFprog(r.rx, unix.SOL_SOCKET, unix.SO_ATTACH_FILTER, &unix.SockFprog{Len: uint16(len(prog)), Filter: &prog[0]})
}

// serve hands each of the peer's packets to handle: the address it came to,
// its protocol, and its body.
func (r *rawIO) serve(handle func(dst [4]byte, proto int, body []byte)) {
	defer close(r.done)
	buf := make([]byte, 64<<10)
	for {
		select {
		case <-r.stop:
			return
		default:
		}
		n, _, err := unix.Recvfrom(r.rx, buf, 0)
		if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EINTR) || errors.Is(err, unix.ENETDOWN) {
			continue
		}
		if err != nil {
			return
		}
		p := buf[:n]
		if n < 20 || p[0]>>4 != 4 {
			continue
		}
		hl, total := int(p[0]&15)*4, int(binary.BigEndian.Uint16(p[2:]))
		if hl < 20 || total < hl || total > n || netip.AddrFrom4([4]byte(p[12:16])) != r.peer {
			continue
		}
		handle([4]byte(p[16:20]), int(p[9]), p[hl:total])
	}
}

// send sends a packet from src, with its checksum filled in: a server with
// several addresses must answer from the one the probe came to.
func (r *rawIO) send(src [4]byte, proto int, b []byte) error {
	fd, ok := r.tx[proto]
	if !ok {
		return errNoRaw
	}
	dst := r.peer.As4()
	sum := func(at int, pseudo bool) {
		b[at], b[at+1] = 0, 0
		c := b
		if pseudo {
			c = cat(src[:], dst[:], []byte{0, byte(proto)}, be16(len(b)), b)
		}
		binary.BigEndian.PutUint16(b[at:], onesComp(c))
	}
	switch proto {
	case 1:
		sum(2, false)
	case protoTCP:
		sum(16, true)
	case protoUDP:
		sum(6, true)
	}
	to := &unix.SockaddrInet4{Addr: dst}
	if unix.Sendmsg(fd, b, unix.PktInfo4(&unix.Inet4Pktinfo{Spec_dst: src}), to, 0) == nil {
		return nil
	}
	return unix.Sendto(fd, b, 0, to)
}

func (r *rawIO) Close() error {
	r.once.Do(func() {
		close(r.stop)
		<-r.done
		unix.Close(r.rx)
		for _, fd := range r.tx {
			unix.Close(fd)
		}
	})
	return nil
}

// ---------- responder ----------

func startRawResponder(_ context.Context, p *Post) rawResponder {
	r, err := openRaw(p.peer, true)
	if err != nil {
		return nil // not root, or no packet socket
	}
	go r.serve(func(dst [4]byte, proto int, b []byte) {
		if proto == protoUDP {
			if len(b) < 8 {
				return
			}
			for _, m := range onPort[int(binary.BigEndian.Uint16(b[2:]))] {
				if out := p.reply(m, b[8:]); out != nil {
					r.send(dst, protoUDP, cat(b[2:4], b[0:2], be16(8+len(out)), []byte{0, 0}, out))
					return
				}
			}
			return
		}
		if proto == protoTCP && len(b) >= 20 && b[13] == 0x02 { // FakeTCP opens
			r.send(dst, protoTCP, fakeSegment(true, 0x12, fakeISN(p.key, true), fakeISN(p.key, false)+1))
			return
		}
		for _, m := range onProto[proto] {
			if out := p.reply(m, b); out != nil {
				r.send(dst, proto, out)
				return
			}
		}
	})
	return r
}

// ---------- initiator ----------

type rawRun struct {
	*rawIO
	s    *sealer
	src  [4]byte
	undo func()

	mu    sync.Mutex
	views map[byte]*clientView
}

func newRawTester(peer string, s *sealer) (rawTester, error) {
	a, err := netip.ParseAddr(peer)
	if err != nil {
		return nil, err
	}
	src, err := routeSrc(a.Unmap())
	if err != nil {
		return nil, err
	}
	io, err := openRaw(a.Unmap(), false)
	if err != nil {
		return nil, err
	}
	r := &rawRun{rawIO: io, s: s, src: src, views: map[byte]*clientView{}, undo: quietFakeTCP(a.Unmap())}
	go r.serve(func(_ [4]byte, proto int, b []byte) {
		for _, m := range onProto[proto] {
			f, _, ok := s.parse(m, b)
			if !ok || f.Role != RoleReply {
				continue
			}
			r.mu.Lock()
			v := r.views[m.ID]
			r.mu.Unlock()
			if v != nil {
				v.got(f, len(b))
			}
			return
		}
	})
	return r, nil
}

func (r *rawRun) probe(ctx context.Context, m Method, opts RunOptions, v *clientView) error {
	r.mu.Lock()
	r.views[m.ID] = v
	r.mu.Unlock()
	if m.Proto == protoTCP {
		if err := r.send(r.src, protoTCP, fakeSegment(false, 0x02, fakeISN(r.s.key, false), 0)); err != nil {
			return err
		}
		sleep(ctx, packetEvery*10)
	}
	var err error
	pace(ctx, opts, v, func(seq uint32) {
		if e := r.send(r.src, m.Proto, r.s.packet(m, Frame{Method: m.ID, Role: RoleProbe, Seq: seq}, opts.FrameSize)); e != nil {
			err = e
		}
	})
	sleep(ctx, grace)
	return err
}

func (r *rawRun) Close() error {
	r.rawIO.Close()
	r.undo()
	return nil
}
