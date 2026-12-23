//go:build !linux

package obfs

import (
	"errors"
	"net/netip"
	"sync/atomic"
)

const fakeHdr = 32

type fakeTCP struct{}

func newFakeTCP(string, uint16, bool, *atomic.Pointer[netip.AddrPort]) (*fakeTCP, error) {
	return nil, errors.New("the FakeTCP carrier runs on Linux only")
}

func (*fakeTCP) frame(b []byte, n int) []byte                        { return b[:fakeHdr+2+n] }
func (*fakeTCP) write([][]byte, netip.AddrPort) error                { return nil }
func (*fakeTCP) writeOne([]byte, netip.AddrPort) error               { return nil }
func (*fakeTCP) read([][]byte, []int) (int, error)                   { return 0, errors.New("closed") }
func (*fakeTCP) datagrams([]byte, func([]byte, netip.AddrPort)) bool { return false }
func (*fakeTCP) acknowledge(netip.AddrPort)                          {}
func (*fakeTCP) setPath(int)                                         {}
func (*fakeTCP) sendProbe([]byte, int, netip.AddrPort)               {}
func (*fakeTCP) ready() bool                                         { return false }
func (*fakeTCP) Close()                                              {}
