package relay

import (
	"os"
	"path/filepath"
	"testing"

	"neotunnel/internal/health"
)

// The speed tests ask for a quiet period; keep it out of the machine's run
// directory, where other packages' tests (and a real daemon) would see it.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "relay-test")
	if err != nil {
		panic(err)
	}
	health.SetQuietFile(filepath.Join(dir, "quiet"))
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
