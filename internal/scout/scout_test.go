package scout

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/netip"
	"testing"
	"time"
)

// A responder and a runner over loopback: every userspace method whose
// port the responder could bind must pass both ways.
func TestLoopbackUserspace(t *testing.T) {
	run, key := NewRunID(), NewKey()
	post, err := StartPost(PostConfig{Run: run, Key: key, Peer: netip.MustParseAddr("127.0.0.1"), Duration: 20 * time.Second})
	if err != nil {
		t.Fatalf("start post: %v", err)
	}
	defer post.Stop()

	busy := map[string]bool{}
	for _, b := range post.Report().Busy {
		busy[b] = true
	}

	res := Run(context.Background(), "127.0.0.1", run, key, RunOptions{PerMethod: 400 * time.Millisecond, FrameSize: 300},
		func() (Report, error) { return post.Report(), nil })

	tested := 0
	for _, m := range res.Methods {
		if m.Cat == CatRaw {
			continue // no raw on loopback in the test
		}
		proto := "tcp"
		if m.Cat == CatUDP {
			proto = "udp"
		}
		if busy[fmt.Sprintf("%s/%d", proto, m.Port)] {
			t.Logf("%s: port busy, skipped", m.Name)
			continue
		}
		// A well-known port (<1024) may be held or intercepted by an OS
		// service on a developer machine; the Linux Docker e2e covers
		// those as root. Here, assert only on the private high ports.
		if m.Port < 1024 {
			continue
		}
		tested++
		if !m.Up || !m.Down {
			t.Errorf("%s: up=%v down=%v err=%q — expected both ways", m.Name, m.Up, m.Down, m.Err)
		}
		if m.Grade < GradeStable {
			t.Errorf("%s: grade %d, want >= stable (up=%d down=%d durable=%v)", m.Name, m.Grade, m.UpCount, m.DownCount, m.Durable)
		}
	}
	if tested == 0 {
		t.Skip("no userspace port could be bound in this environment")
	}
	t.Logf("tested %d methods, best=%q", tested, res.Best)
}

// A wrong key must never be counted as a pass.
func TestWrongKeyRejected(t *testing.T) {
	run := NewRunID()
	k1, k2 := NewKey(), NewKey()
	f := Frame{Method: 1, Role: RoleProbe, Run: run, Seq: 1}
	b := make([]byte, HeaderLen)
	f.Encode(b, k1)
	if _, err := Decode(b, k2, run); err == nil {
		t.Fatal("a frame signed with another key was accepted")
	}
	if _, err := Decode(b, k1, NewRunID()); err == nil {
		t.Fatal("a frame of another run was accepted")
	}
	if got, err := Decode(b, k1, run); err != nil || got.Seq != 1 {
		t.Fatalf("round trip: %v %+v", err, got)
	}
}

// The in-band tally survives the trip and is refused under another run or
// key, or when its body was changed.
func TestReportInBand(t *testing.T) {
	run, key := NewRunID(), NewKey()
	in := Report{Run: run.String(), Seen: map[string]Seen{"gre": {Count: 7, Bytes: 700}}, Busy: []string{"tcp/443"}}
	raw := packReport(in, Frame{Method: 1, Role: RoleReport}, run, key)
	out, err := parseReport(raw, run, key)
	if err != nil || out.Seen["gre"].Count != 7 || len(out.Busy) != 1 {
		t.Fatalf("round trip: %v %+v", err, out)
	}
	if _, err := parseReport(raw, NewRunID(), key); err == nil {
		t.Error("a report of another run was accepted")
	}
	if _, err := parseReport(raw, run, NewKey()); err == nil {
		t.Error("a report signed with another key was accepted")
	}
	raw[len(raw)-3] ^= 1
	if _, err := parseReport(raw, run, key); err == nil {
		t.Error("a changed report was accepted")
	}
}

// Every packet shape gives its frame back, both ways, and no two methods on
// one port or protocol take each other's.
func TestShapes(t *testing.T) {
	s := newSealer(NewRunID(), NewKey())
	names := map[string]bool{}
	for _, m := range Catalog {
		if names[m.Name] {
			t.Errorf("%s is in the catalog twice", m.Name)
		}
		names[m.Name] = true
		if m.Cat == CatTCP {
			continue
		}
		for _, role := range []byte{RoleProbe, RoleReply} {
			for seq := uint32(1); seq < 5; seq++ {
				b := s.packet(m, Frame{Method: m.ID, Role: role, Seq: seq}, 300)
				if f, _, ok := s.parse(m, b); !ok || f.Seq != seq || f.Role != role {
					t.Errorf("%s: seq %d role %d does not come back", m.Name, seq, role)
				}
				for _, o := range append(onPort[m.Port], onProto[m.Proto]...) {
					if _, _, ok := s.parse(o, b); ok && o.ID != m.ID {
						t.Errorf("%s was taken for %s", m.Name, o.Name)
					}
				}
			}
		}
	}
	wg, _ := MethodByName("udp-wg")
	if n := len(s.packet(wg, Frame{Method: wg.ID, Seq: 1}, 1200)); n != 148 {
		t.Errorf("WireGuard handshake is %d bytes, want 148", n)
	}
}

// A filter must see each TCP opening from the first byte on, and the name
// must be cut where the method says so.
func TestOpenings(t *testing.T) {
	for _, m := range Catalog {
		if m.hello == nil {
			continue
		}
		parts := m.hello()
		all := bytes.Join(parts, nil)
		if m.stream == streamTLS && (all[0] != 0x16 || all[1] != 3) {
			t.Errorf("%s does not open like TLS: % x", m.Name, all[:5])
		}
		whole := bytes.Contains(all, []byte(NameWorld))
		switch m.Name {
		case "tcp-tls":
			if whole {
				t.Error("tcp-tls shows a name")
			}
		case "tcp-tls-sni":
			if !whole {
				t.Error("tcp-tls-sni shows no name")
			}
		case "tcp-tls-split":
			if !whole || len(parts) != 2 || bytes.Contains(parts[0], []byte(NameWorld)) || bytes.Contains(parts[1], []byte(NameWorld)) {
				t.Error("tcp-tls-split does not cut the name")
			}
		case "tcp-tls-frag":
			if whole {
				t.Error("tcp-tls-frag leaves the name in one record")
			}
		}
	}
}

// A method that keeps being answered to the end is never called cut,
// however short or long the run is.
func TestDurable(t *testing.T) {
	run, key := NewRunID(), NewKey()
	post, err := StartPost(PostConfig{Run: run, Key: key, Peer: netip.MustParseAddr("127.0.0.1"), Duration: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer post.Stop()
	for _, per := range []time.Duration{500 * time.Millisecond, 2 * time.Second} {
		res := Run(context.Background(), "127.0.0.1", run, key, RunOptions{PerMethod: per, Only: []string{"udp-alt", "tcp-alt"}}, nil)
		for _, m := range res.Methods {
			if m.Skipped {
				continue
			}
			if m.Grade < GradeStable || m.Lossy {
				t.Errorf("per %s: %s got grade %d (sent %d, back %d, lossy %v)", per, m.Name, m.Grade, m.Sent, m.DownCount, m.Lossy)
			}
		}
	}
}

// A taken port is tested on its stand-in.
func TestTakenPort(t *testing.T) {
	l, err := net.Listen("tcp", ":8443")
	if err != nil {
		t.Skip("8443 is in use")
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	run, key := NewRunID(), NewKey()
	post, err := StartPost(PostConfig{Run: run, Key: key, Peer: netip.MustParseAddr("127.0.0.1"), Duration: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer post.Stop()
	res := Run(context.Background(), "127.0.0.1", run, key, RunOptions{PerMethod: 500 * time.Millisecond, Only: []string{"tcp-alt", "tcp-tls-alt"}},
		func() (Report, error) { return post.Report(), nil })
	for _, m := range res.Methods {
		if m.Alt == 0 || !m.Taken || m.Skipped || m.Grade < GradeStable || m.Build.Port != m.Alt {
			t.Errorf("%s was not tested on a stand-in: %+v", m.Name, m)
		}
	}
}

// Wait finds a responder that comes up late, and gives up with its context.
func TestWait(t *testing.T) {
	run, key := NewRunID(), NewKey()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	if Wait(ctx, "127.0.0.1", run, key) {
		t.Error("Wait found a responder that is not there")
	}
	cancel()
	time.AfterFunc(time.Second, func() {
		if p, err := StartPost(PostConfig{Run: run, Key: key, Peer: netip.MustParseAddr("127.0.0.1"), Duration: 15 * time.Second}); err == nil {
			t.Cleanup(p.Stop)
		}
	})
	ctx, cancel = context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	if !Wait(ctx, "127.0.0.1", run, key) {
		t.Error("Wait missed the responder")
	}
	time.Sleep(1100 * time.Millisecond) // the AfterFunc is done before cleanup
}
