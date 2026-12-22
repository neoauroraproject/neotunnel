package config

import (
	"bufio"
	hexpkg "encoding/hex"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// listening reads /proc/net/{tcp,udp}{,6}: TCP sockets in LISTEN and UDP
// sockets bound to a port but connected to no one. A socket without an
// inode belongs to the kernel (a tunnel's), and those of this process are
// NeoTunnel's own.
func listening() []string {
	own := ownSockets()
	seen := map[string]bool{}
	var out []string
	for _, f := range []struct{ file, proto string }{
		{"tcp", "tcp"}, {"tcp6", "tcp"}, {"udp", "udp"}, {"udp6", "udp"},
	} {
		fh, err := os.Open("/proc/net/" + f.file)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(fh)
		sc.Scan() // header
		for sc.Scan() {
			// sl local_address rem_address st tx:rx tr:when retrnsmt uid timeout inode
			fs := strings.Fields(sc.Text())
			if len(fs) < 10 {
				continue
			}
			if f.proto == "tcp" && fs[3] != "0A" { // TCP_LISTEN
				continue
			}
			if f.proto == "udp" && !strings.HasSuffix(fs[2], ":0000") {
				continue // connected: a client's socket, not a service
			}
			if fs[9] == "0" || own[fs[9]] {
				continue
			}
			hexAddr, hexPort, ok := strings.Cut(fs[1], ":")
			if !ok {
				continue
			}
			p, err := strconv.ParseUint(hexPort, 16, 16)
			if err != nil || p == 0 {
				continue
			}
			k := PortKey(f.proto, uint16(p))
			if loopback(hexAddr) {
				k += LoopbackSuffix
			} else if a, ok := procAddr(hexAddr); ok && !a.IsUnspecified() {
				k += AddrSuffix + a.String()
			}
			if !seen[k] {
				seen[k] = true
				out = append(out, k)
			}
		}
		fh.Close()
	}
	return out
}

// procAddr reads a /proc/net address: hex, each 32-bit word in host
// (little-endian) order.
func procAddr(hex string) (netip.Addr, bool) {
	b, err := hexpkg.DecodeString(hex)
	if err != nil || (len(b) != 4 && len(b) != 16) {
		return netip.Addr{}, false
	}
	for i := 0; i < len(b); i += 4 {
		b[i], b[i+1], b[i+2], b[i+3] = b[i+3], b[i+2], b[i+1], b[i]
	}
	a, _ := netip.AddrFromSlice(b)
	return a.Unmap(), true
}

// loopback reports whether a /proc/net address (hex, in host order by
// 32-bit word) is 127.0.0.0/8 or ::1.
func loopback(hex string) bool {
	switch len(hex) {
	case 8:
		return strings.HasSuffix(hex, "7F") // little-endian: the first byte comes last
	case 32:
		return hex == "00000000000000000000000001000000"
	}
	return false
}

// ownSockets are the inodes of this process's sockets.
func ownSockets() map[string]bool {
	out := map[string]bool{}
	fds, _ := filepath.Glob("/proc/self/fd/*")
	for _, fd := range fds {
		l, err := os.Readlink(fd)
		if err == nil && strings.HasPrefix(l, "socket:[") {
			out[strings.TrimSuffix(strings.TrimPrefix(l, "socket:["), "]")] = true
		}
	}
	return out
}
