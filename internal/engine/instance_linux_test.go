package engine

import (
	"testing"

	"neotunnel/internal/instance"
)

// TestDefaultKernelNames pins the default instance's kernel objects to the
// values NeoTunnel always used.
func TestDefaultKernelNames(t *testing.T) {
	if instance.Current().Named() {
		t.Skip("running as a named instance")
	}
	for _, c := range []struct {
		name      string
		got, want any
	}{
		{"publicRulePriority", publicRulePriority, 7695},
		{"outerRulePriority", outerRulePriority, 7698},
		{"mainRulePriority", mainRulePriority, 7699},
		{"returnRulePriority", returnRulePriority, 7700},
		{"returnClass", returnClass, uint32(0x4e540000)},
		{"laneProto", int(laneProto), 77},
		{"policyPriority", policyPriority, 0x4e54},
		{"spiBase", spiBase, uint32(0x4e000000)},
		{"aliasPersistent", aliasPersistent, "neotunnel:"},
		{"aliasBench", aliasBench, "neotunnel-bench:"},
		{"aliasUser", aliasUser, "neotunnel-user:"},
		{"rpsStateFile", rpsStateFile, "/run/neotunnel/rps.json"},
		{"ServicePorts", ServicePorts[0], "7711"},
		{"ours", ours(0x4e54abcd) && !ours(0x4e60abcd), true},
		{"ourName", ourName("nt-a") && ourName("ntx-a") && !ourName("nf-a") && !ourName("nfx-a"), true},
		{"ourAlias", ourAlias("neotunnel:x") && !ourAlias("neotunnel@neofast:x"), true},
	} {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}
}
