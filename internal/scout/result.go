package scout

import "time"

// Grade is how well a method did, worst to best. The panel colours and
// orders by it.
type Grade int

const (
	// GradeNone: nothing of ours reached the far end, either way.
	GradeNone Grade = iota
	// GradeOneWay: our bytes reached the far end but no reply came back
	// (or the reverse) — the path is open one way only.
	GradeOneWay
	// GradeCut: both ways worked at first, then the flow was cut within
	// the durability window (a filter that kills a flow after a few
	// packets).
	GradeCut
	// GradeStable: both ways held for the whole window.
	GradeStable
	// GradeFast: stable and carried a usable speed in the short transfer.
	GradeFast
)

// MethodResult is how one method did in a run.
type MethodResult struct {
	Name  string `json:"name"`
	Title string `json:"title"`
	Label string `json:"label"` // English, for terminals
	Cat   Cat    `json:"cat"`
	Port  int    `json:"port,omitempty"`
	Proto int    `json:"proto,omitempty"`

	// Up is set when the far end verified at least one of our frames
	// (known from its report, which comes over the agent channel and so
	// does not depend on the return path). UpCount is how many.
	Up      bool   `json:"up"`
	UpCount uint32 `json:"up_count"`
	// Down is set when at least one signed reply reached us. DownCount is
	// how many.
	Down      bool   `json:"down"`
	DownCount uint32 `json:"down_count"`
	// Durable is set when frames kept arriving through the whole window,
	// not only at the start.
	Durable bool `json:"durable"`
	// Mbps is measured for the TCP methods, which send as fast as they can.
	Mbps  float64 `json:"mbps,omitempty"`
	RTTms float64 `json:"rtt_ms,omitempty"`

	// Sent is how many frames went out. Lossy is set when a paced method
	// lost more than a fifth of them on the way there and back.
	Sent  uint32 `json:"sent,omitempty"`
	Lossy bool   `json:"lossy,omitempty"`

	// Taken is set when another program has the port on the far server. The
	// method is tested all the same, on that port or, when Alt is set, on
	// this one instead. Skipped is set when neither worked, so its grade
	// means nothing.
	Taken   bool `json:"taken,omitempty"`
	Alt     int  `json:"alt,omitempty"`
	Skipped bool `json:"skipped,omitempty"`

	Build Build  `json:"build"`
	Grade Grade  `json:"grade"`
	Err   string `json:"err,omitempty"`
}

// RunResult is a whole run.
type RunResult struct {
	Run     string         `json:"run"`
	Peer    string         `json:"peer"`
	PeerIP  string         `json:"peer_ip"`
	Started time.Time      `json:"started"`
	Took    float64        `json:"took_s"`
	Methods []MethodResult `json:"methods"`
	// Tallied is set when the far server's own count was read, over the
	// agent or in-band. Without it an upload whose replies were lost can't
	// be told from one that never arrived.
	Tallied bool `json:"tallied"`
	// Best is the name of the highest-grading method with a tunnel to
	// build ("" = none got through).
	Best string `json:"best,omitempty"`
	Err  string `json:"err,omitempty"`
}

// Arrived is how many percent of a paced method's frames made it there and
// back.
func (r MethodResult) Arrived() int {
	if r.Sent == 0 {
		return 0
	}
	return int(min(100, uint64(r.DownCount)*100/uint64(r.Sent)))
}

// grade decides a method's grade from what each direction did.
func (r *MethodResult) grade() {
	switch {
	case !r.Up && !r.Down:
		r.Grade = GradeNone
	case r.Up != r.Down:
		r.Grade = GradeOneWay
	case !r.Durable:
		r.Grade = GradeCut
	case r.Mbps > 0:
		r.Grade = GradeFast
	default:
		r.Grade = GradeStable
	}
}
