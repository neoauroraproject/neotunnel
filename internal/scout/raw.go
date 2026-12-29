package scout

// rawTester is the initiator's raw-IP sender. The Linux build provides a
// real one (raw_linux.go); other builds return errNoRaw from newRawTester
// and the runner skips the raw methods.
type rawTester interface {
	// probe sends count frames of a raw method to the peer and returns how
	// many signed replies came back on the return path.
	probe(m Method, run RunID, key Key, count int) (replies uint32, err error)
	Close() error
}
