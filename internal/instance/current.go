package instance

import (
	"os"
	"path/filepath"
	"strings"
)

// The instance this process runs as, decided before any other package's
// variables are set: those derive names from it.
var (
	cur    *Instance
	curErr error
	// From is how the instance was chosen: "flag", "env", "program" or
	// "" (the default).
	From string
)

func init() { cur, curErr, From = resolve(os.Args[1:], os.Getenv, executable()) }

func executable() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if e, err := filepath.EvalSymlinks(exe); err == nil {
		exe = e
	}
	return exe
}

// Current is the instance this process runs as. When the command line or
// environment names an invalid instance, it is that name with no usable
// names: Err says why, and the program stops before doing anything.
func Current() *Instance { return cur }

// Err is why the instance named on the command line or in the environment
// can't be used (nil when it can).
func Err() error { return curErr }

// FlagValue finds --instance NAME or --instance=NAME in args (before any
// "--"), reporting whether it is there.
func FlagValue(args []string) (string, bool) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if v, ok := strings.CutPrefix(a, "--"+Flag+"="); ok {
			return v, true
		}
		if a == "--"+Flag && i+1 < len(args) {
			return args[i+1], true
		}
	}
	return "", false
}

// resolve decides the instance: --instance, else NEOTUNNEL_INSTANCE, else
// the program's own name when it is an installed instance's program
// (/usr/local/bin/neotunnel-NAME with /etc/neotunnel-NAME recorded), else
// the default instance.
func resolve(args []string, getenv func(string) string, exe string) (*Instance, error, string) {
	name, from := "", ""
	if v, ok := FlagValue(args); ok {
		name, from = v, "flag"
	} else if v := getenv(Env); v != "" {
		name, from = v, "env"
	} else if n, ok := programInstance(exe); ok {
		name, from = n, "program"
	}
	if name == "default" && from != "program" {
		name = ""
	}
	if name == "" {
		return Default(), nil, ""
	}
	dir := getenv("NEOTUNNEL_DIR")
	if dir == "" {
		dir = "/etc/neotunnel-" + name
	}
	in, err := Load(name, dir)
	if err != nil {
		return &Instance{Name: name, Dir: "/nonexistent/neotunnel-" + name}, err, from
	}
	return in, nil, from
}

// programInstance recognizes an installed named instance's own program.
func programInstance(exe string) (string, bool) {
	base := filepath.Base(exe)
	name, ok := strings.CutPrefix(base, "neotunnel-")
	if !ok || ValidName(name) != nil {
		return "", false
	}
	if _, err := os.Stat(filepath.Join("/etc/neotunnel-"+name, IdentityFile)); err != nil {
		return "", false
	}
	return name, true
}

// Use makes in the current instance (tests, and the instance commands
// that create one). Package-level names other packages derived at start
// keep what they were.
func Use(in *Instance) { cur, curErr = in, nil }

// Siblings are the other instances installed on this server: the default
// one (when /etc/neotunnel exists) and every /etc/neotunnel-NAME with a
// recorded identity.
func Siblings() []*Instance {
	var out []*Instance
	me := Current()
	if me.Named() {
		if _, err := os.Stat(Default().Dir); err == nil {
			out = append(out, Default())
		}
	}
	dirs, _ := filepath.Glob("/etc/neotunnel-*")
	for _, d := range dirs {
		name := strings.TrimPrefix(filepath.Base(d), "neotunnel-")
		if name == me.Name || ValidName(name) != nil {
			continue
		}
		if id, err := ReadIdentity(d); err == nil && id != nil {
			if in, err := Load(name, d); err == nil {
				out = append(out, in)
			}
		}
	}
	return out
}
