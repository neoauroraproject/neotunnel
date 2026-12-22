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
	sum += sum16(seg)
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
		seg := sa.frame(buf, n, toB)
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
