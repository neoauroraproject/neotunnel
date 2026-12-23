// Package obfs is NeoObfs, NeoTunnel's user-space tunnel for paths where the
// kernel tunnels are filtered or recognized: IP packets travel inside UDP
// datagrams that are encrypted end to end (XChaCha20-Poly1305) and carry no
// fixed bytes at all, so to an observer every datagram, its first bytes
// included, is random noise of varying size. Kernel tunnels can be stacked
// on top of it like on any other carrier.
//
// Datagram: nonce(24) | seal( type(1) padlen(1) seq(8) time(4) | packet | padding )
//
// seq starts at the sender's clock in nanoseconds and counts up, so it keeps
// growing across restarts; the receiver rejects replays with a sliding
// window. time (unix seconds) lets a freshly started receiver refuse
// recorded old traffic.
//
// Tunnels between two servers with AES instructions use AES-128-GCM instead,
// about three times as fast, in a datagram of the same size and just as random
// to look at. GCM's nonce must never repeat, so it can't be random like
// XChaCha20's at this many packets: it is seq and 32 random bits, and the first
// 16 bytes of the datagram are those with 32 more random bits under a second
// key, which the receiver takes them back out of:
//
//	AES(key2, seq(8) random(8)) | random(8) | GCM( type padlen seq time | packet | padding )
package obfs

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	mrand "math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
)

const (
	nonceLen  = chacha20poly1305.NonceSizeX
	tagLen    = chacha20poly1305.Overhead
	headerLen = 14
	// Overhead is the size a datagram adds to the packet it carries.
	Overhead = nonceLen + tagLen + headerLen

	typeData      = 1
	typeKeepalive = 2

	windowSize = 4096 // replay window, in packets
	// maxSkew bounds the clock difference a receiver accepts when it starts
	// tracking a sender.
	maxSkew = 15 * time.Minute
)

var errAuth = errors.New("not a datagram for this tunnel")

// codec seals outgoing and opens incoming datagrams of one tunnel end.
type codec struct {
	send, recv cipher.AEAD
	// maskSend and maskRecv hide the nonces of AES-GCM (nil on XChaCha20).
	maskSend, maskRecv cipher.Block
	padding            int
	seq                uint64
	win                window
	now                func() time.Time

	// Nonces and padding sizes come from a ChaCha8 generator seeded from
	// the system, not a system call per datagram.
	rngMu sync.Mutex
	rng   *mrand.ChaCha8
}

func (c *codec) random(b []byte) {
	c.rngMu.Lock()
	c.rng.Read(b)
	c.rngMu.Unlock()
}

func newCodec(sendKey, recvKey []byte, padding int) (*codec, error) {
	s, err := chacha20poly1305.NewX(sendKey)
	if err != nil {
		return nil, err
	}
	r, err := chacha20poly1305.NewX(recvKey)
	if err != nil {
		return nil, err
	}
	if padding > 255 {
		padding = 255
	}
	var seed [32]byte
	rand.Read(seed[:])
	return &codec{send: s, recv: r, padding: padding, seq: uint64(time.Now().UnixNano()), now: time.Now, rng: mrand.NewChaCha8(seed)}, nil
}

// useAES switches a codec to AES-128-GCM, with 32 bytes of key material for
// each direction: the cipher's key, then the mask's.
func (c *codec) useAES(sendKey, recvKey []byte) error {
	var err error
	if c.send, c.maskSend, err = aesKeys(sendKey); err != nil {
		return err
	}
	c.recv, c.maskRecv, err = aesKeys(recvKey)
	return err
}

func aesKeys(k []byte) (cipher.AEAD, cipher.Block, error) {
	b, err := aes.NewCipher(k[:16])
	if err != nil {
		return nil, nil, err
	}
	gcm, err := cipher.NewGCM(b)
	if err != nil {
		return nil, nil, err
	}
	mask, err := aes.NewCipher(k[16:32])
	return gcm, mask, err
}

// room is the buffer size seal needs for a packet of n bytes.
func (c *codec) room(n int) int { return n + Overhead + c.padding }

// next takes the sequence number of the next datagram, for sealSeq.
func (c *codec) next() uint64 { return atomic.AddUint64(&c.seq, 1) }

// seal writes the datagram for pkt into dst (len(dst) >= room(len(pkt)))
// and returns it. Safe for concurrent use.
func (c *codec) seal(dst []byte, typ byte, pkt []byte, ts uint32) []byte {
	return c.sealSeq(dst, typ, pkt, ts, c.next())
}

// sealSeq is seal with a sequence number taken from next.
func (c *codec) sealSeq(dst []byte, typ byte, pkt []byte, ts uint32, seq uint64) []byte {
	pad := 0
	if c.padding > 0 {
		var b [1]byte
		c.random(b[:])
		pad = int(b[0]) % (c.padding + 1)
	}
	return c.sealPad(dst, typ, pkt, ts, seq, pad)
}

// sealPad is sealSeq with pad bytes of padding.
func (c *codec) sealPad(dst []byte, typ byte, pkt []byte, ts uint32, seq uint64, pad int) []byte {
	nonce := dst[:nonceLen]
	c.random(nonce)
	plain := dst[nonceLen : nonceLen+headerLen+len(pkt)+pad]
	plain[0], plain[1] = typ, byte(pad)
	binary.BigEndian.PutUint64(plain[2:], seq)
	binary.BigEndian.PutUint32(plain[10:], ts)
	copy(plain[headerLen:], pkt)
	clear(plain[headerLen+len(pkt):])
	if c.maskSend != nil {
		binary.BigEndian.PutUint64(nonce, seq)
		var gn [12]byte
		copy(gn[:], nonce[:12])
		c.maskSend.Encrypt(nonce[:16], nonce[:16])
		out := c.send.Seal(plain[:0], gn[:], plain, nil)
		return dst[:nonceLen+len(out)]
	}
	out := c.send.Seal(plain[:0], nonce, plain, nil)
	return dst[:nonceLen+len(out)]
}

// open authenticates and decrypts a datagram in place, returning its type
// and the packet it carries. Not safe for concurrent use.
func (c *codec) open(d []byte) (byte, []byte, error) {
	typ, pkt, _, err := c.openSeq(d)
	return typ, pkt, err
}

// openSeq is open that also returns the datagram's sequence number.
func (c *codec) openSeq(d []byte) (byte, []byte, uint64, error) {
	if len(d) < Overhead {
		return 0, nil, 0, errAuth
	}
	nonce := d[:nonceLen]
	var block [16]byte
	if c.maskRecv != nil {
		c.maskRecv.Decrypt(block[:], d[:16])
		nonce = block[:12]
	}
	plain, err := c.recv.Open(d[nonceLen:nonceLen], nonce, d[nonceLen:], nil)
	if err != nil {
		return 0, nil, 0, errAuth
	}
	typ, pad := plain[0], int(plain[1])
	seq := binary.BigEndian.Uint64(plain[2:])
	ts := int64(binary.BigEndian.Uint32(plain[10:]))
	if len(plain) < headerLen+pad {
		return 0, nil, 0, errAuth
	}
	if c.win.top == 0 {
		if d := time.Duration(c.now().Unix()-ts) * time.Second; d > maxSkew || d < -maxSkew {
			return 0, nil, 0, errAuth
		}
	}
	if !c.win.accept(seq) {
		return 0, nil, 0, errAuth
	}
	return typ, plain[headerLen : len(plain)-pad], seq, nil
}

// window is an anti-replay sliding window over sequence numbers.
type window struct {
	top  uint64 // highest accepted
	bits [windowSize / 64]uint64
}

func (w *window) accept(seq uint64) bool {
	switch {
	case w.top == 0 || seq > w.top:
		if w.top == 0 || seq-w.top >= windowSize {
			w.bits = [windowSize / 64]uint64{}
		} else {
			for s := w.top + 1; s < seq; s++ {
				w.clear(s)
			}
		}
		w.top = seq
	case w.top-seq >= windowSize, w.has(seq):
		return false
	}
	w.set(seq)
	return true
}

func (w *window) idx(s uint64) (int, uint64) {
	i := s % windowSize
	return int(i / 64), 1 << (i % 64)
}
func (w *window) set(s uint64)      { i, m := w.idx(s); w.bits[i] |= m }
func (w *window) clear(s uint64)    { i, m := w.idx(s); w.bits[i] &^= m }
func (w *window) has(s uint64) bool { i, m := w.idx(s); return w.bits[i]&m != 0 }
