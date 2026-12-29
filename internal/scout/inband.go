package scout

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net"
	"strconv"
	"sync"
	"time"
)

// The tally in-band: when no agent channel can carry the responder's
// report, the initiator asks for it over a TCP method that got through,
// opened with that method's own shape so the same filter lets it pass.

// packReport is [signed frame][tag of the body][body]. The body's tag also
// covers the run id, so a report can't be replayed into another run.
func packReport(r Report, f Frame, run RunID, key Key) []byte {
	body, _ := json.Marshal(r)
	out := make([]byte, HeaderLen+macLen, HeaderLen+macLen+len(body))
	Frame{Method: f.Method, Role: f.Role, Run: run}.Encode(out, key)
	copy(out[HeaderLen:], sign(key, append(run[:], body...)))
	return append(out, body...)
}

func parseReport(b []byte, run RunID, key Key) (Report, error) {
	var rep Report
	f, err := Decode(b, key, run)
	if err != nil {
		return rep, err
	}
	if len(b) < HeaderLen+macLen || f.Role != RoleReport && f.Role != RolePeek {
		return rep, errors.New("not a report")
	}
	tag, body := b[HeaderLen:HeaderLen+macLen], b[HeaderLen+macLen:]
	if subtle.ConstantTimeCompare(tag, sign(key, append(run[:], body...))) != 1 {
		return rep, errors.New("bad report signature")
	}
	return rep, json.Unmarshal(body, &rep)
}

// fetchReport asks the responder for its tally over method m.
func fetchReport(ctx context.Context, peerIP string, s *sealer, m Method, role byte) (Report, error) {
	c, err := dialTest(ctx, net.JoinHostPort(peerIP, strconv.Itoa(m.Port)), 4*time.Second)
	if err != nil {
		return Report{}, err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(6 * time.Second))
	t := newStream(c, s)
	if err := t.dial(m); err != nil {
		return Report{}, err
	}
	ask := make([]byte, HeaderLen)
	Frame{Method: m.ID, Role: role, Run: s.run}.Encode(ask, s.key)
	if err := t.write(ask); err != nil {
		return Report{}, err
	}
	b, err := t.read()
	if err != nil {
		return Report{}, err
	}
	return parseReport(b, s.run, s.key)
}

// waitMethods are what Wait knocks with. SSH is left out: knocking on a
// real sshd every few seconds gets this server penalised or banned there.
var waitMethods = []string{"tcp-http", "tcp-tls-sni", "tcp-alt", "udp-alt", "udp-dns", "udp-quic", "udp-wg", "udp-stun"}

// Wait knocks lightly (a couple of frames per method) until the responder
// of this run answers on any of them, and reports whether it did before
// ctx ended. A path that lets nothing back never answers, so the caller
// must also offer to go on without it.
func Wait(ctx context.Context, peerIP string, run RunID, key Key) bool {
	opts := RunOptions{PerMethod: 1500 * time.Millisecond, FrameSize: 200, maxFrames: 2}
	seal := newSealer(run, key)
	for ctx.Err() == nil {
		var wg sync.WaitGroup
		hits := make([]bool, len(waitMethods))
		for i, n := range waitMethods {
			m, _ := MethodByName(n)
			wg.Add(1)
			go func() {
				defer wg.Done()
				var v clientView
				runMethod(ctx, peerIP, seal, m, opts, nil, &v)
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
