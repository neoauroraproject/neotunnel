package scout

import (
	"crypto/rand"
	"encoding/binary"
)

// The bytes that give each userspace method its shape on the path. None of
// this is a real protocol session: it is only the opening a filter looks
// at, enough to tell "a TLS handshake to google" from "a DNS query" from
// "random UDP". The responder skips exactly these bytes and reads the
// signed frame after them.

func randBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}

// clientHello builds a TLS 1.2 ClientHello record, with a server-name
// extension when sni is not empty. It is structurally valid up to the
// extensions a DPI reads for the SNI, which is what a name-based filter
// keys on; it is not followed by a real handshake.
func clientHello(sni string) []byte {
	var body []byte
	body = append(body, 0x03, 0x03)                      // client version TLS 1.2
	body = append(body, randBytes(32)...)                // random
	body = append(body, 0x00)                            // session id length 0
	cipher := []byte{0x00, 0x04, 0x13, 0x01, 0xc0, 0x2f} // 2 suites + GREASE-ish
	body = append(body, cipher...)
	body = append(body, 0x01, 0x00) // compression: null

	var ext []byte
	if sni != "" {
		name := []byte(sni)
		var sn []byte
		sn = append(sn, 0x00) // host_name
		sn = appendU16(sn, len(name))
		sn = append(sn, name...)
		var list []byte
		list = appendU16(list, len(sn))
		list = append(list, sn...)
		var e []byte
		e = append(e, 0x00, 0x00) // extension type server_name
		e = appendU16(e, len(list))
		e = append(e, list...)
		ext = append(ext, e...)
	}
	// supported_versions, so it reads as a modern hello.
	ext = append(ext, 0x00, 0x2b, 0x00, 0x03, 0x02, 0x03, 0x04)
	body = appendU16(body, len(ext))
	body = append(body, ext...)

	// Handshake header: type 1 (ClientHello) + 3-byte length.
	hs := []byte{0x01, byte(len(body) >> 16), byte(len(body) >> 8), byte(len(body))}
	hs = append(hs, body...)

	// Record header: handshake (22), TLS 1.0, 2-byte length.
	rec := []byte{0x16, 0x03, 0x01, byte(len(hs) >> 8), byte(len(hs))}
	return append(rec, hs...)
}

func appendU16(b []byte, n int) []byte {
	return append(b, byte(n>>8), byte(n))
}

// dnsPrefix is a 12-byte DNS header (a standard query) so the datagram
// opens like DNS; the frame follows as if it were the question section.
func dnsPrefix(seq uint32) []byte {
	h := make([]byte, 12)
	binary.BigEndian.PutUint16(h[0:], uint16(seq)) // transaction id
	h[2] = 0x01                                    // recursion desired
	binary.BigEndian.PutUint16(h[4:], 1)           // one question
	return h
}

// ntpPrefix is the first 4 bytes of an NTP client packet (LI=0, VN=4,
// mode=3) so the datagram opens like NTP.
func ntpPrefix() []byte {
	return []byte{0x23, 0x00, 0x00, 0x00}
}

// quicPrefix is a QUIC long-header first byte and a version, so the
// datagram opens like a QUIC Initial.
func quicPrefix(seq uint32) []byte {
	b := make([]byte, 5)
	b[0] = 0xc0                                   // long header, Initial
	binary.BigEndian.PutUint32(b[1:], 0x00000001) // QUIC v1
	return b
}

// wireGuardPrefix is a WireGuard handshake-initiation type byte and
// reserved zeros, so the datagram opens like WireGuard.
func wireGuardPrefix() []byte {
	return []byte{0x01, 0x00, 0x00, 0x00}
}

// stunPrefix is a STUN binding-request header start with the magic cookie,
// so the datagram opens like STUN.
func stunPrefix(seq uint32) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint16(b[0:], 0x0001)     // binding request
	binary.BigEndian.PutUint32(b[4:], 0x2112A442) // magic cookie
	return b
}
