package scout

import (
	"context"
	"crypto/subtle"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strconv"
	"sync"
	"time"
)

// The tally in-band: when no agent channel can carry the responder's
// report, the initiator asks for it over a TCP method that got through,
// opened with that method's own shape so the same filter lets it pass.

const maxReport = 32 << 10

// writeReport sends [2-byte length][signed frame][tag of the body][body].
// The body's tag also covers the run id, so a report can't be replayed
// into another run.
func writeReport(w io.Writer, r Report, method byte, run RunID, key Key) error {
	body, err := json.Marshal(r)
	if err != nil {
		return err
	}
	n := HeaderLen + macLen + len(body)
	if n > maxReport {
		return errors.New("report too long")
	}
	out := make([]byte, 2+n)
	binary.BigEndian.PutUint16(out, uint16(n))
	Frame{Method: method, Role: RoleReport, Run: run}.Encode(out[2:], key)
	copy(out[2+HeaderLen:], sign(key, append(run[:], body...)))
	copy(out[2+HeaderLen+macLen:], body)
	_, err = w.Write(out)
	return err
}

func readReport(r io.Reader, run RunID, key Key) (Report, error) {
	var rep Report
	l := make([]byte, 2)
	if _, err := io.ReadFull(r, l); err != nil {
		return rep, err
	}
	n := int(binary.BigEndian.Uint16(l))
	if n < HeaderLen+macLen || n > maxReport {
		return rep, errors.New("bad report length")
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return rep, err
	}
	f, err := Decode(b, key, run)
	if err != nil {
		return rep, err
	}
	tag, body := b[HeaderLen:HeaderLen+macLen], b[HeaderLen+macLen:]
	if f.Role != RoleReport || subtle.ConstantTimeCompare(tag, sign(key, append(run[:], body...))) != 1 {
		return rep, errors.New("bad report signature")
	}
	return rep, json.Unmarshal(body, &rep)
}

// fetchReport asks the responder for its tally over method m.
func fetchReport(ctx context.Context, peerIP string, run RunID, key Key, m Method) (Report, error) {
	d := net.Dialer{Timeout: 4 * time.Second}
	c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(peerIP, strconv.Itoa(m.Port)))
	if err != nil {
		return Report{}, err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(6 * time.Second))
	if err := openShape(c, m); err != nil {
		return Report{}, err
	}
	out := make([]byte, 2+HeaderLen)
	binary.BigEndian.PutUint16(out, HeaderLen)
	Frame{Method: m.ID, Role: RoleReport, Run: run}.Encode(out[2:], key)
	if _, err := c.Write(out); err != nil {
		return Report{}, err
	}
	return readReport(c, run, key)
}

// waitMethods are what Wait knocks with. SSH is left out: knocking on a
// real sshd every few seconds gets this server penalised or banned there.
var waitMethods = []string{"tcp-http", "tcp-tls-sni", "udp-dns", "udp-quic", "udp-wg", "udp-stun"}

// Wait knocks lightly (a couple of frames per method) until the responder
// of this run answers on any of them, and reports whether it did before
// ctx ended. A path that lets nothing back never answers, so the caller
// must also offer to go on without it.
func Wait(ctx context.Context, peerIP string, run RunID, key Key) bool {
	opts := RunOptions{PerMethod: 1500 * time.Millisecond, FrameSize: 200, maxFrames: 2}
	for ctx.Err() == nil {
		var wg sync.WaitGroup
		hits := make([]bool, len(waitMethods))
		for i, n := range waitMethods {
			m, _ := MethodByName(n)
			wg.Add(1)
			go func() {
				defer wg.Done()
				v := runMethod(ctx, peerIP, run, key, m, opts, nil)
				hits[i] = v.down > 0
			}()
		}
		wg.Wait()
		for _, h := range hits {
			if h {
				return true
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(1500 * time.Millisecond):
		}
	}
	return false
}
