package transport

import (
	"cmp"
	"io"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xtaci/smux"
)

// A session's receive buffer (smuxConfig's MaxReceiveBuffer) is shared by its
// streams. Users who stop reading in the middle of a download (a speed test
// closed on a phone, a line that died) leave a full window each in it, and
// once it is full smux reads nothing more from the session: every user on it
// hangs, and its keepalive leaves such a session open on purpose. So each
// session is watched, and when its reads stop for lack of room the users who
// take nothing at all are cut off, which frees what they held. While there is
// room nobody is cut: a paused download may stay paused.

//
// The other side of it: a user who leaves in the middle of a download closes
// the stream, which to the far end looks the same as a user who only finished
// sending. The far end's writer then waits for room that never comes, and the
// service's connection would stay open with it. So a stream whose peer has
// finished and takes nothing for AbandonAfter is closed.

// AbandonAfter is long because the far end tells of the bytes its user took
// only every 2 MiB. A variable for tests.
var AbandonAfter = 2 * time.Minute

const (
	stallTick = 500 * time.Millisecond
	// stallTicks is how many checks in a row must find the session not
	// reading before users are cut.
	stallTicks = 4
	// stuckAfter is how long a user must have taken nothing to be cut.
	stuckAfter = 5 * time.Second
)

// watched is a session's connection that adds up how long the session goes
// without reading from it.
type watched struct {
	net.Conn
	mu    sync.Mutex
	since time.Time // when the last read ended; zero while one waits for data
	away  time.Duration
}

func (w *watched) Read(p []byte) (int, error) {
	w.mu.Lock()
	if !w.since.IsZero() {
		w.away += time.Since(w.since)
		w.since = time.Time{}
	}
	w.mu.Unlock()
	n, err := w.Conn.Read(p)
	w.mu.Lock()
	w.since = time.Now()
	w.mu.Unlock()
	return n, err
}

// takeAway is how long the session went without reading since the last call.
func (w *watched) takeAway(now time.Time) time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	d := w.away
	w.away = 0
	if !w.since.IsZero() {
		d += now.Sub(w.since)
		w.since = now
	}
	return d
}

// session is one smux session and where its streams' data goes.
type session struct {
	*smux.Session
	name string // the tunnel's
	conn *watched

	mu      sync.Mutex
	streams map[*Stream]struct{}
}

func newSession(name string, c net.Conn, start func(io.ReadWriteCloser, *smux.Config) (*smux.Session, error)) (*session, error) {
	s := &session{name: name, conn: &watched{Conn: c}, streams: map[*Stream]struct{}{}}
	var err error
	if s.Session, err = start(s.conn, smuxConfig()); err != nil {
		return nil, err
	}
	go s.watch()
	return s, nil
}

// stream wraps a stream of s and follows it until it is closed.
func (s *session) stream(st *smux.Stream) *Stream {
	x := &Stream{Stream: st, sess: s}
	s.mu.Lock()
	s.streams[x] = struct{}{}
	s.mu.Unlock()
	return x
}

// closeAbandoned closes the streams whose user has left (see AbandonAfter).
func (s *session) closeAbandoned(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for st := range s.streams {
		if at := st.writing.Load(); at != 0 && st.peerDone.Load() && now.UnixNano()-at >= int64(AbandonAfter) {
			go st.Close()
		}
	}
}

// watch frees the session when users who take nothing have stopped it.
func (s *session) watch() {
	t := time.NewTicker(stallTick)
	defer t.Stop()
	last, stalled := time.Now(), 0
	for {
		select {
		case <-s.CloseChan():
			return
		case now := <-t.C:
			away, took := s.conn.takeAway(now), now.Sub(last)
			last = now
			s.closeAbandoned(now)
			if away < took*9/10 {
				// Step by step: the other stuck users may fill the room a
				// cut made at once, and then the next cut shouldn't wait.
				stalled = max(0, stalled-1)
				continue
			}
			if stalled = min(stalled+1, stallTicks); stalled < stallTicks {
				continue
			}
			if n := s.cutStuck(now); n > 0 {
				Note(s.name, "users who stopped reading held back a whole session; cut %d of them off", n)
			}
		}
	}
}

// cutStuck closes connections that have taken nothing for stuckAfter, the
// longest stuck first, until those left can't fill more than half of the
// session's buffer (at least one goes), and returns how many.
func (s *session) cutStuck(now time.Time) int {
	type stuck struct {
		k     *sink
		since int64
	}
	var all []stuck
	s.mu.Lock()
	for st := range s.streams {
		k := st.sink.Load()
		if k == nil {
			continue
		}
		if at := k.since.Load(); at != 0 && now.UnixNano()-at >= int64(stuckAfter) {
			all = append(all, stuck{k, at})
		}
	}
	s.mu.Unlock()
	slices.SortFunc(all, func(a, b stuck) int { return cmp.Compare(a.since, b.since) })
	all = all[:max(len(all)-maxReceive/maxStream/2, min(len(all), 1))]
	for _, x := range all {
		// The write in progress fails, which ends the copy and its stream.
		if c, ok := x.k.w.(io.Closer); ok {
			c.Close()
		}
	}
	return len(all)
}

// sink is where a stream's data goes: the user's (or the service's)
// connection.
type sink struct {
	w     io.Writer
	since atomic.Int64 // when the write in progress began (unix ns), 0 = none
}

func (k *sink) Write(p []byte) (int, error) {
	k.since.Store(time.Now().UnixNano())
	n, err := k.w.Write(p)
	k.since.Store(0)
	return n, err
}

// Stream is one stream of a session as a net.Conn that half-closes.
type Stream struct {
	*smux.Stream
	sess     *session
	sink     atomic.Pointer[sink] // where WriteTo sends its data
	peerDone atomic.Bool          // the far end finished sending
	writing  atomic.Int64         // when the Write in progress began (unix ns), 0 = none
}

// WriteTo ends cleanly at the far end's end of data (smux reports io.EOF,
// which a copy would take for a broken connection).
func (s *Stream) WriteTo(w io.Writer) (int64, error) {
	k := &sink{w: w}
	s.sink.Store(k)
	defer s.sink.Store(nil)
	n, err := s.Stream.WriteTo(k)
	if err == io.EOF {
		err = nil
	}
	if err == nil {
		s.peerDone.Store(true)
	}
	return n, err
}

func (s *Stream) Write(p []byte) (int, error) {
	s.writing.Store(time.Now().UnixNano())
	n, err := s.Stream.Write(p)
	s.writing.Store(0)
	return n, err
}

func (s *Stream) Close() error {
	s.sess.mu.Lock()
	delete(s.sess.streams, s)
	s.sess.mu.Unlock()
	return s.Stream.Close()
}
