package portowner

import (
	"net"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestDescribe(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := uint16(ln.Addr().(*net.TCPAddr).Port)
	if got := Describe("tcp", port); got != "this NeoTunnel service" {
		t.Errorf("own listener: %q", got)
	}
	ln.Close()
	if got := Describe("tcp", port); got != "" {
		t.Errorf("closed port: %q", got)
	}
	// Another program's listener is named with its pid.
	cmd := exec.Command("python3", "-c", "import socket,time;s=socket.socket();s.bind(('127.0.0.1',47071));s.listen();time.sleep(5)")
	if err := cmd.Start(); err != nil {
		t.Skip("no python3")
	}
	defer cmd.Process.Kill()
	time.Sleep(500 * time.Millisecond)
	if got := Describe("tcp", 47071); !strings.HasPrefix(got, "python3 (pid ") {
		t.Errorf("python's listener: %q", got)
	}
}
