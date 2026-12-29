package scout

import (
	"bufio"
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"time"
)

// What each method looks like on the wire. The shape always starts at the
// first byte, as a filter reads it, and everything that is not part of the
// shape is encrypted, so nothing of the tester itself can be recognized.

// sealer hides frames: a random IV, then the frame under AES-CTR. The
// frame's own signature is what proves it is ours.
type sealer struct {
	blk cipher.Block
	key Key
	run RunID
}

func newSealer(run RunID, key Key) *sealer {
	m := hmac.New(sha256.New, key[:])
	m.Write([]byte("wire"))
	blk, _ := aes.NewCipher(m.Sum(nil))
	return &sealer{blk: blk, key: key, run: run}
}

const ivLen = aes.BlockSize

func (s *sealer) seal(plain []byte) []byte {
	b := make([]byte, ivLen+len(plain))
	rand.Read(b[:ivLen])
	cipher.NewCTR(s.blk, b[:ivLen]).XORKeyStream(b[ivLen:], plain)
	return b
}

func (s *sealer) open(b []byte) []byte {
	if len(b) < ivLen {
		return nil
	}
	out := make([]byte, len(b)-ivLen)
	cipher.NewCTR(s.blk, b[:ivLen]).XORKeyStream(out, b[ivLen:])
	return out
}

// frame returns a sealed frame of n plain bytes.
func (s *sealer) frame(f Frame, n int) []byte {
	b := make([]byte, max(n, HeaderLen))
	f.Run = s.run
	f.Encode(b, s.key)
	return s.seal(b)
}

// ---------- packets ----------

// pkt is what a packet shape may depend on besides the body it carries.
type pkt struct {
	seq   uint32
	reply bool
	key   Key
}

// shape wraps a sealed frame into one UDP payload or raw IP body, and finds
// it again: off returns where it starts, or -1 when b is not this shape.
type shape struct {
	wrap func(p pkt, body []byte) []byte
	off  func(b []byte) int
	// size overrides the plain frame size for some packets (0 = default):
	// a WireGuard handshake is always 148 bytes.
	size func(p pkt) int
}

func (m Method) frameSize(p pkt, def int) int {
	if m.pkt.size != nil {
		if n := m.pkt.size(p); n > 0 {
			return n
		}
	}
	return def
}

// packet builds the packet of method m for f, n plain bytes long.
func (s *sealer) packet(m Method, f Frame, n int) []byte {
	p := pkt{seq: f.Seq, reply: f.Role == RoleReply, key: s.key}
	return m.pkt.wrap(p, s.frame(f, m.frameSize(p, n)))
}

// parse returns the frame in b when b is a packet of m, and its plain size.
func (s *sealer) parse(m Method, b []byte) (Frame, int, bool) {
	off := m.pkt.off(b)
	if off < 0 || off+ivLen+HeaderLen > len(b) {
		return Frame{}, 0, false
	}
	plain := s.open(b[off:])
	f, err := Decode(plain, s.key, s.run)
	return f, len(plain), err == nil && f.Method == m.ID
}

// fixed is a shape whose frame always starts at the same offset, after the
// header hdr returns for a body of n bytes.
func fixed(off int, hdr func(p pkt, n int) []byte) shape {
	return shape{
		wrap: func(p pkt, body []byte) []byte { return append(hdr(p, len(body)), body...) },
		off:  func([]byte) int { return off },
	}
}

func be16(n int) []byte { return binary.BigEndian.AppendUint16(nil, uint16(n)) }

func cat(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

func randBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}

// noise is nothing but random bytes, of varying length.
var noise = shape{
	wrap: func(_ pkt, body []byte) []byte { return append(body, randBytes(int(randBytes(1)[0])%64)...) },
	off:  func([]byte) int { return 0 },
}

// dnsShape is a well formed query with the data in an EDNS0 padding option,
// as NeoObfs' DNS carrier sends it.
var dnsShape = fixed(45, func(p pkt, n int) []byte {
	name := randBytes(8)
	for i := range name {
		name[i] = 'a' + name[i]%26
	}
	flags := []byte{0x01, 0x00}
	if p.reply {
		flags = []byte{0x81, 0x80}
	}
	return cat(randBytes(2), flags, []byte{0, 1, 0, 0, 0, 0, 0, 1},
		[]byte{8}, name, []byte("\x03com\x00"), []byte{0, 1, 0, 1},
		[]byte{0, 0, 41, 0x10, 0, 0, 0, 0, 0}, be16(n+4), []byte{0, 12}, be16(n))
})

// ntpShape is a whole 48-byte NTP packet, the data following it where
// extension fields go.
var ntpShape = fixed(48, func(p pkt, _ int) []byte {
	h := randBytes(48)
	copy(h, []byte{0x23, 0, 6, 0xec, 0, 0, 0, 0, 0, 0, 0, 0})
	if p.reply {
		copy(h, []byte{0x24, 2, 6, 0xe8, 0, 0, 3, 0x21, 0, 0, 1, 0x10})
	}
	now := uint32(time.Now().Unix() + 2208988800)
	for _, i := range []int{16, 24, 32, 40} {
		binary.BigEndian.PutUint32(h[i:], now)
	}
	return h
})

// quicShape opens with Initial packets and goes on with short headers, like
// a QUIC connection does.
var quicShape = shape{
	wrap: func(p pkt, body []byte) []byte {
		id := p.key[16:24]
		if p.seq <= 2 {
			return cat([]byte{0xc0 | randBytes(1)[0]&0x0f, 0, 0, 0, 1, 8}, id, []byte{0, 0}, be16(0x4000|len(body)), body)
		}
		return cat([]byte{0x40 | randBytes(1)[0]&0x3f}, id, body)
	},
	off: func(b []byte) int {
		if len(b) > 0 && b[0]&0x80 != 0 {
			return 18
		}
		return 9
	},
}

// wgShape is a WireGuard handshake of the exact sizes, then data messages.
var wgShape = shape{
	wrap: func(p pkt, body []byte) []byte {
		switch {
		case p.seq > 1:
			ctr := make([]byte, 8)
			binary.LittleEndian.PutUint64(ctr, uint64(p.seq-2))
			return cat([]byte{4, 0, 0, 0}, p.key[24:28], ctr, body)
		case p.reply:
			return cat([]byte{2, 0, 0, 0}, randBytes(8), body)
		}
		return cat([]byte{1, 0, 0, 0}, randBytes(4), body)
	},
	off: func(b []byte) int {
		if len(b) < 4 || b[1]|b[2]|b[3] != 0 {
			return -1
		}
		switch b[0] {
		case 1:
			return 8
		case 2:
			return 12
		case 4:
			return 16
		}
		return -1
	},
	size: func(p pkt) int {
		if p.seq > 1 {
			return 0
		}
		if p.reply {
			return 92 - 12 - ivLen
		}
		return 148 - 8 - ivLen
	},
}

// stunShape is a TURN send or data indication, what a video call through a
// relay looks like.
var stunShape = fixed(24, func(p pkt, n int) []byte {
	t := byte(0x16)
	if p.reply {
		t = 0x17
	}
	return cat([]byte{0, t}, be16(n+4), []byte{0x21, 0x12, 0xa4, 0x42}, randBytes(12), []byte{0, 0x13}, be16(n))
})

// dtlsShape is DTLS 1.2 records, as WebRTC and some VPNs send.
var dtlsShape = fixed(13, func(p pkt, n int) []byte {
	seq := binary.BigEndian.AppendUint32(nil, p.seq)
	if p.seq <= 1 {
		return cat([]byte{0x16, 0xfe, 0xff, 0, 0, 0, 0}, seq, be16(n))
	}
	return cat([]byte{0x17, 0xfe, 0xfd, 0, 1, 0, 0}, seq, be16(n))
})

// The tunnels' own packets, header by header as the kernel builds them,
// around an inner packet that goes nowhere if anything unwraps it.

func inner4(n int) []byte {
	h := make([]byte, 20)
	h[0] = 0x45
	binary.BigEndian.PutUint16(h[2:], uint16(20+n))
	h[8] = 1                                         // TTL: dies at the first hop
	h[9] = 17                                        // carries UDP
	copy(h[12:], []byte{192, 0, 2, 1, 192, 0, 2, 2}) // documentation addresses
	binary.BigEndian.PutUint16(h[10:], onesComp(h))
	return h
}

func inner6(next byte, n int) []byte {
	h := make([]byte, 40)
	h[0] = 0x60
	binary.BigEndian.PutUint16(h[4:], uint16(n))
	h[6], h[7] = next, 1
	copy(h[8:], []byte{0x20, 0x01, 0x0d, 0xb8})
	copy(h[24:], []byte{0x20, 0x01, 0x0d, 0xb8})
	h[23], h[39] = 1, 2
	return h
}

func innerEth(n int) []byte {
	return cat([]byte{2, 0, 0, 0, 0, 2, 2, 0, 0, 0, 0, 1, 8, 0}, inner4(n))
}

var (
	vxlanShape = fixed(42, func(p pkt, n int) []byte {
		return cat([]byte{8, 0, 0, 0}, p.key[24:27], []byte{0}, innerEth(n))
	})
	geneveShape = fixed(42, func(p pkt, n int) []byte {
		return cat([]byte{0, 0, 0x65, 0x58}, p.key[24:27], []byte{0}, innerEth(n))
	})
	l2tpUDPShape = fixed(46, func(p pkt, n int) []byte {
		return cat([]byte{0, 3, 0, 0}, p.key[24:28], make([]byte, 4), innerEth(n))
	})

	icmpShape = fixed(8, func(p pkt, _ int) []byte {
		t := byte(8)
		if p.reply {
			t = 0
		}
		return cat([]byte{t, 0, 0, 0}, p.key[28:30], be16(int(p.seq))) // checksum set by the sender
	})
	ipipShape = fixed(20, func(_ pkt, n int) []byte { return inner4(n) })
	sitShape  = fixed(40, func(_ pkt, n int) []byte { return inner6(17, n) })
	// 6to4: IPv6 over IPv4, and an IPv4 packet in it.
	sit4Shape  = fixed(60, func(_ pkt, n int) []byte { return cat(inner6(4, n+20), inner4(n)) })
	greShape   = fixed(28, func(p pkt, n int) []byte { return cat([]byte{0x20, 0, 8, 0}, p.key[24:28], inner4(n)) })
	greNoise   = fixed(8, func(p pkt, _ int) []byte { return cat([]byte{0x20, 0, 8, 0}, p.key[24:28]) })
	greTapSh   = fixed(42, func(p pkt, n int) []byte { return cat([]byte{0x20, 0, 0x65, 0x58}, p.key[24:28], innerEth(n)) })
	eoipShape  = fixed(42, func(p pkt, n int) []byte { return cat([]byte{0x20, 1, 0x64, 0}, be16(n+34), p.key[24:26], innerEth(n)) })
	l2tpShape  = fixed(42, func(p pkt, n int) []byte { return cat(p.key[24:28], make([]byte, 4), innerEth(n)) })
	espShape   = fixed(8, func(p pkt, _ int) []byte { return binary.BigEndian.AppendUint32(p.key[24:28:28], p.seq) })
	fakeTCPSeg = shape{
		// PSH-ACK segments of one connection, the numbers following the
		// bytes sent. The handshake goes first (see the raw senders).
		wrap: func(p pkt, body []byte) []byte {
			n := uint32(len(body))
			mine, theirs := fakeISN(p.key, p.reply), fakeISN(p.key, !p.reply)
			acked := (p.seq - 1) * n
			if p.reply {
				acked = p.seq * n
			}
			return append(fakeSegment(p.reply, 0x18, mine+1+(p.seq-1)*n, theirs+1+acked), body...)
		},
		off: func(b []byte) int {
			if len(b) < 20 {
				return -1
			}
			return int(b[12]>>4) * 4
		},
	}
)

// FakeTCP's ports: the initiator's is outside what kernels hand out, so its
// segments can be told apart from real connections.
const (
	fakeTCPFrom = 62001
	fakeTCPTo   = 443
)

func fakeISN(k Key, reply bool) uint32 {
	if reply {
		return binary.BigEndian.Uint32(k[4:])
	}
	return binary.BigEndian.Uint32(k[8:])
}

func fakeSegment(reply bool, flags byte, seq, ack uint32) []byte {
	from, to := fakeTCPFrom, fakeTCPTo
	if reply {
		from, to = to, from
	}
	h := make([]byte, 20)
	binary.BigEndian.PutUint16(h[0:], uint16(from))
	binary.BigEndian.PutUint16(h[2:], uint16(to))
	binary.BigEndian.PutUint32(h[4:], seq)
	binary.BigEndian.PutUint32(h[8:], ack)
	h[12], h[13] = 0x50, flags
	binary.BigEndian.PutUint16(h[14:], 0xffff)
	return h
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

// ---------- streams ----------

// A TCP method opens like something and then frames its records the way
// that thing does.
type streamKind byte

const (
	streamNoise streamKind = iota // no byte that isn't random
	streamTLS                     // hello, then application data records
	streamWS                      // HTTP upgrade, then WebSocket frames
	streamSSH                     // banner, then length-prefixed packets
)

const maxRecord = 40 << 10

// stream carries frames over one TCP connection in a method's shape. One
// goroutine may read while another writes.
type stream struct {
	c      net.Conn
	br     *bufio.Reader
	s      *sealer
	kind   streamKind
	server bool
	tiny   bool // the next write goes out in small pieces
	opened bool // the reader is past the far end's opening
}

func newStream(c net.Conn, s *sealer) *stream {
	return &stream{c: c, br: bufio.NewReaderSize(c, 64<<10), s: s}
}

// dial opens the client side: the method's opening bytes, in the pieces it
// wants on the wire.
func (t *stream) dial(m Method) error {
	t.kind, t.tiny = m.stream, m.tiny
	if m.hello == nil {
		return nil
	}
	for i, part := range m.hello() {
		if i > 0 {
			time.Sleep(15 * time.Millisecond) // a segment of its own
		}
		if _, err := t.c.Write(part); err != nil {
			return err
		}
	}
	return nil
}

// accept works out the shape from the client's first bytes. A noise opening
// never starts like one of the others (see write).
func (t *stream) accept() error {
	t.server = true
	b, err := t.br.Peek(4)
	if err != nil {
		return err
	}
	switch {
	case b[0] == 0x16:
		t.kind = streamTLS
	case string(b) == "GET ":
		t.kind = streamWS
	case string(b) == "SSH-":
		t.kind = streamSSH
	}
	return nil
}

func (t *stream) write(plain []byte) error {
	var rec []byte
	switch t.kind {
	case streamNoise:
		for {
			rec = t.s.seal(append(be16(len(plain)), plain...))
			if rec[0] != 0x16 && rec[0] != 'G' && rec[0] != 'S' {
				break
			}
		}
	case streamTLS:
		b := t.s.seal(plain)
		rec = cat([]byte{0x17, 3, 3}, be16(len(b)), b)
	case streamWS:
		b := t.s.seal(plain)
		if t.server {
			rec = cat([]byte{0x82, 126}, be16(len(b)), b)
		} else {
			rec = cat([]byte{0x82, 0x80 | 126}, be16(len(b)), randBytes(4), b)
		}
	case streamSSH:
		b := t.s.seal(plain)
		rec = cat([]byte{0, 0}, be16(len(b)), b)
	}
	if t.tiny {
		t.tiny = false
		for range 12 {
			n := 1 + int(randBytes(1)[0])%7
			if _, err := t.c.Write(rec[:n]); err != nil {
				return err
			}
			rec = rec[n:]
			time.Sleep(3 * time.Millisecond)
		}
	}
	_, err := t.c.Write(rec)
	return err
}

func (t *stream) read() ([]byte, error) {
	sealed := func(n int) ([]byte, error) {
		if n < ivLen || n > maxRecord {
			return nil, errors.New("bad record")
		}
		b := make([]byte, n)
		if _, err := io.ReadFull(t.br, b); err != nil {
			return nil, err
		}
		return t.s.open(b), nil
	}
	var h [8]byte
	switch t.kind {
	case streamTLS:
		for {
			if _, err := io.ReadFull(t.br, h[:5]); err != nil {
				return nil, err
			}
			n := int(binary.BigEndian.Uint16(h[3:]))
			if h[0] == 0x17 {
				return sealed(n)
			}
			if h[0] != 0x16 && h[0] != 0x14 { // an alert: a real TLS server is there
				return nil, errors.New("not the responder")
			}
			if _, err := t.br.Discard(n); err != nil {
				return nil, err
			}
			if err := t.answer(serverHello); err != nil {
				return nil, err
			}
		}
	case streamWS:
		if !t.opened {
			for {
				l, err := t.br.ReadSlice('\n')
				if err != nil {
					return nil, err
				}
				if len(bytes.TrimSpace(l)) == 0 {
					break
				}
			}
			if err := t.answer(func() []byte {
				return []byte("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n\r\n")
			}); err != nil {
				return nil, err
			}
		}
		if _, err := io.ReadFull(t.br, h[:4]); err != nil {
			return nil, err
		}
		if h[0] != 0x82 || h[1]&0x7f != 126 {
			return nil, errors.New("not the responder")
		}
		if h[1]&0x80 != 0 {
			t.br.Discard(4)
		}
		return sealed(int(binary.BigEndian.Uint16(h[2:])))
	case streamSSH:
		if !t.opened {
			if _, err := t.br.ReadSlice('\n'); err != nil {
				return nil, err
			}
			if err := t.answer(func() []byte { return []byte(sshBanner) }); err != nil {
				return nil, err
			}
		}
		if _, err := io.ReadFull(t.br, h[:4]); err != nil {
			return nil, err
		}
		return sealed(int(min(binary.BigEndian.Uint32(h[:]), maxRecord+1)))
	}
	var iv [ivLen]byte
	if _, err := io.ReadFull(t.br, iv[:]); err != nil {
		return nil, err
	}
	ctr := cipher.NewCTR(t.s.blk, iv[:])
	if _, err := io.ReadFull(t.br, h[:2]); err != nil {
		return nil, err
	}
	ctr.XORKeyStream(h[:2], h[:2])
	n := int(binary.BigEndian.Uint16(h[:]))
	if n < HeaderLen || n > maxRecord {
		return nil, errors.New("not the responder")
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(t.br, b); err != nil {
		return nil, err
	}
	ctr.XORKeyStream(b, b)
	return b, nil
}

// answer sends the server's side of the opening, once.
func (t *stream) answer(b func() []byte) error {
	if t.opened {
		return nil
	}
	t.opened = true
	if !t.server {
		return nil
	}
	_, err := t.c.Write(b())
	return err
}

const sshBanner = "SSH-2.0-OpenSSH_9.6p1 Ubuntu-3ubuntu13\r\n"

func sshHello() [][]byte { return [][]byte{[]byte(sshBanner)} }

func wsHello() [][]byte {
	return [][]byte{[]byte("GET /ws HTTP/1.1\r\nHost: " + NameWorld + "\r\nUser-Agent: Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36\r\n" +
		"Upgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n")}
}

// captured keeps what is written to it and answers nothing.
type captured struct {
	net.Conn
	b []byte
}

func (c *captured) Write(b []byte) (int, error)      { c.b = append(c.b, b...); return len(b), nil }
func (c *captured) Read([]byte) (int, error)         { return 0, io.EOF }
func (c *captured) SetDeadline(time.Time) error      { return nil }
func (c *captured) SetWriteDeadline(time.Time) error { return nil }
func (c *captured) Close() error                     { return nil }

// clientHello is the record Go's TLS opens with, the one NeoTunnel's own
// TLS tunnels put on the wire; name "" leaves the server name out.
func clientHello(name string) []byte {
	c := &captured{}
	tls.Client(c, &tls.Config{ServerName: name, InsecureSkipVerify: true, NextProtos: []string{"h2", "http/1.1"}}).Handshake()
	return c.b
}

func tlsHello(name string) func() [][]byte {
	return func() [][]byte { return [][]byte{clientHello(name)} }
}

// tlsSplit cuts the hello inside the server name, into two TCP segments.
func tlsSplit(name string) func() [][]byte {
	return func() [][]byte {
		h := clientHello(name)
		at := cutAt(h, name)
		return [][]byte{h[:at], h[at:]}
	}
}

// tlsFrag cuts it into two TLS records instead, which some filters don't
// put back together.
func tlsFrag(name string) func() [][]byte {
	return func() [][]byte {
		h := clientHello(name)
		at := cutAt(h, name)
		rec := func(b []byte) []byte { return cat(h[:3], be16(len(b)), b) }
		return [][]byte{cat(rec(h[5:at]), rec(h[at:]))}
	}
}

func cutAt(h []byte, name string) int {
	if i := bytes.Index(h, []byte(name)); i > 0 {
		return i + len(name)/2
	}
	return len(h) / 2
}

// serverHello is a TLS 1.3 ServerHello and the change-cipher-spec after it.
func serverHello() []byte {
	body := cat([]byte{3, 3}, randBytes(32), []byte{32}, randBytes(32), []byte{0x13, 1, 0}, be16(46),
		[]byte{0, 0x2b, 0, 2, 3, 4}, []byte{0, 0x33, 0, 36, 0, 0x1d, 0, 32}, randBytes(32))
	hs := cat([]byte{2, 0}, be16(len(body)), body)
	return cat([]byte{0x16, 3, 3}, be16(len(hs)), hs, []byte{0x14, 3, 3, 0, 1, 1})
}
