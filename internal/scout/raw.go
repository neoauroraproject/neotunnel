package scout

import "context"

// rawTester is the initiator's raw-IP sender. The Linux build provides a
// real one (raw_linux.go); other builds return errNoRaw from newRawTester
// and the runner skips the raw methods.
type rawTester interface {
	// probe sends a raw method's packets for as long as opts say, and the
	// replies are recorded in v.
	probe(ctx context.Context, m Method, opts RunOptions, v *clientView) error
	Close() error
}
