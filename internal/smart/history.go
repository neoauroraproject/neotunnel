package smart

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"neotunnel/internal/config"
)

// A group's history: every HistoryStep the daemon writes one Point per
// group, what its members' probes said in that step and which member was
// active, to a file a day (smart-history/<group>/<YYYY-MM-DD>.jsonl, UTC),
// kept HistoryDays. The panel draws a day or a week of it; the Telegram
// reports sum it up.

// HistoryStep is the length of a step (NEOTUNNEL_SMART_STEP shortens it
// for tests, see the daemon).
var HistoryStep = 5 * time.Minute

const (
	HistoryDays = 8
	// maxRTTs caps the round trips kept for one step's p95 (a gaming
	// group's active member is probed 5 times a second: 1500 a step).
	maxRTTs = 2000
)

// acc is what a member's probes said since the last Take.
type acc struct {
	sent, got int
	rtts      []float32 // ms
	jsum      float64
	prev      float32
}

func (a *acc) add(ok bool, rtt time.Duration) {
	a.sent++
	if !ok {
		return
	}
	ms := float32(rtt.Microseconds()) / 1000
	if a.got > 0 {
		d := ms - a.prev
		if d < 0 {
			d = -d
		}
		a.jsum += float64(d)
	}
	a.prev = ms
	a.got++
	if len(a.rtts) < maxRTTs {
		a.rtts = append(a.rtts, ms)
	}
}

// MemberPoint is one member in one step: probes sent and answered, and the
// answers' average, p95 and jitter (ms).
type MemberPoint struct {
	Sent   int     `json:"s"`
	Got    int     `json:"g"`
	Avg    float32 `json:"avg,omitempty"`
	P95    float32 `json:"p95,omitempty"`
	Jitter float32 `json:"j,omitempty"`
}

// Loss is the share of the step's probes lost, in percent.
func (m MemberPoint) Loss() float64 {
	if m.Sent == 0 {
		return 0
	}
	return 100 * float64(m.Sent-m.Got) / float64(m.Sent)
}

func (a *acc) point() MemberPoint {
	p := MemberPoint{Sent: a.sent, Got: a.got}
	if len(a.rtts) > 0 {
		var sum float64
		for _, r := range a.rtts {
			sum += float64(r)
		}
		p.Avg = round1(sum / float64(len(a.rtts)))
		s := slices.Clone(a.rtts)
		slices.Sort(s)
		p.P95 = round1(float64(s[min(len(s)-1, len(s)*95/100)]))
	}
	if a.got > 1 {
		p.Jitter = round1(a.jsum / float64(a.got-1))
	}
	return p
}

func round1(f float64) float32 { return float32(float64(int(f*10+0.5)) / 10) }

// Take returns what member's probes said since the last Take, and starts
// over.
func (p *Probes) Take(name string) MemberPoint {
	p.mu.Lock()
	defer p.mu.Unlock()
	m := p.m[name]
	if m == nil {
		return MemberPoint{}
	}
	pt := m.acc.point()
	m.acc = acc{}
	return pt
}

// Point is one step of a group.
type Point struct {
	At     int64  `json:"t"`            // unix s, the step's end
	Step   int    `json:"st,omitempty"` // its length, s (0 = HistoryStep)
	Active string `json:"a"`
	// Down is how many seconds of the step no member answered.
	Down    int                    `json:"dn,omitempty"`
	Members map[string]MemberPoint `json:"m"`
}

func historyDir(group string) string {
	return filepath.Join(config.Dir, "smart-history", safeName(group))
}

// safeName keeps a group's name from leaving the history folder.
func safeName(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == 0 {
			return '_'
		}
		return r
	}, s)
	if s == "" || s == "." || s == ".." {
		return "_"
	}
	return s
}

func dayFile(dir string, t time.Time) string {
	return filepath.Join(dir, t.UTC().Format("2006-01-02")+".jsonl")
}

// AppendPoint adds p to group's history.
func AppendPoint(group string, p Point) error {
	dir := historyDir(group)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(dayFile(dir, time.Unix(p.At, 0)), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	if err2 := f.Close(); err == nil {
		err = err2
	}
	return err
}

// PruneHistory drops days older than HistoryDays, and the history of
// groups not in keep.
func PruneHistory(keep []string, now time.Time) {
	root := filepath.Join(config.Dir, "smart-history")
	dirs, err := os.ReadDir(root)
	if err != nil {
		return
	}
	want := map[string]bool{}
	for _, g := range keep {
		want[safeName(g)] = true
	}
	oldest := now.UTC().AddDate(0, 0, -HistoryDays).Format("2006-01-02")
	for _, d := range dirs {
		dir := filepath.Join(root, d.Name())
		if !want[d.Name()] {
			os.RemoveAll(dir)
			continue
		}
		fs, _ := os.ReadDir(dir)
		for _, f := range fs {
			if day := strings.TrimSuffix(f.Name(), ".jsonl"); day < oldest {
				os.Remove(filepath.Join(dir, f.Name()))
			}
		}
	}
}

// ReadHistory is group's points since then, oldest first.
func ReadHistory(group string, since time.Time) []Point {
	dir := historyDir(group)
	var out []Point
	for d := since.UTC().Truncate(24 * time.Hour); !d.After(time.Now().UTC()); d = d.Add(24 * time.Hour) {
		f, err := os.Open(dayFile(dir, d))
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			var p Point
			if json.Unmarshal(sc.Bytes(), &p) == nil && p.At > since.Unix() {
				out = append(out, p)
			}
		}
		f.Close()
	}
	return out
}

// MemberSummary is a member over a stretch of history.
type MemberSummary struct {
	Name string `json:"name"`
	// Share is the part of the time it was the active member, in percent.
	Share float64 `json:"share"`
	Sent  int     `json:"sent"`
	Got   int     `json:"got"`
	Loss  float64 `json:"loss"`
	Avg   float64 `json:"avg_ms"`
	P95   float64 `json:"p95_ms"` // the worst step's
}

// Summary sums up a group's history.
type Summary struct {
	// Up is the part of the time some member answered, in percent.
	Up      float64 `json:"up"`
	DownSec int     `json:"down_s"`
	Steps   int     `json:"steps"`
	// Switches are the moves in the stretch, ByKind counted by kind.
	Switches int            `json:"switches"`
	ByKind   map[string]int `json:"by_kind,omitempty"`
	// Active is how the active member did: its probes' loss and average.
	ActiveLoss float64         `json:"active_loss"`
	ActiveAvg  float64         `json:"active_avg_ms"`
	Members    []MemberSummary `json:"members"`
}

// Summarize sums up points and the switches since then.
func Summarize(points []Point, sws []Switch, since time.Time) Summary {
	s := Summary{Steps: len(points), ByKind: map[string]int{}}
	for _, w := range sws {
		if w.At > since.Unix() {
			s.Switches++
			s.ByKind[w.Kind]++
		}
	}
	type tally struct {
		active  int
		sent    int
		got     int
		sum     float64
		n       int
		worst95 float64
	}
	byName := map[string]*tally{}
	var order []string
	var aSent, aGot int
	var aSum float64
	var aN int
	var total float64
	for _, p := range points {
		s.DownSec += p.Down
		if p.Step > 0 {
			total += float64(p.Step)
		} else {
			total += HistoryStep.Seconds()
		}
		for name, m := range p.Members {
			t := byName[name]
			if t == nil {
				t = &tally{}
				byName[name] = t
				order = append(order, name)
			}
			t.sent += m.Sent
			t.got += m.Got
			if m.Got > 0 {
				t.sum += float64(m.Avg) * float64(m.Got)
				t.n += m.Got
			}
			t.worst95 = max(t.worst95, float64(m.P95))
			if name == p.Active {
				t.active++
				aSent += m.Sent
				aGot += m.Got
				if m.Got > 0 {
					aSum += float64(m.Avg) * float64(m.Got)
					aN += m.Got
				}
			}
		}
	}
	if total > 0 {
		s.Up = min(100, max(0, 100*(1-float64(s.DownSec)/total)))
	} else {
		s.Up = 100
	}
	if aSent > 0 {
		s.ActiveLoss = 100 * float64(aSent-aGot) / float64(aSent)
	}
	if aN > 0 {
		s.ActiveAvg = aSum / float64(aN)
	}
	slices.Sort(order)
	for _, name := range order {
		t := byName[name]
		m := MemberSummary{Name: name, Sent: t.sent, Got: t.got, P95: t.worst95}
		if len(points) > 0 {
			m.Share = 100 * float64(t.active) / float64(len(points))
		}
		if t.sent > 0 {
			m.Loss = 100 * float64(t.sent-t.got) / float64(t.sent)
		}
		if t.n > 0 {
			m.Avg = t.sum / float64(t.n)
		}
		s.Members = append(s.Members, m)
	}
	slices.SortStableFunc(s.Members, func(a, b MemberSummary) int {
		switch {
		case a.Share > b.Share:
			return -1
		case a.Share < b.Share:
			return 1
		}
		return 0
	})
	return s
}

// Downsample merges points into steps of every (for a week on a chart):
// probes add up, the average is weighted by answers, the p95 and jitter
// are the worst, and the active member is the one active most.
func Downsample(points []Point, every time.Duration) []Point {
	sec := int64(every.Seconds())
	if sec <= 0 || len(points) == 0 {
		return points
	}
	var out []Point
	var cur *Point
	var votes map[string]int
	var sums map[string]float64
	finish := func() {
		if cur == nil {
			return
		}
		best := 0
		for m, n := range votes {
			if n > best || n == best && m < cur.Active {
				cur.Active, best = m, n
			}
		}
		for m, x := range cur.Members {
			if x.Got > 0 {
				x.Avg = round1(sums[m] / float64(x.Got))
			}
			cur.Members[m] = x
		}
		out = append(out, *cur)
	}
	for _, p := range points {
		end := (p.At + sec - 1) / sec * sec
		if cur == nil || cur.At != end {
			finish()
			cur = &Point{At: end, Step: int(sec), Members: map[string]MemberPoint{}}
			votes, sums = map[string]int{}, map[string]float64{}
		}
		votes[p.Active]++
		cur.Down += p.Down
		for m, x := range p.Members {
			c := cur.Members[m]
			c.Sent += x.Sent
			c.Got += x.Got
			c.P95 = max(c.P95, x.P95)
			c.Jitter = max(c.Jitter, x.Jitter)
			sums[m] += float64(x.Avg) * float64(x.Got)
			cur.Members[m] = c
		}
	}
	finish()
	return out
}
