//go:build linux

package scout

import (
	"bytes"
	"fmt"
	"net/netip"
	"os/exec"
	"sort"
	"strconv"
	"strings"
)

// The firewall rules a run needs, all of them bound to the other server's
// address and the test's own source ports, and gone when it ends. They live
// in nftables tables of their own; only the "accept" goes into iptables'
// INPUT, because no other table can overrule a drop there (ufw).

const (
	postTable = "neoscout"
	runTable  = "neoscout_run"
)

func nft(script string) error {
	cmd := exec.Command("nft", "-f", "-")
	cmd.Stdin = strings.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("nft: %v: %s", err, bytes.TrimSpace(out))
	}
	return nil
}

// table replaces a table as a whole; one left by a killed run goes too.
func table(name, body string) string {
	return fmt.Sprintf("table ip %s {}\ndelete table ip %s\ntable ip %s {\n%s}\n", name, name, name, body)
}

func dropTable(name string) { nft(fmt.Sprintf("table ip %s {}\ndelete table ip %s\n", name, name)) }

// openPaths brings the peer's test connections to the responder: those to a
// taken port are redirected to its stand-in, and all are let in. It reports
// whether the redirect works, and returns what undoes it.
func openPaths(peer netip.Addr, listening []int, redirect map[int]int) (undo func(), redirected bool) {
	if !peer.Is4() || peer.IsLoopback() {
		return nil, false
	}
	var nat strings.Builder
	for port, to := range redirect {
		fmt.Fprintf(&nat, "    ip saddr %s tcp sport %d-%d tcp dport %d redirect to :%d\n", peer, testPortFrom, testPortTo, port, to)
	}
	// Dropped after the packet socket saw them: the kernel would answer a
	// FakeTCP segment with a reset.
	quiet := fmt.Sprintf("  chain quiet {\n    type filter hook prerouting priority -300; policy accept;\n    ip saddr %s tcp sport %d tcp dport %d drop\n  }\n", peer, fakeTCPFrom, fakeTCPTo)
	err := nft(table(postTable, quiet+"  chain take {\n    type nat hook prerouting priority -110; policy accept;\n"+nat.String()+"  }\n"))
	if err != nil {
		logf("test connections to ports in use can't be redirected: %v", err)
		nft(table(postTable, quiet))
	}

	sort.Ints(listening)
	var ps []string
	for _, p := range listening {
		ps = append(ps, strconv.Itoa(p))
	}
	rule := []string{"INPUT", "-s", peer.String(), "-p", "tcp", "-m", "tcp", "--sport", fmt.Sprintf("%d:%d", testPortFrom, testPortTo),
		"-m", "multiport", "--dports", strings.Join(ps, ","), "-m", "comment", "--comment", "neoscout", "-j", "ACCEPT"}
	ipt := func(op string, args ...string) error {
		return exec.Command("iptables", append([]string{"-w", "5", op}, args...)...).Run()
	}
	opened := len(ps) > 0 && ipt("-I", rule...) == nil
	return func() {
		if opened {
			ipt("-D", rule...)
		}
		dropTable(postTable)
	}, err == nil
}

// quietFakeTCP keeps this kernel from answering the peer's FakeTCP segments
// with resets.
func quietFakeTCP(peer netip.Addr) func() {
	err := nft(table(runTable, fmt.Sprintf("  chain quiet {\n    type filter hook prerouting priority -300; policy accept;\n    ip saddr %s tcp sport %d tcp dport %d drop\n  }\n", peer, fakeTCPTo, fakeTCPFrom)))
	if err != nil {
		return func() {}
	}
	return func() { dropTable(runTable) }
}
