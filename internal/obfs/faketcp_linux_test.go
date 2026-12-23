package obfs

import (
	"bytes"
	"encoding/binary"
	"net/netip"
	"sync/atomic"
	"testing"
)

// ipv4 puts an IPv4 header from src to dst in front of a TCP segment.
func ipv4(src, dst netip.Addr, seg []byte) []byte {
	h := make([]byte, 20, 20+len(seg))
	h[0], h[8], h[9] = 0x45, 64, 6
	binary.BigEndian.PutUint16(h[2:], uint16(20+len(seg)))
	s, d := src.As4(), dst.As4()
	copy(h[12:], s[:])
	copy(h[16:], d[:])
	return append(h, seg...)
}

// tcpSum is the checksum over the pseudo-header and seg: 0xffff when the
// checksum in seg is right.
func tcpSum(src, dst netip.Addr, seg []byte) uint16 {
	s, d := src.As4(), dst.As4()
	sum := uint64(binary.BigEndian.Uint16(s[0:])) + uint64(binary.BigEndian.Uint16(s[2:])) +
		uint64(binary.BigEndian.Uint16(d[0:])) + uint64(binary.BigEndian.Uint16(d[2:])) + 6 + uint64(len(seg))
	sum += uint64(sum16(seg))
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	return uint16(sum)
}

func TestFakeTCPFrames(t *testing.T) {
	a, b := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")
	var pa, pb atomic.Pointer[netip.AddrPort]
	toB, toA := netip.AddrPortFrom(b, 8447), netip.AddrPortFrom(a, 8447)
	pa.Store(&toB)
	pb.Store(&toA)
	sa := &fakeTCP{local: a, port: 8447, client: true, peer: &pa, ctl: make([]byte, 64)}
	sb := &fakeTCP{local: b, port: 8447, peer: &pb, ctl: make([]byte, 64)}
	sa.sndNxt.Store(1000)

	for _, n := range []int{1, 7, 100, 1400} {
		d := bytes.Repeat([]byte{byte(n)}, n)
		buf := make([]byte, FakeTCPOverhead+n)
		copy(buf[FakeTCPOverhead:], d)
		seg := sa.frame(buf, n)
		sa.finish(seg, toB)
		if len(seg) != FakeTCPOverhead+n {
			t.Fatalf("segment of %d bytes for %d", len(seg), n)
		}
		if s := tcpSum(a, b, seg); s != 0xffff {
			t.Fatalf("checksum off for %d bytes: %#x", n, s)
		}
		if seg[13] != tcpFlagPSH|tcpFlagACK || binary.BigEndian.Uint16(seg[2:]) != 8447 {
			t.Fatalf("flags %#x, port %d", seg[13], binary.BigEndian.Uint16(seg[2:]))
		}
		var got [][]byte
		var from netip.AddrPort
		if !sb.datagrams(ipv4(a, b, seg), func(p []byte, f netip.AddrPort) { got = append(got, append([]byte(nil), p...)); from = f }) {
			t.Fatalf("segment of %d bytes refused", n)
		}
		if len(got) != 1 || !bytes.Equal(got[0], d) || from != toA {
			t.Fatalf("%d bytes: got %d datagrams from %v", n, len(got), from)
		}
	}
	// Sequence numbers follow the bytes sent, and the far end acknowledges
	// them; the side that had lost the connection takes it up.
	if want := uint32(1000 + 4*2 + 1 + 7 + 100 + 1400); sa.sndNxt.Load() != want || sb.rcvNxt.Load() != want {
		t.Fatalf("sndNxt %d, rcvNxt %d, want %d", sa.sndNxt.Load(), sb.rcvNxt.Load(), want)
	}
	if !sb.ready() {
		t.Fatal("the answering side did not take up the connection from its data")
	}

	// Segments the card merged: each datagram comes out on its own.
	seg := make([]byte, fakeHdr, 64)
	sa.header(seg, fakeHdr, tcpFlagACK, 5, 0, 8447)
	for _, d := range []string{"one", "second", "3"} {
		seg = binary.BigEndian.AppendUint16(seg, uint16(len(d)))
		seg = append(seg, d...)
	}
	var got []string
	if !sb.datagrams(ipv4(a, b, seg), func(p []byte, _ netip.AddrPort) { got = append(got, string(p)) }) || len(got) != 3 || got[1] != "second" {
		t.Fatalf("merged segments: %q", got)
	}
	// A cut-off length is refused.
	bad := append(seg[:fakeHdr:fakeHdr], 0, 9, 'x')
	if sb.datagrams(ipv4(a, b, bad), func([]byte, netip.AddrPort) {}) {
		t.Fatal("a short datagram passed")
	}
}

// The end that lost the connection goes on with the numbers the far end has.
func TestFakeTCPResume(t *testing.T) {
	a, b := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")
	var pa atomic.Pointer[netip.AddrPort]
	toB := netip.AddrPortFrom(b, 8447)
	pa.Store(&toB)
	sa := &fakeTCP{local: a, port: 8447, client: true, peer: &pa, ctl: make([]byte, 64)}
	sb := &fakeTCP{local: b, port: 8447, peer: &pa, ctl: make([]byte, 64)}
	sa.sndNxt.Store(1000)
	sa.rcvNxt.Store(777)
	sb.sndNxt.Store(5)
	seg := sa.frame(make([]byte, FakeTCPOverhead+10), 10)
	sa.finish(seg, toB)
	if !sb.datagrams(ipv4(a, b, seg), func([]byte, netip.AddrPort) {}) || sb.sndNxt.Load() != 777 {
		t.Fatalf("goes on at %d, the far end expects 777", sb.sndNxt.Load())
	}
}

// A datagram longer than the path takes crosses in two segments, in either
// order, and the numbers stay in step.
func TestFakeTCPSplit(t *testing.T) {
	a, b := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")
	var pa atomic.Pointer[netip.AddrPort]
	toB := netip.AddrPortFrom(b, 8447)
	pa.Store(&toB)
	sa := &fakeTCP{local: a, port: 8447, client: true, peer: &pa, ctl: make([]byte, 64)}
	sb := &fakeTCP{local: b, port: 8447, peer: &pa, ctl: make([]byte, 64)}
	sa.setPath(1300)
	for i, n := range []int{100, 1301, 1400, 1246, 1247} {
		d := make([]byte, n)
		for j := range d {
			d[j] = byte(j * (i + 3))
		}
		buf := make([]byte, FakeTCPOverhead+n)
		copy(buf[FakeTCPOverhead:], d)
		seg := sa.frame(buf, n)
		sa.finish(seg, toB)
		segs := [][]byte{seg}
		if sa.tooLong(len(seg)) {
			x, y := sa.split(seg, toB)
			segs = [][]byte{x, y}
			if i%2 == 0 {
				segs = [][]byte{y, x}
			}
		}
		if want := n+FakeTCPOverhead > 1280; want != (len(segs) == 2) {
			t.Fatalf("%d bytes: %d segments", n, len(segs))
		}
		var got []byte
		for _, s := range segs {
			if len(s)+20 > 1300 || tcpSum(a, b, s) != 0xffff {
				t.Fatalf("%d bytes: segment of %d, sum %#x", n, len(s), tcpSum(a, b, s))
			}
			if !sb.datagrams(ipv4(a, b, s), func(p []byte, _ netip.AddrPort) { got = append(got, p...) }) {
				t.Fatalf("%d bytes: refused", n)
			}
		}
		if !bytes.Equal(got, d) || sa.sndNxt.Load() != sb.rcvNxt.Load() {
			t.Fatalf("%d bytes: got %d, numbers %d and %d", n, len(got), sa.sndNxt.Load(), sb.rcvNxt.Load())
		}
	}
}

func TestSearchPath(t *testing.T) {
	for _, c := range [][2]int{{1500, 1500}, {1499, 1499}, {1400, 1400}, {1280, 1280}, {1000, 0}, {9000, 1500}} {
		if got := searchPath(func(n int) bool { return n <= c[0] }); got != c[1] {
			t.Errorf("path of %d: found %d, want %d", c[0], got, c[1])
		}
	}
}

func TestFakeTCPControl(t *testing.T) {
	a, b := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")
	var pa atomic.Pointer[netip.AddrPort]
	toB := netip.AddrPortFrom(b, 8447)
	pa.Store(&toB)
	f := &fakeTCP{local: a, port: 8447, client: true, peer: &pa, ctl: make([]byte, 64)}
	f.tsEcr.Store(0x01020304)
	for _, c := range []struct {
		flags byte
		hl    int
	}{{tcpFlagSYN, 40}, {tcpFlagSYN | tcpFlagACK, 40}, {tcpFlagACK, 32}} {
		seg := f.ctlSegment(c.flags, 7, 9, toB)
		if len(seg) != c.hl || int(seg[12]>>4)*4 != c.hl || seg[13] != c.flags {
			t.Fatalf("flags %#x: %d bytes, offset %d, flags %#x", c.flags, len(seg), seg[12]>>4, seg[13])
		}
		if s := tcpSum(a, b, seg); s != 0xffff {
			t.Fatalf("flags %#x: checksum off: %#x", c.flags, s)
		}
		var g fakeTCP
		g.options(seg[20:])
		if g.tsEcr.Load() == 0 {
			t.Fatalf("flags %#x: no timestamp", c.flags)
		}
		ecr := binary.BigEndian.Uint32(seg[c.hl-4:])
		if c.flags&tcpFlagSYN != 0 {
			ecr = binary.BigEndian.Uint32(seg[32:])
		}
		if want := map[bool]uint32{true: 0x01020304, false: 0}[c.flags&tcpFlagACK != 0]; ecr != want {
			t.Fatalf("flags %#x: echoed %#x", c.flags, ecr)
		}
	}
}

func TestFakeFilterShape(t *testing.T) {
	for _, r := range []string{"192.0.2.2", "2001:db8::2"} {
		p := fakeFilter(netip.MustParseAddr(r), 8447)
		last := len(p) - 1
		if p[last].K != 0 || p[last-1].K == 0 {
			t.Fatalf("%s: does not end in pass, drop", r)
		}
		for i, in := range p[:last-1] {
			if in.Code&0x07 == 0x05 { // a jump: both ends inside the program
				if i+1+int(in.Jt) > last || i+1+int(in.Jf) > last {
					t.Fatalf("%s: jump %d out of the program", r, i)
				}
			}
		}
	}
}

func TestSum16(t *testing.T) {
	b := make([]byte, 1600)
	for i := range b {
		b[i] = byte(i*7 + i>>3)
	}
	for i := 200; i < 400; i++ {
		b[i] = 0xff // carries
	}
	for n := 0; n <= len(b); n++ {
		var want uint32
		for i := 0; i < n; i++ {
			if i%2 == 0 {
				want += uint32(b[i]) << 8
			} else {
				want += uint32(b[i])
			}
		}
		for want>>16 != 0 {
			want = want&0xffff + want>>16
		}
		if got := sum16(b[:n]); got != uint16(want) {
			t.Fatalf("%d bytes: %04x, want %04x", n, got, want)
		}
	}
}

func BenchmarkSum16(b *testing.B) {
	buf := make([]byte, 1450)
	b.SetBytes(int64(len(buf)))
	for range b.N {
		sum16(buf)
	}
}
