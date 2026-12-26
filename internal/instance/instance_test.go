package instance

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestDefaultUnchanged pins every identifier of the default instance to the
// literal NeoTunnel always used: none may ever change.
func TestDefaultUnchanged(t *testing.T) {
	d := Default()
	for _, c := range []struct {
		name      string
		got, want any
	}{
		{"Name", d.Name, ""},
		{"Named", d.Named(), false},
		{"Dir", d.Dir, "/etc/neotunnel"},
		{"RunDir", d.RunDir, "/run/neotunnel"},
		{"Unit", d.Unit, "neotunnel"},
		{"UnitPath", d.UnitPath(), "/etc/systemd/system/neotunnel.service"},
		{"Binary", d.Binary, "/usr/local/bin/neotunnel"},
		{"Command", d.Command, "neotunnel"},
		{"LogTag", d.LogTag, "neotunnel"},
		{"Process", d.Process, "neotunnel"},
		{"Sysctl", d.Sysctl, "/etc/sysctl.d/90-neotunnel.conf"},
		{"Modules", d.Modules, "/etc/modules-load.d/neotunnel.conf"},
		{"Update", d.Update, "/var/log/neotunnel-update.log"},
		{"KeySalt", d.KeySalt, "neotunnel/"},
		{"IfPrefix", d.IfPrefix, "nt-"},
		{"BenchPrefix", d.BenchPrefix, "ntx-"},
		{"IfGlob", d.IfGlob(), "nt-*"},
		{"BenchGlob", d.BenchGlob(), "ntx-*"},
		{"AliasPersistent", d.AliasPersistent, "neotunnel:"},
		{"AliasBench", d.AliasBench, "neotunnel-bench:"},
		{"AliasUser", d.AliasUser, "neotunnel-user:"},
		{"Table main", d.Table(""), "neotunnel"},
		{"Table fetch", d.Table("fetch"), "neotunnel_fetch"},
		{"Table ipsec", d.Table("ipsec"), "neotunnel_ipsec"},
		{"Table raw", d.Table("raw"), "neotunnel_raw"},
		{"Table seen", d.Table("seen"), "neotunnel_seen"},
		{"Table plans", d.Table("plans"), "neotunnel_plans"},
		{"Table guard", d.Table("guard"), "neotunnel_guard"},
		{"PrioPublic", d.PrioPublic, 7695},
		{"PrioOuter", d.PrioOuter, 7698},
		{"PrioMain", d.PrioMain, 7699},
		{"PrioReturn", d.PrioReturn, 7700},
		{"MarkClass", d.MarkClass, uint32(0x4e54)},
		{"MarkTransparent", d.MarkTransparent, uint32(0x4e550001)},
		{"MarkPublic", d.MarkPublic, uint32(0x4e560000)},
		{"MarkCheck", d.MarkCheck, uint32(0x4e57)},
		{"FetchMark", d.FetchMark, uint32(0x4e54f001)},
		{"BenchKeyBase", d.BenchKeyBase, uint32(0x4e540000)},
		{"BenchVNIBase", d.BenchVNIBase, uint32(0x4e5400)},
		{"LaneProto", d.LaneProto, 77},
		{"IPsecPolicyPri", d.IPsecPolicyPri, 0x4e54},
		{"SPIBase", d.SPIBase, uint32(0x4e000000)},
		{"LegacyAgentPort", d.LegacyAgentPort, 7710},
		{"ProbePort", d.ProbePort, 7711},
		{"RelayPort", d.RelayPort, 7712},
		{"FetchPort", d.FetchPort, 7713},
		{"BenchPort", d.BenchPort, 40417},
		{"PortMin", d.PortMin, 20000},
		{"PortMax", d.PortMax, 60000},
		{"WGPort", d.WGPort, 51820},
		{"ObfsPort", d.ObfsPort, 30443},
		{"TCPPort", d.TCPPort, 31443},
		{"Pool4", d.Pool4, "10.77.0.0/16"},
		{"Pool172", d.Pool172, "172.27.0.0/16"},
		{"Pool192", d.Pool192, "192.168.77.0/24"},
		{"Pool100", d.Pool100, "100.77.0.0/16"},
		{"BenchNet4", fmt.Sprintf(d.BenchNet4, 3), "10.78.3.0/30"},
		{"BenchNet6", fmt.Sprintf(d.BenchNet6, 3), "fd4e:5400:3::/64"},
		{"CheckNet4", fmt.Sprintf(d.CheckNet4, 3), "10.79.3.0/30"},
		{"CheckNet6", fmt.Sprintf(d.CheckNet6, 3), "fd4e:5700:3::/64"},
		{"FixedPorts", d.FixedPorts(), []int{7711, 7712, 7713, 40417, 40418, 40419, 40420, 40421, 40422, 40423, 40424}},
	} {
		if !reflect.DeepEqual(c.got, c.want) {
			t.Errorf("default %s = %v, want %v", c.name, c.got, c.want)
		}
	}
	// Derive and Load of the default instance are the same.
	if in, err := Derive("", "zz-", 7); err != nil || !reflect.DeepEqual(in, d) {
		t.Errorf("Derive(\"\") = %+v, %v", in, err)
	}
	if in, err := Load("", t.TempDir()); err != nil || !reflect.DeepEqual(in, d) {
		t.Errorf("Load(\"\") = %+v, %v", in, err)
	}
	// The default instance records nothing.
	dir := t.TempDir()
	if err := d.Save(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, IdentityFile)); !os.IsNotExist(err) {
		t.Errorf("default instance wrote %s", IdentityFile)
	}
}

// TestNeofastDistinct checks that every identifier of the neofast instance
// differs from the default instance's, and none is NeoFast's agent's.
func TestNeofastDistinct(t *testing.T) {
	d := Default()
	n, err := Derive("neofast", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"Dir": "/etc/neotunnel-neofast", "Unit": "neotunnel-neofast", "Binary": "/usr/local/bin/neotunnel-neofast",
		"IfPrefix": "nf-", "BenchPrefix": "nfx-", "NftPrefix": "neotunnel_neofast", "Slot": 1,
		"PrioPublic": 7795, "PrioOuter": 7798, "PrioMain": 7799, "PrioReturn": 7800,
		"MarkClass": uint32(0x4e60), "MarkCheck": uint32(0x4e63), "Process": "neotunnel-neofa",
		"PortMin": 61000, "PortMax": 65000,
	}
	nv := reflect.ValueOf(*n)
	for f, w := range want {
		if got := nv.FieldByName(f).Interface(); !reflect.DeepEqual(got, w) {
			t.Errorf("neofast %s = %v, want %v", f, got, w)
		}
	}
	// Every field differs from the default's (but the slot, which the
	// default doesn't have, and the name).
	dv := reflect.ValueOf(*d)
	for i := 0; i < dv.NumField(); i++ {
		f := dv.Type().Field(i).Name
		if reflect.DeepEqual(dv.Field(i).Interface(), nv.Field(i).Interface()) {
			t.Errorf("neofast %s is the default instance's too: %v", f, nv.Field(i).Interface())
		}
	}
	if o := n.Overlaps(d); len(o) > 0 {
		t.Errorf("neofast overlaps the default instance: %v", o)
	}
	if o := d.Overlaps(n); len(o) > 0 {
		t.Errorf("the default instance overlaps neofast: %v", o)
	}
	if c := n.ClashesNeoFast(); len(c) > 0 {
		t.Errorf("neofast clashes with NeoFast's agent: %v", c)
	}
	for _, p := range n.Priorities() {
		if (p >= 7400 && p <= 7499) || (p >= 7695 && p <= 7700) {
			t.Errorf("priority %d is taken", p)
		}
	}
	for c := n.MarkClass; c <= n.MarkCheck; c++ {
		if c == 0x4e46 || (c >= 0x4e54 && c <= 0x4e57) {
			t.Errorf("mark class %#x is taken", c)
		}
	}
	for _, tb := range n.Tables() {
		if !strings.HasPrefix(tb, "neotunnel_neofast") {
			t.Errorf("table %s", tb)
		}
		for _, dt := range d.Tables() {
			if tb == dt {
				t.Errorf("table %s is the default's", tb)
			}
		}
	}
	// Interface names fit Linux's 15 characters: the longest tunnel name
	// (10), a lane (".9") and a test interface.
	long := strings.Repeat("a", 10)
	for _, ifn := range []string{n.IfPrefix + long + ".9", n.BenchPrefix + long} {
		if len(ifn) > 15 {
			t.Errorf("interface %s is longer than 15", ifn)
		}
		if d.OwnsIfname(ifn) {
			t.Errorf("the default instance takes %s for its own", ifn)
		}
	}
	if n.OwnsIfname("nt-x") || n.OwnsIfname("ntx-x") || !n.OwnsIfname("nf-x") || !n.OwnsIfname("nfx-x") {
		t.Error("OwnsIfname")
	}
	if d.OwnsMark(0x4e600001) || n.OwnsMark(0x4e540001) || !n.OwnsMark(0x4e600001) || !d.OwnsMark(0x4e540001) {
		t.Error("OwnsMark")
	}
}

// TestAllSlots: every named instance's default names fit beside the
// default instance and NeoFast's agent.
func TestAllSlots(t *testing.T) {
	d := Default()
	for slot := 1; slot <= MaxSlot; slot++ {
		name := fmt.Sprintf("i%d", slot)
		in, err := Derive(name, "", slot)
		if err != nil {
			t.Fatalf("slot %d: %v", slot, err)
		}
		if o := in.Overlaps(d); len(o) > 0 {
			t.Errorf("slot %d overlaps the default instance: %v", slot, o)
		}
		if c := in.ClashesNeoFast(); len(c) > 0 {
			t.Errorf("slot %d: %v", slot, c)
		}
		if in.PrioReturn >= 32766 || in.MarkCheck > 0xffff || in.LaneProto > 255 {
			t.Errorf("slot %d out of range: %+v", slot, in)
		}
	}
	// Two named instances in different slots share nothing either.
	for a := 1; a <= MaxSlot; a++ {
		ia, _ := Derive(fmt.Sprintf("a%d", a), "", a)
		for b := a + 1; b <= MaxSlot; b++ {
			ib, _ := Derive(fmt.Sprintf("b%d", b), "", b)
			// the SPI range follows the NAME (both ends of a link must agree,
			// whatever slot each picked); two names that share one are caught
			// by Overlaps at install (preflight), not by the slot
			var o []string
			for _, x := range ia.Overlaps(ib) {
				if !strings.HasPrefix(x, "IPsec SPI range") {
					o = append(o, x)
				}
			}
			if len(o) > 0 {
				t.Errorf("slots %d and %d overlap: %v", a, b, o)
			}
		}
	}
	for _, s := range []int{-1, MaxSlot + 1} {
		if _, err := Derive("x", "", s); err == nil {
			t.Errorf("slot %d accepted", s)
		}
	}
}

func TestNamesAndPrefixes(t *testing.T) {
	for _, n := range []string{"neofast", "a", "a1", "abcdefghijkl"} {
		if err := ValidName(n); err != nil {
			t.Errorf("%s: %v", n, err)
		}
	}
	for _, n := range []string{"", "default", "Neo", "1a", "a-b", "a_b", "abcdefghijklm", "a/b"} {
		if ValidName(n) == nil {
			t.Errorf("name %q accepted", n)
		}
	}
	for _, p := range []string{"nf-", "na-", "z-", "q9-"} {
		if err := ValidPrefix(p); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
	for _, p := range []string{"nt-", "ntx-", "eth-", "wg-", "br-", "veth", "nf", "NF-", "abc-", "lo-", "en-", "ve-"} {
		if ValidPrefix(p) == nil {
			t.Errorf("prefix %q accepted", p)
		}
	}
	if _, err := Derive("neofast", "nt-", 0); err == nil {
		t.Error("neofast with nt- accepted")
	}
	in, err := Derive("neofast", "na-", 0)
	if err != nil || in.IfPrefix != "na-" || in.BenchPrefix != "nax-" {
		t.Errorf("--ifprefix na-: %+v %v", in, err)
	}
}

func TestIdentityRoundTrip(t *testing.T) {
	dir := t.TempDir()
	in, _ := Derive("neofast", "na-", 0)
	if err := in.Save(dir); err != nil {
		t.Fatal(err)
	}
	got, err := Load("neofast", dir)
	if err != nil || !reflect.DeepEqual(got, in) {
		t.Fatalf("Load = %+v, %v", got, err)
	}
	if _, err := Load("other", dir); err == nil {
		t.Error("another instance's state accepted")
	}
	// No identity yet: derived from the name.
	got, err = Load("neofast", t.TempDir())
	if err != nil || got.IfPrefix != "nf-" {
		t.Errorf("fresh Load = %+v, %v", got, err)
	}
}

func TestResolve(t *testing.T) {
	dir := t.TempDir()
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	for _, c := range []struct {
		args       []string
		env        map[string]string
		name, from string
	}{
		{nil, nil, "", ""},
		{[]string{"status"}, nil, "", ""},
		{[]string{"--instance", "neofast", "status"}, nil, "neofast", "flag"},
		{[]string{"status", "--instance=neofast"}, nil, "neofast", "flag"},
		{nil, map[string]string{Env: "neofast"}, "neofast", "env"},
		// The flag wins over the environment.
		{[]string{"--instance", "neofast"}, map[string]string{Env: "other"}, "neofast", "flag"},
		{[]string{"--instance", ""}, map[string]string{Env: "neofast"}, "", ""},
		{[]string{"--instance", "default"}, map[string]string{Env: "neofast"}, "", ""},
		{[]string{"--", "--instance", "neofast"}, nil, "", ""},
	} {
		e := map[string]string{"NEOTUNNEL_DIR": dir}
		for k, v := range c.env {
			e[k] = v
		}
		in, err, from := resolve(c.args, env(e), "/usr/bin/neotunnel")
		if err != nil || in.Name != c.name || from != c.from {
			t.Errorf("resolve(%v, %v) = %q from %q, %v; want %q from %q", c.args, c.env, in.Name, from, err, c.name, c.from)
		}
	}
	if _, err, _ := resolve([]string{"--instance", "Bad!"}, env(nil), ""); err == nil {
		t.Error("an invalid name was accepted")
	}
}

// What two servers must agree on does not depend on the slot each one
// picked: the SPI base and the key salt come from the name.
func TestCrossServerValuesIgnoreSlot(t *testing.T) {
	a, err := Derive("neofast", "", 1)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Derive("neofast", "", 2)
	if err != nil {
		t.Fatal(err)
	}
	if a.SPIBase != b.SPIBase || a.KeySalt != b.KeySalt || a.IfPrefix != b.IfPrefix {
		t.Fatalf("slot changed a shared value: %#x/%#x %q/%q", a.SPIBase, b.SPIBase, a.KeySalt, b.KeySalt)
	}
	if a.SPIBase == Default().SPIBase {
		t.Fatal("named instance shares the default instance's SPI base")
	}
	if a.PrioPublic == b.PrioPublic {
		t.Fatal("local values must still follow the slot")
	}
}

// Two names whose SPI ranges collide are refused side by side on one server.
func TestSPICollisionIsAnOverlap(t *testing.T) {
	for i := 0; i < 2000; i++ {
		for j := i + 1; j < 2000; j++ {
			a, _ := Derive(fmt.Sprintf("x%d", i), "", 0)
			b, _ := Derive(fmt.Sprintf("x%d", j), "", 0)
			if a.SPIBase == b.SPIBase {
				found := false
				for _, o := range a.Overlaps(b) {
					found = found || strings.HasPrefix(o, "IPsec SPI range")
				}
				if !found {
					t.Fatalf("%s/%s share an SPI range unnoticed", a.Name, b.Name)
				}
				return
			}
		}
	}
}
