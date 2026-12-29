//go:build linux

package scout

// The raw-IP methods: ICMP with a real payload (never a bare ping), IP-in-IP
// (protocol 4), 6in4 (41), GRE (47), ESP/IPsec (50) and FakeTCP (a bare TCP
// segment, protocol 6). Each sends the signed frame wrapped so the packet
// looks like the real thing — an inner IP header for the tunnelling
// protocols, a GRE or ESP header, a TCP header — and reads replies off a
// packet socket before the firewall can answer. The signed role byte tells
// our reply apart from the kernel's own echo of a probe.
//
// IPv4 only: a cut-off server's far peer is reached by its IPv4 address.

import (
	"context"
	"encoding/binary"
	"net/netip"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// routeSrc is the local address packets to remote leave from.
func routeSrc(remote netip.Addr) (netip.Addr, bool) {
	c, err := unixDialSrc(remote)
	if err != nil {
		return netip.Addr{}, false
	}
	return c, true
}

func unixDialSrc(remote netip.Addr) (netip.Addr, error) {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return netip.Addr{}, err
	}
	defer unix.Close(fd)
	if err := unix.Connect(fd, &unix.SockaddrInet4{Addr: remote.As4(), Port: 9}); err != nil {
		return netip.Addr{}, err
	}
	sa, err := unix.Getsockname(fd)
	if err != nil {
		return netip.Addr{}, err
	}
	s4, ok := sa.(*unix.SockaddrInet4)
	if !ok {
		return netip.Addr{}, errNoRaw
	}
	return netip.AddrFrom4(s4.Addr), nil
}

// openTX opens a raw socket for one IP protocol; the kernel adds the IPv4
// header.
func openTX(proto int) (int, error) {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, proto)
	if err != nil {
		return -1, err
	}
	return fd, nil
}

// openRX opens a packet socket that sees incoming IPv4 packets (before the
// firewall) with their IP header.
func openRX() (int, error) {
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, int(htonsRaw(unix.ETH_P_IP)))
	if err != nil {
		return -1, err
	}
	unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Usec: 300_000})
	return fd, nil
}

func htonsRaw(v uint16) uint16 { return v<<8 | v>>8 }

// wrap builds the protocol body that carries a frame for method m: the
// framing a filter expects to see for that protocol, then the frame.
func wrap(m Method, frame []byte) []byte {
	switch m.Proto {
	case 1: // ICMP echo: type 8 for a probe reply role is set by caller
		b := make([]byte, 8+len(frame))
		b[0] = 8 // echo request
		binary.BigEndian.PutUint16(b[4:], 0x5c01)
		binary.BigEndian.PutUint16(b[6:], 1)
		copy(b[8:], frame)
		icmpChecksum(b)
		return b
	case 4: // IP-in-IP: a plausible inner IPv4 header to a test-net dst
		return append(innerIPv4(4, len(frame)), frame...)
	case 41: // 6in4: a plausible inner IPv6 header
		return append(innerIPv6(len(frame)), frame...)
	case 47: // GRE: a 4-byte header (no flags), inner proto IP
		h := []byte{0x00, 0x00, 0x08, 0x00}
		return append(h, frame...)
	case 50: // ESP: SPI and sequence, then the frame as if encrypted
		h := make([]byte, 8)
		binary.BigEndian.PutUint32(h[0:], 0x5c0a7e57) // a fixed SPI
		binary.BigEndian.PutUint32(h[4:], 1)
		return append(h, frame...)
	case 6: // FakeTCP: a 20-byte TCP header to the method's port
		return append(tcpHeader(), frame...)
	}
	return append([]byte(nil), frame...)
}

// unwrap finds the frame inside a protocol body, by the same framing.
func unwrap(proto int, body []byte) ([]byte, bool) {
	var off int
	switch proto {
	case 1:
		if len(body) < 8 {
			return nil, false
		}
		off = 8
	case 4:
		off = 20
	case 41:
		off = 40
	case 47:
		off = 4
	case 50:
		off = 8
	case 6:
		if len(body) < 20 {
			return nil, false
		}
		off = int((body[12] >> 4) * 4) // data offset
		if off < 20 {
			off = 20
		}
	default:
		off = 0
	}
	if off+HeaderLen > len(body) {
		return nil, false
	}
	return body[off:], true
}

func innerIPv4(proto, payload int) []byte {
	h := make([]byte, 20)
	h[0] = 0x45
	binary.BigEndian.PutUint16(h[2:], uint16(20+payload))
	h[8] = 1 // TTL 1: an inner packet that goes nowhere if ever decapsulated
	h[9] = byte(proto)
	copy(h[12:16], []byte{192, 0, 2, 1}) // test-net src
	copy(h[16:20], []byte{192, 0, 2, 2}) // test-net dst
	ipChecksum(h)
	return h
}

func innerIPv6(payload int) []byte {
	h := make([]byte, 40)
	h[0] = 0x60
	binary.BigEndian.PutUint16(h[4:], uint16(payload))
	h[6] = 59 // no next header
	h[7] = 1  // hop limit 1
	// src/dst in the documentation range 2001:db8::/32
	h[8], h[9] = 0x20, 0x01
	h[10], h[11] = 0x0d, 0xb8
	h[24], h[25] = 0x20, 0x01
	h[26], h[27] = 0x0d, 0xb8
	h[39] = 2
	return h
}

func tcpHeader() []byte {
	h := make([]byte, 20)
	binary.BigEndian.PutUint16(h[0:], 44321) // src port
	binary.BigEndian.PutUint16(h[2:], 443)   // dst port
	h[12] = 0x50                             // data offset 5
	h[13] = 0x18                             // PSH|ACK
	binary.BigEndian.PutUint16(h[14:], 0xffff)
	return h
}

func icmpChecksum(b []byte) {
	binary.BigEndian.PutUint16(b[2:], 0)
	binary.BigEndian.PutUint16(b[2:], onesComp(b))
}

func ipChecksum(h []byte) {
	binary.BigEndian.PutUint16(h[10:], 0)
	binary.BigEndian.PutUint16(h[10:], onesComp(h[:20]))
}

// tcpChecksum fills a segment's checksum, so nothing on the way drops the
// packet as damaged rather than for what it is.
func tcpChecksum(seg []byte, src, dst [4]byte) {
	binary.BigEndian.PutUint16(seg[16:], 0)
	ph := make([]byte, 12, 12+len(seg))
	copy(ph, src[:])
	copy(ph[4:], dst[:])
	ph[9] = 6
	binary.BigEndian.PutUint16(ph[10:], uint16(len(seg)))
	binary.BigEndian.PutUint16(seg[16:], onesComp(append(ph, seg...)))
}

func onesComp(b []byte) uint16 {
	var sum uint32
	for i := 0; i+1 < len(b); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(b[i:]))
	}
	if len(b)%2 == 1 {
		sum += uint32(b[len(b)-1]) << 8
	}
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	return ^uint16(sum)
}

// ---------- responder ----------

type rawPost struct {
	p      *Post
	peer   netip.Addr
	rx     int
	tx     map[int]int // proto -> raw tx fd
	cancel context.CancelFunc
	mu     sync.Mutex
	closed bool
}

func startRawResponder(ctx context.Context, p *Post) rawResponder {
	rx, err := openRX()
	if err != nil {
		return nil // not root, or no packet socket
	}
	cctx, cancel := context.WithCancel(ctx)
	r := &rawPost{p: p, peer: p.peer, rx: rx, tx: map[int]int{}, cancel: cancel}
	for _, proto := range rawProtos() {
		if fd, err := openTX(proto); err == nil {
			r.tx[proto] = fd
		}
	}
	go r.serve(cctx)
	return r
}

func rawProtos() []int {
	seen := map[int]bool{}
	var out []int
	for _, m := range Catalog {
		if m.Cat == CatRaw && !seen[m.Proto] {
			seen[m.Proto] = true
			out = append(out, m.Proto)
		}
	}
	return out
}

func (r *rawPost) serve(ctx context.Context) {
	buf := make([]byte, 64<<10)
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		n, _, err := unix.Recvfrom(r.rx, buf, 0)
		if err != nil {
			if err == unix.EAGAIN || err == unix.EINTR {
				continue
			}
			return
		}
		r.handle(buf[:n])
	}
}

func (r *rawPost) handle(pkt []byte) {
	if len(pkt) < 20 || pkt[0]>>4 != 4 {
		return
	}
	ihl := int(pkt[0]&0x0f) * 4
	if ihl < 20 || ihl > len(pkt) {
		return
	}
	proto := int(pkt[9])
	src := netip.AddrFrom4([4]byte{pkt[12], pkt[13], pkt[14], pkt[15]})
	if src != r.peer {
		return
	}
	body := pkt[ihl:]
	frame, ok := unwrap(proto, body)
	if !ok {
		return
	}
	f, err := Decode(frame, r.p.key, r.p.run)
	if err != nil || f.Role != RoleProbe {
		return
	}
	r.p.count(f.Method, len(pkt))
	// Reply: same method, role reply, carrying the count so far.
	m, ok := methodByID(f.Method)
	if !ok {
		return
	}
	fd, ok := r.tx[proto]
	if !ok {
		return
	}
	reply := make([]byte, len(frame))
	rf := Frame{Method: f.Method, Role: RoleReply, Run: r.p.run, Seq: f.Seq, Total: f.Total, Acked: r.p.seen[f.Method].count.Load()}
	rf.Encode(reply, r.p.key)
	out := wrap(m, reply)
	if proto == 1 {
		out[0] = 0 // echo reply
		icmpChecksum(out)
	}
	// Answer from the address the probe came to: on a server with several,
	// the default one is not where the other side is listening for us.
	to := &unix.SockaddrInet4{Addr: r.peer.As4()}
	dst := [4]byte(pkt[16:20])
	if proto == 6 {
		tcpChecksum(out, dst, r.peer.As4())
	}
	if unix.Sendmsg(fd, out, unix.PktInfo4(&unix.Inet4Pktinfo{Spec_dst: dst}), to, 0) != nil {
		unix.Sendto(fd, out, 0, to)
	}
}

func (r *rawPost) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	r.cancel()
	unix.Close(r.rx)
	for _, fd := range r.tx {
		unix.Close(fd)
	}
	return nil
}

// ---------- initiator ----------

type rawRun struct {
	peer netip.Addr
	rx   int
	tx   map[int]int
}

func newRawTester(peer string) (rawTester, error) {
	a, err := netip.ParseAddr(peer)
	if err != nil || !a.Is4() {
		return nil, errNoRaw
	}
	rx, err := openRX()
	if err != nil {
		return nil, errNoRaw
	}
	r := &rawRun{peer: a.Unmap(), rx: rx, tx: map[int]int{}}
	for _, proto := range rawProtos() {
		if fd, err := openTX(proto); err == nil {
			r.tx[proto] = fd
		}
	}
	return r, nil
}

func (r *rawRun) probe(m Method, run RunID, key Key, count int) (uint32, error) {
	fd, ok := r.tx[m.Proto]
	if !ok {
		return 0, errNoRaw
	}
	// A reader for this method's replies.
	var replies uint32
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 64<<10)
		for {
			select {
			case <-stop:
				return
			default:
			}
			n, _, err := unix.Recvfrom(r.rx, buf, 0)
			if err != nil {
				if err == unix.EAGAIN || err == unix.EINTR {
					continue
				}
				return
			}
			pkt := buf[:n]
			if len(pkt) < 20 || pkt[0]>>4 != 4 {
				continue
			}
			ihl := int(pkt[0]&0x0f) * 4
			if ihl > len(pkt) || int(pkt[9]) != m.Proto {
				continue
			}
			src := netip.AddrFrom4([4]byte{pkt[12], pkt[13], pkt[14], pkt[15]})
			if src != r.peer {
				continue
			}
			frame, ok := unwrap(m.Proto, pkt[ihl:])
			if !ok {
				continue
			}
			f, err := Decode(frame, key, run)
			if err == nil && f.Role == RoleReply && f.Method == m.ID {
				replies++
			}
		}
	}()

	frame := make([]byte, HeaderLen+200)
	src, haveSrc := routeSrc(r.peer)
	for i := 0; i < count; i++ {
		fr := Frame{Method: m.ID, Role: RoleProbe, Run: run, Seq: uint32(i + 1), Total: uint32(count)}
		fr.Encode(frame, key)
		out := wrap(m, frame)
		if m.Proto == 6 && haveSrc {
			tcpChecksum(out, src.As4(), r.peer.As4())
		}
		unix.Sendto(fd, out, 0, &unix.SockaddrInet4{Addr: r.peer.As4()})
		time.Sleep(3 * time.Millisecond)
	}
	time.Sleep(400 * time.Millisecond)
	close(stop)
	<-done
	return replies, nil
}

func (r *rawRun) Close() error {
	unix.Close(r.rx)
	for _, fd := range r.tx {
		unix.Close(fd)
	}
	return nil
}
