package relay

import (
	"net"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"neotunnel/internal/config"
	"neotunnel/internal/transport"
)

// flood is a service that sends without end, and how many it serves now.
func flood(t *testing.T) (uint16, *atomic.Int32) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var open atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			open.Add(1)
			go func() {
				defer open.Add(-1)
				defer c.Close()
				b := make([]byte, 64<<10)
				for {
					if _, err := c.Write(b); err != nil {
						return
					}
				}
			}()
		}
	}()
	return uint16(ln.Addr().(*net.TCPAddr).Port), &open
}

// Users who stop reading in the middle of a download (a speed test closed
// on a phone, a line that died) must not hold back the others for good.
func TestStalledUsersDontBlockSession(t *testing.T) {
	target, _ := flood(t)
	secret := config.NewSecret()
	port, entry, _ := sessionPair(t, config.KindStreamTCP, false, secret, secret, target)
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))
	// Both sessions first, so the users spread over them and neither is
	// left free for the ones who come later.
	for range 100 {
		if st, _ := entry.State("t1"); st.Sessions == 2 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	for range 50 { // more than either session has room for
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
	}
	works := func() error {
		if _, err := entry.Ping("t1", 2*time.Second); err != nil {
			return err
		}
		c, err := net.Dial("tcp", addr)
		if err != nil {
			return err
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(2 * time.Second))
		_, err = c.Read(make([]byte, 1024))
		return err
	}
	// Until nothing more comes in: the users hold all they can, or their
	// sessions are full.
	start := time.Now()
	for last := uint64(0); time.Since(start) < time.Minute; time.Sleep(time.Second) {
		st, _ := entry.State("t1")
		if st.Rx > 100<<20 && st.Rx-last < 1<<20 {
			break
		}
		last = st.Rx
	}
	st, _ := entry.State("t1")
	t.Logf("%.1fs: %d MB in, %d streams", time.Since(start).Seconds(), st.Rx>>20, st.Streams)
	// Then it must work, for a few seconds in a row.
	start = time.Now()
	good := time.Time{}
	for time.Since(start) < 25*time.Second {
		if err := works(); err != nil {
			t.Logf("after %.1fs: %v", time.Since(start).Seconds(), err)
			good = time.Time{}
		} else if good.IsZero() {
			good = time.Now()
		} else if time.Since(good) > 4*time.Second {
			t.Logf("works since %.1fs", good.Sub(start).Seconds())
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatal("the sessions stayed blocked")
}

// A user who leaves in the middle of a download ends the service's
// connection at the exit too.
func TestAbortedDownloadEnds(t *testing.T) {
	was := transport.AbandonAfter
	transport.AbandonAfter = 2 * time.Second
	defer func() { transport.AbandonAfter = was }()
	target, open := flood(t)
	secret := config.NewSecret()
	port, _, exit := sessionPair(t, config.KindStreamTCP, false, secret, secret, target)
	for range 10 {
		c, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port))))
		if err != nil {
			t.Fatal(err)
		}
		c.Read(make([]byte, 1024))
		c.Close()
	}
	for range 200 {
		if st, _ := exit.State("t1"); open.Load() == 0 && st.Streams == 0 {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	st, _ := exit.State("t1")
	t.Fatalf("%d connections to the service and %d streams stay open", open.Load(), st.Streams)
}
