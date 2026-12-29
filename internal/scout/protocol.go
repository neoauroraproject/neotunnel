// Package scout tests, between two NeoTunnel servers, which shapes of
// traffic still cross the path between them — plain or encrypted, noise or
// mimicry, odd packets, raw IP — and in which direction. It is a separate
// diagnostic, apart from the speed test and the tunnels: on a server that
// has turned "Iran access" (reaches inside the country but not abroad)
// after a tunnel ran for a day or more, ping to the far side is dead while
// a plain TCP connection to it sometimes still stands. So scout never
// judges by ICMP. It passes real bytes with every method it has and checks
// that they reach the far server's registered IP, each way.
//
// One end (the initiator, usually the Iran server) runs the suite; the
// other (the responder, the registered peer) answers. The responder is
// started over the agent channel, which in this very situation usually
// still works; when it doesn't, the panel hands the operator a command to
// start it by hand over SSH.
//
// Every datagram or stream frame carries a signed token (see Frame): the
// responder answers only frames signed with the run's key, so an unrelated
// packet, or the kernel's own echo of a raw probe, is never counted as a
// pass. A reply carries the count the far end has verified so far, so each
// side learns whether its own bytes arrived.
package scout

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
)

// Version is the wire format, shapes included; both servers must run the
// same one. A responder ignores frames of another.
const Version = 2

// Role tells a probe (from the initiator) apart from a reply (from the
// responder). It lives inside the signed header so a raw method's kernel
// echo — which copies the request back verbatim — is not mistaken for the
// responder's own reply.
//
// RoleReport, on a TCP method's stream, asks the responder for its whole
// tally in-band. That is how a run started by hand, with no agent channel,
// still learns which uploads arrived although no reply came back. It ends
// the run on the responder; RolePeek asks the same without ending it.
const (
	RoleProbe  = 0
	RoleReply  = 1
	RoleReport = 2
	RolePeek   = 3
)

// HeaderLen is the signed part plus the tag: a frame is never shorter.
const (
	macLen    = 16
	signedLen = 32
	HeaderLen = signedLen + macLen // 48
)

// RunID names one run of the suite, in every frame of it.
type RunID [16]byte

// NewRunID returns a random run id.
func NewRunID() RunID {
	var r RunID
	rand.Read(r[:])
	return r
}

func (r RunID) String() string { return hex.EncodeToString(r[:]) }

// ParseRunID reads a run id from its hex string.
func ParseRunID(s string) (RunID, error) {
	var r RunID
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != len(r) {
		return r, errors.New("bad run id")
	}
	copy(r[:], b)
	return r, nil
}

// Key signs a run's frames. It is made on the initiator and carried to the
// responder when the run starts; it never leaves the two servers.
type Key [32]byte

// NewKey returns a random run key.
func NewKey() Key {
	var k Key
	rand.Read(k[:])
	return k
}

func (k Key) String() string { return hex.EncodeToString(k[:]) }

// ParseKey reads a key from its hex string.
func ParseKey(s string) (Key, error) {
	var k Key
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != len(k) {
		return k, errors.New("bad key")
	}
	copy(k[:], b)
	return k, nil
}

// Frame is the token every method carries, the same bytes whatever the
// method: a probe or reply for one run and method, its sequence number out
// of the total to send, and how many frames the sender has verified from
// the other side so far. What rides after HeaderLen bytes is padding, to
// size a frame to a method's shape; it is not signed, so it costs nothing
// to fill.
type Frame struct {
	Method byte
	Role   byte
	Run    RunID
	Seq    uint32
	Total  uint32
	// Acked is how many of the other side's frames this sender has
	// verified: a reply tells the initiator its probes arrived.
	Acked uint32
}

// Encode writes the frame into b (at least HeaderLen long) and signs it
// with k, returning the signed header length. Bytes past HeaderLen in b
// are left as they are (padding the caller already placed).
func (f Frame) Encode(b []byte, k Key) int {
	_ = b[HeaderLen-1]
	b[0] = Version
	b[1] = f.Method
	b[2] = f.Role
	b[3] = 0
	copy(b[4:20], f.Run[:])
	binary.BigEndian.PutUint32(b[20:24], f.Seq)
	binary.BigEndian.PutUint32(b[24:28], f.Total)
	binary.BigEndian.PutUint32(b[28:32], f.Acked)
	mac := sign(k, b[:signedLen])
	copy(b[signedLen:HeaderLen], mac)
	return HeaderLen
}

// Decode verifies b against k and the run, and returns the frame. It fails
// when b is too short, of another version or run, or not signed by k.
func Decode(b []byte, k Key, run RunID) (Frame, error) {
	if len(b) < HeaderLen {
		return Frame{}, errors.New("short frame")
	}
	if b[0] != Version {
		return Frame{}, errors.New("wrong version")
	}
	want := sign(k, b[:signedLen])
	if subtle.ConstantTimeCompare(want, b[signedLen:HeaderLen]) != 1 {
		return Frame{}, errors.New("bad signature")
	}
	var f Frame
	f.Method = b[1]
	f.Role = b[2]
	copy(f.Run[:], b[4:20])
	if f.Run != run {
		return Frame{}, errors.New("another run")
	}
	f.Seq = binary.BigEndian.Uint32(b[20:24])
	f.Total = binary.BigEndian.Uint32(b[24:28])
	f.Acked = binary.BigEndian.Uint32(b[28:32])
	return f, nil
}

func sign(k Key, b []byte) []byte {
	m := hmac.New(sha256.New, k[:])
	m.Write(b)
	return m.Sum(nil)[:macLen]
}
