//go:build !linux

package scout

import "context"

// Raw IP methods need AF_PACKET and raw sockets, which only the Linux
// build has. Off Linux the responder serves none and the runner skips them.

func startRawResponder(context.Context, *Post) rawResponder { return nil }

func newRawTester(string) (rawTester, error) { return nil, errNoRaw }
