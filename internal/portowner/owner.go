// Package portowner names the program that holds a port on this server,
// for errors that would otherwise only say "address already in use".
package portowner

import "fmt"

// Describe is "xray (pid 1234)" for the program listening on proto/port
// here ("tcp" or "udp"), "this NeoTunnel service" when it is this process,
// or "" when it can't be told.
func Describe(proto string, port uint16) string { return describe(proto, port) }

// Explain adds who holds the port to err, when it can be told.
func Explain(err error, proto string, port uint16) error {
	if err == nil {
		return nil
	}
	if who := Describe(proto, port); who != "" {
		return fmt.Errorf("%w (%s %d on this server is held by %s)", err, proto, port, who)
	}
	return err
}
