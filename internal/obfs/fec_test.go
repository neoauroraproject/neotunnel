package obfs

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"neotunnel/internal/config"
)

func TestDNSFrame(t *testing.T) {
	c, _ := newCodec(bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{1}, 32), 0)
	for _, n := range []int{0, 1, 100, 1400} {
		pkt := bytes.Repeat([]byte{0xab}, n)
		buf := make([]byte, DNSOverhead+c.room(n))
		q := c.dnsFrame(buf, len(c.seal(buf[DNSOverhead:], typeData, pkt, uint32(time.Now().Unix()))))
		d, ok := dnsPayload(q)
		if !ok {
			t.Fatalf("%d bytes: not read back as a query", n)
		}
		typ, got, err := c.open(d)
		if err != nil || typ != typeData || !bytes.Equal(got, pkt) {
			t.Fatalf("%d bytes: open = %v %v", n, typ, err)
		}
		if q[2]&0x80 != 0 || q[12] != 8 || q[21] != 3 {
			t.Fatalf("not a query for a random name: % x", q[:30])
		}
	}
	for _, bad := range [][]byte{nil, make([]byte, DNSOverhead), bytes.Repeat([]byte{0xff}, 200)} {
		if _, ok := dnsPayload(bad); ok {
			t.Fatalf("accepted % x", bad[:min(len(bad), 16)])
		}
	}
}

func TestParseFEC(t *testing.T) {
	for in, want := range map[string][2]int{"": {0, 0}, "10:5": {10, 5}, "1:1": {1, 1}, "32:32": {32, 32}} {
		k, m, err := ParseFEC(in)
		if err != nil || k != want[0] || m != want[1] {
			t.Errorf("ParseFEC(%q) = %d %d %v", in, k, m, err)
		}
	}
	for _, in := range []string{"10", "0:5", "10:0", "33:1", "a:b", "10:5:1"} {
		if _, _, err := ParseFEC(in); err == nil {
			t.Errorf("ParseFEC(%q) accepted", in)
		}
	}
}

// TestFECRebuild sends blocks with some data packets lost on the way and
// checks the receiver rebuilds exactly those it can.
func TestFECRebuild(t *testing.T) {
	for _, tc := range []struct{ k, m, lose int }{{10, 5, 5}, {10, 5, 3}, {10, 3, 4}, {4, 1, 1}, {1, 1, 1}} {
		t.Run(fmt.Sprintf("%d:%d lose %d", tc.k, tc.m, tc.lose), func(t *testing.T) {
			s, r := newFECSender(tc.k, tc.m), newFECReceiver()
			r.lastParity = time.Now() // the sender's earlier parities
			sent := map[uint64][]byte{}
			var parities [][]byte
			seq := uint64(1000)
			lost := map[uint64]bool{}
			for i := range tc.k {
				pkt := make([]byte, 40+rand.IntN(1400))
				for j := range pkt {
					pkt[j] = byte(rand.Uint32())
				}
				seq += 1 + uint64(i%2) // a keepalive in between sometimes
				sent[seq] = pkt
				if i < tc.lose {
					lost[seq] = true
				} else {
					r.data(seq, pkt)
				}
				s.add(seq, pkt, func(p []byte) { parities = append(parities, append([]byte(nil), p...)) })
			}
			if len(parities) != tc.m {
				t.Fatalf("%d parities, want %d", len(parities), tc.m)
			}
			got := map[uint64][]byte{}
			for _, p := range parities {
				r.parity(p, func(seq uint64, pkt []byte) { got[seq] = append([]byte(nil), pkt...) })
			}
			if tc.lose > tc.m {
				if len(got) != 0 {
					t.Fatalf("rebuilt %d of a block that lost more than its parities", len(got))
				}
				return
			}
			if len(got) != len(lost) {
				t.Fatalf("rebuilt %d, lost %d", len(got), len(lost))
			}
			for seq := range lost {
				if !bytes.Equal(got[seq], sent[seq]) {
					t.Fatalf("seq %d rebuilt wrong", seq)
				}
			}
		})
	}
}

// TestFECShortBlock: a block still short after fecFlush goes out with the
// parities its size earns.
func TestFECShortBlock(t *testing.T) {
	s := newFECSender(10, 5)
	var n int
	emit := func([]byte) { n++ }
	s.add(1, []byte("one"), emit)
	s.add(2, []byte("two"), emit)
	s.tick(emit)
	if n != 0 {
		t.Fatalf("flushed before %v", fecFlush)
	}
	time.Sleep(fecFlush + time.Millisecond)
	s.tick(emit)
	if n != 1 { // ceil(5*2/10)
		t.Fatalf("%d parities for 2 of 10, want 1", n)
	}
}

func TestConfigConstants(t *testing.T) {
	if config.DNSCarrierOverhead != DNSOverhead || config.FECOverhead != FECOverhead || config.CarrierDNS != CarrierDNS {
		t.Fatalf("config's NeoObfs constants differ from the package's")
	}
}
