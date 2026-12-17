package obfs

import (
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/reedsolomon"
)

// FEC: on a path that loses packets, the sender follows every K data
// datagrams with M Reed-Solomon parity datagrams, and the receiver rebuilds
// up to M lost ones of the K without waiting a round trip for TCP to send
// them again. Data datagrams are sent as they come, exactly as without FEC:
// nothing waits for a block to fill, and a block still short after
// fecFlush goes out with what it has (and proportionally fewer parities).
// Only the sender is configured; every receiver rebuilds, and one without
// FEC ignores the parities, so turning it on needs nothing of the far end.
//
// A block is named by its data datagrams' sequence numbers, which the
// parity carries: first(8) k(1) m(1) j(1) delta(k) shard. A shard is a
// data packet behind its length (2 bytes), all padded to the longest.

const (
	typeParity = 3

	fecMaxK   = 32
	fecMaxM   = 32
	fecFlush  = 5 * time.Millisecond
	fecHeader = 11 // first, k, m, j
	// FECOverhead is what a parity datagram carries beyond the longest data
	// packet of its block: the tunnel's MTU leaves room for it.
	FECOverhead = fecHeader + fecMaxK + 2

	fecRing = 1024 // data packets a receiver keeps for rebuilding
	// fecActive is how long after the last parity a receiver keeps copies of
	// data packets: it keeps none from a sender that doesn't use FEC.
	fecActive = 30 * time.Second
	fecBlocks = 64 // blocks a receiver waits on for more parities
)

// ParseFEC reads "K:M" (data:parity), e.g. "10:5"; "" is off.
func ParseFEC(s string) (k, m int, err error) {
	if s == "" {
		return 0, 0, nil
	}
	a, b, ok := strings.Cut(s, ":")
	k, err1 := strconv.Atoi(a)
	m, err2 := strconv.Atoi(b)
	if !ok || err1 != nil || err2 != nil || k < 1 || k > fecMaxK || m < 1 || m > fecMaxM {
		return 0, 0, fmt.Errorf("FEC must be K:M with K 1-%d data and M 1-%d parity packets, e.g. 10:5", fecMaxK, fecMaxM)
	}
	return k, m, nil
}

// encoders caches a Reed-Solomon coder per block shape.
type encoders map[[2]int]reedsolomon.Encoder

func (e encoders) get(k, m int) (reedsolomon.Encoder, error) {
	if c, ok := e[[2]int{k, m}]; ok {
		return c, nil
	}
	c, err := reedsolomon.New(k, m)
	if err != nil {
		return nil, err
	}
	e[[2]int{k, m}] = c
	return c, nil
}

// fecSender collects the data packets of the block being sent.
type fecSender struct {
	mu      sync.Mutex
	k, m    int
	first   uint64
	n       int
	delta   [fecMaxK]byte
	data    [fecMaxK][]byte // copies, behind their length
	longest int
	since   time.Time
	enc     encoders
	pbuf    [fecMaxM][]byte // parity datagram payloads
	shards  [fecMaxK + fecMaxM][]byte
}

func newFECSender(k, m int) *fecSender {
	return &fecSender{k: k, m: m, enc: encoders{}}
}

// add records a data packet sent with sequence number seq. It returns the
// parities to send when the block is complete (and when seq can't join it).
func (f *fecSender) add(seq uint64, pkt []byte, emit func(parity []byte)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.n > 0 && seq-f.first > 255 {
		f.flush(emit)
	}
	if f.n == 0 {
		f.first, f.since, f.longest = seq, time.Now(), 0
	}
	d := f.data[f.n]
	if cap(d) < 2+len(pkt) {
		d = make([]byte, 2+len(pkt), max(2+len(pkt), 1600))
	}
	d = d[:2+len(pkt)]
	binary.BigEndian.PutUint16(d, uint16(len(pkt)))
	copy(d[2:], pkt)
	f.data[f.n] = d
	f.delta[f.n] = byte(seq - f.first)
	f.longest = max(f.longest, len(d))
	f.n++
	if f.n == f.k {
		f.flush(emit)
	}
}

// tick sends the parities of a block that has waited fecFlush.
func (f *fecSender) tick(emit func(parity []byte)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.n > 0 && time.Since(f.since) >= fecFlush {
		f.flush(emit)
	}
}

// flush encodes the block and hands each parity to emit (which must not
// keep it). Called with mu held.
func (f *fecSender) flush(emit func(parity []byte)) {
	k := f.n
	f.n = 0
	m := (f.m*k + f.k - 1) / f.k
	enc, err := f.enc.get(k, m)
	if err != nil {
		return
	}
	L := f.longest
	shards := f.shards[:k+m]
	for i := range k {
		d := f.data[i]
		n := len(d)
		if cap(d) < L {
			nd := make([]byte, L, max(L, 1600))
			copy(nd, d)
			d = nd
			f.data[i] = d
		}
		d = d[:L]
		clear(d[n:])
		shards[i] = d
	}
	head := fecHeader + k
	for j := range m {
		p := f.pbuf[j]
		if cap(p) < head+L {
			p = make([]byte, head+L, max(head+L, 1700))
			f.pbuf[j] = p
		}
		f.pbuf[j] = p[:head+L]
		shards[k+j] = f.pbuf[j][head:]
	}
	parity := shards
	if enc.Encode(parity) != nil {
		return
	}
	for j := range m {
		p := f.pbuf[j]
		binary.BigEndian.PutUint64(p, f.first)
		p[8], p[9], p[10] = byte(k), byte(m), byte(j)
		copy(p[fecHeader:], f.delta[:k])
		emit(p)
	}
}

// fecBlock is a block a receiver has parities of.
type fecBlock struct {
	first  uint64
	k, m   int
	delta  []byte
	parity [][]byte // by index, nil until received
	got    int
	at     time.Time
}

// fecReceiver keeps recent data packets and rebuilds lost ones from
// parities. Used by the receiving goroutine only.
type fecReceiver struct {
	ring [fecRing]struct {
		seq uint64
		pkt []byte
	}
	blocks     map[uint64]*fecBlock
	lastParity time.Time
	enc        encoders
	shards     [][]byte
}

func newFECReceiver() *fecReceiver {
	return &fecReceiver{blocks: map[uint64]*fecBlock{}, enc: encoders{}}
}

// data keeps a copy of a data packet while the sender uses FEC.
func (r *fecReceiver) data(seq uint64, pkt []byte) {
	if time.Since(r.lastParity) > fecActive {
		return
	}
	s := &r.ring[seq%fecRing]
	if cap(s.pkt) < len(pkt) {
		s.pkt = make([]byte, len(pkt), max(len(pkt), 1600))
	}
	s.pkt = s.pkt[:len(pkt)]
	copy(s.pkt, pkt)
	s.seq = seq
}

func (r *fecReceiver) have(seq uint64) []byte {
	if s := &r.ring[seq%fecRing]; s.seq == seq && seq != 0 {
		return s.pkt
	}
	return nil
}

// parity takes a parity datagram's payload and returns the data packets it
// could rebuild, with their sequence numbers (valid until the next call).
func (r *fecReceiver) parity(p []byte, deliver func(seq uint64, pkt []byte)) {
	if len(p) < fecHeader {
		return
	}
	first := binary.BigEndian.Uint64(p)
	k, m, j := int(p[8]), int(p[9]), int(p[10])
	if k < 1 || k > fecMaxK || m < 1 || m > fecMaxM || j >= m || len(p) < fecHeader+k+2 {
		return
	}
	now := time.Now()
	if r.lastParity.IsZero() || now.Sub(r.lastParity) > fecActive {
		// The sender just turned FEC on: nothing of earlier blocks was kept.
		clear(r.blocks)
	}
	r.lastParity = now
	b := r.blocks[first]
	if b == nil {
		if len(r.blocks) >= fecBlocks {
			r.prune(now)
		}
		b = &fecBlock{first: first, k: k, m: m, delta: append([]byte(nil), p[fecHeader:fecHeader+k]...), parity: make([][]byte, m), at: now}
		r.blocks[first] = b
	}
	if b.k != k || b.m != m || b.parity[j] != nil {
		return
	}
	b.parity[j] = append([]byte(nil), p[fecHeader+k:]...)
	b.got++
	missing := 0
	for i := range k {
		if r.have(first+uint64(b.delta[i])) == nil {
			missing++
		}
	}
	switch {
	case missing == 0:
		delete(r.blocks, first)
		return
	case missing > b.got:
		return // wait for more parities
	}
	L := len(b.parity[j])
	enc, err := r.enc.get(k, m)
	if err != nil {
		return
	}
	if cap(r.shards) < k+m {
		r.shards = make([][]byte, k+m)
	}
	shards := r.shards[:k+m]
	for i := range k {
		shards[i] = nil
		if d := r.have(first + uint64(b.delta[i])); d != nil {
			if 2+len(d) > L {
				delete(r.blocks, first)
				return
			}
			s := make([]byte, L)
			binary.BigEndian.PutUint16(s, uint16(len(d)))
			copy(s[2:], d)
			shards[i] = s
		}
	}
	for i := range m {
		shards[k+i] = nil
		if pi := b.parity[i]; len(pi) == L {
			shards[k+i] = pi
		}
	}
	delete(r.blocks, first)
	if enc.ReconstructData(shards) != nil {
		return
	}
	for i := range k {
		seq := first + uint64(b.delta[i])
		if r.have(seq) != nil {
			continue
		}
		s := shards[i]
		n := int(binary.BigEndian.Uint16(s))
		if n == 0 || 2+n > len(s) {
			continue
		}
		deliver(seq, s[2:2+n])
	}
}

// prune drops the blocks waited on longest.
func (r *fecReceiver) prune(now time.Time) {
	for f, b := range r.blocks {
		if now.Sub(b.at) > time.Second || len(r.blocks) >= fecBlocks {
			delete(r.blocks, f)
		}
	}
}
