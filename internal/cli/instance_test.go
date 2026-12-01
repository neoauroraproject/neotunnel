package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	"neotunnel/internal/agent"
	"neotunnel/internal/bench"
	"neotunnel/internal/config"
	"neotunnel/internal/engine"
	"neotunnel/internal/forward"
	"neotunnel/internal/guard"
	"neotunnel/internal/instance"
	"neotunnel/internal/probe"
	"neotunnel/internal/relay"
	"neotunnel/internal/service"
	"neotunnel/internal/sysctl"
)

// names is what every package derived from the instance this process runs
// as: interface names, nftables tables and rules, marks, ports, files.
func names() map[string]string {
	st := &config.State{Self: "hub"}
	gre := config.Tunnel{Name: "t1", Kind: config.KindGRE, Sides: [2]config.Side{{Node: "hub", Endpoint: "192.0.2.1"}, {Node: "edge", Endpoint: "192.0.2.2"}}}
	st.Allocate(&gre)
	firstLine := func(s string) string { l, _, _ := strings.Cut(s, "\n"); return l }
	script := forward.Script(forward.Ruleset{Ifaces: []string{engine.Ifname("t1")}})
	m := map[string]any{
		"config.Dir":             config.Dir,
		"engine.IfPrefix":        engine.IfPrefix,
		"engine.BenchPrefix":     engine.BenchPrefix,
		"engine.Ifname":          engine.Ifname("t1"),
		"engine.WireGuardPort":   engine.WireGuardPort,
		"forward.Table":          forward.Table,
		"forward.SeenTable":      forward.SeenTable,
		"forward.PlansTable":     forward.PlansTable,
		"forward.ReturnClass":    fmt.Sprintf("%#x", forward.ReturnMark("t1")>>16),
		"forward.PublicClass":    fmt.Sprintf("%#x", forward.PublicMark("t1")>>16),
		"forward.Script":         firstLine(script),
		"forward.ScriptNtGlob":   fmt.Sprint(strings.Contains(script, `"nt-*"`)),
		"forward.FetchScript":    firstLine(forward.FetchScript(nil)),
		"forward.ProtectScript":  firstLine(forward.ProtectScript(nil)),
		"forward.CarrierScript":  firstLine(forward.CarrierScript(nil)),
		"guard.Table":            guard.Table,
		"service.Name":           service.Name,
		"service.Unit":           service.Unit(instance.Current(), "/X"),
		"config.FetchPort":       config.FetchPort,
		"config.LegacyAgentPort": config.LegacyAgentPort,
		"config.LegacyRelayPort": config.LegacyRelayPort,
		"config.Pool4":           config.Pool4.String(),
		"config.GREKey":          fmt.Sprintf("%#x", gre.Key),
		"config.Net4":            gre.Net4,
		"probe.DefaultPort":      probe.DefaultPort,
		"relay.RelayPort":        relay.RelayPort,
		"relay.FetchMark":        fmt.Sprintf("%#x", relay.FetchMark),
		"bench.BenchPort":        bench.BenchPort,
		"sysctl.File":            sysctl.File,
		"agent.DefaultPort":      agent.DefaultPort,
	}
	out := map[string]string{}
	for k, v := range m {
		out[k] = fmt.Sprint(v)
	}
	return out
}

// The unit NeoTunnel always installed.
const oldUnit = `[Unit]
Description=NeoTunnel tunnel manager
After=network-online.target
Wants=network-online.target
StartLimitIntervalSec=0

[Service]
Type=simple
ExecStart=/X daemon
Restart=always
RestartSec=3
LimitNOFILE=1048576

[Install]
WantedBy=multi-user.target
`

// defaultNames are the literal names of NeoTunnel before instances.
var defaultNames = map[string]string{
	"config.Dir":             "/etc/neotunnel",
	"engine.IfPrefix":        "nt-",
	"engine.BenchPrefix":     "ntx-",
	"engine.Ifname":          "nt-t1",
	"engine.WireGuardPort":   "51820",
	"forward.Table":          "neotunnel",
	"forward.SeenTable":      "neotunnel_seen",
	"forward.PlansTable":     "neotunnel_plans",
	"forward.ReturnClass":    "0x4e54",
	"forward.PublicClass":    "0x4e56",
	"forward.Script":         "table inet neotunnel",
	"forward.ScriptNtGlob":   "true",
	"forward.FetchScript":    "table inet neotunnel_fetch",
	"forward.ProtectScript":  "table inet neotunnel_ipsec",
	"forward.CarrierScript":  "table inet neotunnel_raw",
	"guard.Table":            "neotunnel_guard",
	"service.Name":           "neotunnel",
	"service.Unit":           oldUnit,
	"config.FetchPort":       "7713",
	"config.LegacyAgentPort": "7710",
	"config.LegacyRelayPort": "7712",
	"config.Pool4":           "10.77.0.0/16",
	"config.GREKey":          "0xb35305a6", // sha256("neotunnel/t1")[:4]
	"config.Net4":            "10.77.0.0/30",
	"probe.DefaultPort":      "7711",
	"relay.RelayPort":        "7712",
	"relay.FetchMark":        "0x4e54f001",
	"bench.BenchPort":        "40417",
	"sysctl.File":            "/etc/sysctl.d/90-neotunnel.conf",
	"agent.DefaultPort":      "7710",
}

// TestInstanceDump is the child of TestInstanceNames: it prints the names
// of the instance it was started as.
func TestInstanceDump(t *testing.T) {
	if os.Getenv("NT_TEST_DUMP") != "1" {
		t.Skip("helper")
	}
	b, _ := json.Marshal(names())
	fmt.Println("NAMES " + string(b))
}

func childNames(t *testing.T, env ...string) map[string]string {
	return childNamesArgs(t, nil, env...)
}

// childNamesArgs runs the child with extra command-line words after the
// test flags (as "neotunnel --instance NAME ..." would have them).
func childNamesArgs(t *testing.T, args []string, env ...string) map[string]string {
	t.Helper()
	c := exec.Command(os.Args[0], append([]string{"-test.run=^TestInstanceDump$", "-test.v"}, args...)...)
	var base []string
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "NEOTUNNEL_") {
			base = append(base, e)
		}
	}
	c.Env = append(base, append([]string{"NT_TEST_DUMP=1"}, env...)...)
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("child: %v\n%s", err, out)
	}
	for _, l := range strings.Split(string(out), "\n") {
		if j, ok := strings.CutPrefix(strings.TrimSpace(l), "NAMES "); ok {
			m := map[string]string{}
			if err := json.Unmarshal([]byte(j), &m); err != nil {
				t.Fatal(err)
			}
			return m
		}
	}
	t.Fatalf("child printed no names:\n%s", out)
	return nil
}

// TestInstanceNames: without --instance every package's names are exactly
// what they always were; with --instance neofast (or NEOTUNNEL_INSTANCE)
// every one of them is different.
func TestInstanceNames(t *testing.T) {
	if instance.Current().Named() {
		t.Skip("running as a named instance")
	}
	want := map[string]string{}
	for k, v := range defaultNames {
		want[k] = v
	}
	got := names()
	if !reflect.DeepEqual(got, want) {
		for k := range want {
			if got[k] != want[k] {
				t.Errorf("default %s = %q, want %q", k, got[k], want[k])
			}
		}
	}
	// The same from a fresh process, as the service runs it.
	if child := childNames(t); !reflect.DeepEqual(child, got) {
		t.Errorf("default instance in a child process differs:\n%v\n%v", child, got)
	}

	nf := childNames(t, instance.Env+"=neofast", "NEOTUNNEL_DIR="+t.TempDir())
	for k, v := range got {
		if nf[k] == v {
			t.Errorf("neofast %s is the default's too: %q", k, v)
		}
	}
	for k, v := range map[string]string{
		"engine.Ifname": "nf-t1", "engine.BenchPrefix": "nfx-", "forward.Table": "neotunnel_neofast",
		"guard.Table": "neotunnel_neofast_guard", "service.Name": "neotunnel-neofast",
		"forward.ReturnClass": "0x4e60", "forward.PublicClass": "0x4e62", "config.FetchPort": "7813",
	} {
		if nf[k] != v {
			t.Errorf("neofast %s = %q, want %q", k, nf[k], v)
		}
	}
	if !strings.Contains(nf["service.Unit"], "ExecStart=/X --instance neofast daemon") {
		t.Errorf("neofast unit:\n%s", nf["service.Unit"])
	}
	// --instance wins over NEOTUNNEL_INSTANCE.
	if byFlag := childNamesArgs(t, []string{"run", "--instance", "neofast"}, instance.Env+"=other", "NEOTUNNEL_DIR="+t.TempDir()); byFlag["service.Name"] != "neotunnel-neofast" {
		t.Errorf("--instance neofast with %s=other: %v", instance.Env, byFlag["service.Name"])
	}
	if !strings.Contains(nf["forward.Script"], "neotunnel_neofast") || nf["config.Dir"] == "/etc/neotunnel" {
		t.Errorf("neofast names: %v", nf)
	}
}

// A collision on the instance's usual slot moves it to the first clean
// slot; the interface prefix of neofast stays nf- in any slot; with no
// clean slot the usual one is returned (its problems get reported).
func TestPickSlotSkipsTakenSlot(t *testing.T) {
	busy := map[int]bool{1: true, 2: true}
	in, err := pickSlot("neofast", "", func(c *instance.Instance) []string {
		if busy[c.Slot] {
			return []string{"port taken"}
		}
		return nil
	})
	if err != nil || in.Slot != 3 || in.IfPrefix != "nf-" {
		t.Fatalf("slot %d prefix %q err %v", in.Slot, in.IfPrefix, err)
	}
	in, _ = pickSlot("neofast", "", func(*instance.Instance) []string { return nil })
	if in.Slot != 1 {
		t.Fatalf("free usual slot not kept: %d", in.Slot)
	}
	in, _ = pickSlot("neofast", "", func(*instance.Instance) []string { return []string{"x"} })
	if in.Slot != 1 {
		t.Fatalf("no clean slot: want the usual one, got %d", in.Slot)
	}
}
