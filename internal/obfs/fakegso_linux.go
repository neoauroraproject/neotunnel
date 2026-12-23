package obfs

// Sending FakeTCP segments many at a time. A raw socket takes one packet
// per message, each with its own trip down the network stack, which costs
// several times what the encryption does. So a run of segments of the same
// size goes out as one large TCP packet that the kernel (or the network
// card) cuts up at the end of the path, exactly as it does for its own TCP.
// Only a packet socket takes such packets from a program, below the IP
// layer: the link-layer addresses are looked up here, and where there are
// none (not an Ethernet card, no route), segments go one by one as before.

import (
	"encoding/binary"
	"errors"
	"log"
	"net"
	"net/netip"
	"os"
	"syscall"
	"time"
	"unsafe"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"neotunnel/internal/mmsg"
)

const (
	ethHdr  = 14
	vnetHdr = 10
	// maxFakeGSO bounds one large packet: its IP length is 16 bits.
	maxFakeGSO = 64000
	// hopEvery is how often the way to the far end is looked up again.
	hopEvery = 5 * time.Second
)

// fakeHop is the way to the far end: the interface and the link-layer
// addresses of a packet to it.
type fakeHop struct {
	ifindex int
	dst     netip.Addr
	eth     [ethHdr]byte
}

// fakeGSO is the packet socket and what one send needs (outbound only).
type fakeGSO struct {
	f    *os.File
	rc   syscall.RawConn
	head [vnetHdr + ethHdr + 40 + fakeHdr]byte
	iovs [maxSegs + 1]unix.Iovec
	id   uint16
	sa   unix.RawSockaddrLinklayer
	hdr  unix.Msghdr
}

// openGSO opens the packet socket and keeps looking up the way; without
// either, segments go one by one.
func (f *fakeTCP) openGSO() {
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return
	}
	if err := unix.SetsockoptInt(fd, unix.SOL_PACKET, unix.PACKET_VNET_HDR, 1); err != nil {
		unix.Close(fd)
		return
	}
	g := &fakeGSO{f: os.NewFile(uintptr(fd), "faketcp-gso")}
	mmsg.SetBuffers(g.f, mmsg.SocketBuffer)
	if g.rc, err = g.f.SyscallConn(); err != nil {
		g.f.Close()
		return
	}
	f.gso = g
	f.wg.Add(1)
	start := time.Now()
	go func() {
		defer f.wg.Done()
		for {
			h := findHop(f.local, f.peer.Load().Addr().Unmap())
			f.hop.Store(h)
			wait := hopEvery
			if h == nil && time.Since(start) < time.Minute {
				wait = time.Second / 2 // the neighbour isn't known yet
			}
			select {
			case <-f.done:
				return
			case <-time.After(wait):
			}
		}
	}()
}

// findHop looks up the way to dst, nil when a packet can't be addressed
// here: the kernel sends those (and what it sends keeps the neighbour
// entry fresh).
func findHop(src, dst netip.Addr) *fakeHop {
	rs, err := netlink.RouteGetWithOptions(dst.AsSlice(), &netlink.RouteGetOptions{SrcAddr: src.AsSlice()})
	if err != nil || len(rs) == 0 {
		return nil
	}
	r := rs[0]
	link, err := netlink.LinkByIndex(r.LinkIndex)
	if err != nil {
		return nil
	}
	a := link.Attrs()
	if a.EncapType != "ether" || len(a.HardwareAddr) != 6 || a.Flags&net.FlagLoopback != 0 {
		return nil
	}
	via := r.Gw
	if via == nil {
		if r.Via != nil {
			return nil // an IPv4 route by an IPv6 router
		}
		via = dst.AsSlice()
	}
	fam, proto := netlink.FAMILY_V4, uint16(unix.ETH_P_IP)
	if dst.Is6() {
		fam, proto = netlink.FAMILY_V6, unix.ETH_P_IPV6
	}
	ns, err := netlink.NeighList(r.LinkIndex, fam)
	if err != nil {
		return nil
	}
	const usable = netlink.NUD_REACHABLE | netlink.NUD_STALE | netlink.NUD_DELAY | netlink.NUD_PROBE | netlink.NUD_PERMANENT
	for _, n := range ns {
		if n.State&usable == 0 || len(n.HardwareAddr) != 6 || !n.IP.Equal(via) {
			continue
		}
		h := &fakeHop{ifindex: r.LinkIndex, dst: dst}
		copy(h.eth[0:], n.HardwareAddr)
		copy(h.eth[6:], a.HardwareAddr)
		binary.BigEndian.PutUint16(h.eth[12:], proto)
		return h
	}
	return nil
}

// run is how many of segs, from the first, can go as one packet: the same
// size but the last, which may be shorter, and numbered in a row.
func (f *fakeTCP) run(segs [][]byte) int {
	size := len(segs[0])
	seq := binary.BigEndian.Uint32(segs[0][4:])
	total, n := 0, 0
	for n < len(segs) && n < maxSegs {
		s := segs[n]
		if len(s) > size || total+len(s) > maxFakeGSO || binary.BigEndian.Uint32(s[4:]) != seq {
			break
		}
		total += len(s) - fakeHdr
		seq += uint32(len(s) - fakeHdr)
		n++
		if len(s) < size {
			break
		}
	}
	return n
}

// writeGSO sends segs, a run, as one packet.
func (f *fakeTCP) writeGSO(h *fakeHop, segs [][]byte, to netip.AddrPort) error {
	g := f.gso
	ipLen := 20
	if f.v6 {
		ipLen = 40
	}
	payload := 0
	for i, s := range segs {
		d := s[fakeHdr:]
		g.iovs[i+1].Base = &d[0]
		g.iovs[i+1].SetLen(len(d))
		payload += len(d)
	}
	b := g.head[:vnetHdr+ethHdr+ipLen+fakeHdr]
	clear(b)
	// struct virtio_net_hdr, in the machine's byte order.
	b[0] = unix.VIRTIO_NET_HDR_F_NEEDS_CSUM
	b[1] = unix.VIRTIO_NET_HDR_GSO_TCPV4
	if f.v6 {
		b[1] = unix.VIRTIO_NET_HDR_GSO_TCPV6
	}
	binary.NativeEndian.PutUint16(b[2:], uint16(ethHdr+ipLen+fakeHdr))
	binary.NativeEndian.PutUint16(b[4:], uint16(len(segs[0])-fakeHdr))
	binary.NativeEndian.PutUint16(b[6:], uint16(ethHdr+ipLen))
	binary.NativeEndian.PutUint16(b[8:], 16)
	copy(b[vnetHdr:], h.eth[:])
	ip, tcp := b[vnetHdr+ethHdr:][:ipLen], b[vnetHdr+ethHdr+ipLen:]
	var pseudo uint64
	if f.v6 {
		ip[0] = 6 << 4
		binary.BigEndian.PutUint16(ip[4:], uint16(fakeHdr+payload))
		ip[6], ip[7] = unix.IPPROTO_TCP, 64
		s, d := f.local.As16(), h.dst.As16()
		copy(ip[8:], s[:])
		copy(ip[24:], d[:])
		pseudo = uint64(sum16(ip[8:40]))
	} else {
		ip[0] = 0x45
		binary.BigEndian.PutUint16(ip[2:], uint16(ipLen+fakeHdr+payload))
		binary.BigEndian.PutUint16(ip[4:], g.id)
		g.id += uint16(len(segs))
		ip[6] = 0x40 // don't fragment
		ip[8], ip[9] = 64, unix.IPPROTO_TCP
		s, d := f.local.As4(), h.dst.As4()
		copy(ip[12:], s[:])
		copy(ip[16:], d[:])
		binary.BigEndian.PutUint16(ip[10:], ^sum16(ip))
		pseudo = uint64(sum16(ip[12:20]))
	}
	f.fill(tcp, binary.BigEndian.Uint32(segs[0][4:]), to)
	// The kernel adds the rest of the checksum to the pseudo header's.
	pseudo += unix.IPPROTO_TCP + uint64(fakeHdr+payload)
	for pseudo>>16 != 0 {
		pseudo = pseudo&0xffff + pseudo>>16
	}
	binary.BigEndian.PutUint16(tcp[16:], uint16(pseudo))

	g.iovs[0].Base = &b[0]
	g.iovs[0].SetLen(len(b))
	g.sa = unix.RawSockaddrLinklayer{Family: unix.AF_PACKET, Protocol: htons(binary.BigEndian.Uint16(h.eth[12:])), Ifindex: int32(h.ifindex), Halen: 6}
	copy(g.sa.Addr[:], h.eth[:6])
	g.hdr = unix.Msghdr{Name: (*byte)(unsafe.Pointer(&g.sa)), Namelen: unix.SizeofSockaddrLinklayer, Iov: &g.iovs[0]}
	g.hdr.SetIovlen(len(segs) + 1)
	var errno syscall.Errno
	err := g.rc.Write(func(fd uintptr) bool {
		_, _, errno = unix.Syscall(unix.SYS_SENDMSG, fd, uintptr(unsafe.Pointer(&g.hdr)), 0)
		return errno != unix.EAGAIN && errno != unix.EINTR
	})
	if err != nil {
		return err
	}
	if errno != 0 {
		return errno
	}
	return nil
}

// tryGSO sends segs, a run, as one packet and reports whether it did.
func (f *fakeTCP) tryGSO(segs [][]byte, to netip.AddrPort) bool {
	h := f.hop.Load()
	if f.gso == nil || f.noGSO || h == nil || h.dst != to.Addr().Unmap() {
		return false
	}
	err := f.writeGSO(h, segs, to)
	switch {
	case err == nil, errors.Is(err, unix.ENOBUFS):
		return true // a full queue drops, as for any packet
	case errors.Is(err, unix.ENETDOWN), errors.Is(err, unix.ENXIO), errors.Is(err, unix.ENODEV):
		f.hop.Store(nil) // the interface changed: looked up again soon
	case !errors.Is(err, os.ErrClosed):
		f.noGSO = true
		log.Printf("obfs %s: FakeTCP: sending segments together isn't available (%v); sending them one by one", f.name, err)
	}
	return false
}
