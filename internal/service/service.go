// Package service installs NeoTunnel as a systemd service.
package service

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"neotunnel/internal/instance"
)

// Name is the instance's unit (neotunnel for the default instance,
// neotunnel-NAME for a named one).
var (
	Name     = instance.Current().Unit
	unitPath = instance.Current().UnitPath()
)

const unit = `[Unit]
Description=NeoTunnel tunnel manager
After=network-online.target
Wants=network-online.target
StartLimitIntervalSec=0

[Service]
Type=simple
ExecStart=%s daemon
Restart=always
RestartSec=3
LimitNOFILE=1048576

[Install]
WantedBy=multi-user.target
`

// namedUnit is a named instance's unit: the same service, started with
// its --instance and logging under its own name.
const namedUnit = `[Unit]
Description=NeoTunnel tunnel manager (instance %[1]s)
After=network-online.target
Wants=network-online.target
StartLimitIntervalSec=0

[Service]
Type=simple
ExecStart=%[2]s --instance %[1]s daemon
Environment=NEOTUNNEL_INSTANCE=%[1]s
SyslogIdentifier=%[3]s
Restart=always
RestartSec=3
LimitNOFILE=1048576

[Install]
WantedBy=multi-user.target
`

// Unit is the systemd unit of instance in running exe; the default
// instance's is exactly what it always was.
func Unit(in *instance.Instance, exe string) string {
	if !in.Named() {
		return fmt.Sprintf(unit, exe)
	}
	return fmt.Sprintf(namedUnit, in.Name, exe, in.LogTag)
}

func systemctl(args ...string) error {
	out, err := exec.Command("systemctl", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func Installed() bool {
	_, err := os.Stat(unitPath)
	return err == nil
}

// Install writes the unit for the running binary and (re)starts it.
func Install() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	exe, _ = filepath.EvalSymlinks(exe)
	want := Unit(instance.Current(), exe)
	if cur, _ := os.ReadFile(unitPath); string(cur) != want {
		if err := os.WriteFile(unitPath, []byte(want), 0o644); err != nil {
			return err
		}
		if err := systemctl("daemon-reload"); err != nil {
			return err
		}
	}
	if err := systemctl("enable", Name); err != nil {
		return err
	}
	return systemctl("restart", Name)
}

// Restart restarts the service (e.g. to pick up a new panel port).
func Restart() error { return systemctl("restart", Name) }

// Reload asks a running daemon to reconcile now.
func Reload() { exec.Command("systemctl", "kill", "-s", "HUP", Name).Run() }

func Uninstall() error {
	systemctl("disable", "--now", Name)
	if err := os.Remove(unitPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	return systemctl("daemon-reload")
}
