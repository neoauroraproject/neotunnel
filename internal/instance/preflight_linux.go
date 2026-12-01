package instance

import (
	"fmt"
	"os/exec"
	"strings"

	"github.com/vishvananda/netlink"
)

// kernelPreflight checks the kernel objects the instance would own.
func kernelPreflight(in *Instance, mine bool) []string {
	var out []string
	if ls, err := netlink.LinkList(); err == nil {
		for _, l := range ls {
			a := l.Attrs()
			if !in.OwnsIfname(a.Name) {
				continue
			}
			ours := strings.HasPrefix(a.Alias, in.AliasPersistent) || strings.HasPrefix(a.Alias, in.AliasBench) || strings.HasPrefix(a.Alias, in.AliasUser)
			if !(mine && ours) {
				out = append(out, fmt.Sprintf("interface %s already exists (prefix %s is taken; choose another with --ifprefix)", a.Name, in.IfPrefix))
			}
		}
	}
	if !mine {
		if b, err := exec.Command("nft", "list", "tables").Output(); err == nil {
			have := map[string]bool{}
			for _, line := range strings.Split(string(b), "\n") {
				if f := strings.Fields(line); len(f) == 3 && f[0] == "table" {
					have[f[2]] = true
				}
			}
			for _, t := range in.Tables() {
				if have[t] {
					out = append(out, "nft table "+t+" already exists")
				}
			}
		}
	}
	for _, fam := range []int{netlink.FAMILY_V4, netlink.FAMILY_V6} {
		rs, err := netlink.RuleList(fam)
		if err != nil {
			continue
		}
		for _, r := range rs {
			for _, p := range in.Priorities() {
				if r.Priority == p && !(mine && in.OwnsMark(r.Mark)) {
					out = append(out, fmt.Sprintf("ip rule priority %d is already used (%s)", p, ruleString(r)))
				}
			}
		}
	}
	return out
}

func ruleString(r netlink.Rule) string {
	return fmt.Sprintf("fwmark 0x%x lookup %d", r.Mark, r.Table)
}
