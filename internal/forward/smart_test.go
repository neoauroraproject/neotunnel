package forward

import (
	"strings"
	"testing"

	"neotunnel/internal/config"
)

// A forward on a smart tunnel goes to the far fixed address and leaves from
// this end's on any member, so the member can change under it.
func TestSmartForward(t *testing.T) {
	st := backupState("")
	st.Forwards = []config.Forward{{Node: "hub", Tunnel: "de", Proto: "tcp", Ports: "443"}}
	st.Smart = []config.Smart{{Name: "de", Nodes: [2]string{"hub", "edge"}, Net4: "10.76.0.0/30", Members: []string{"t1", "t2"}}}
	links := []Link{{Name: "nt-t1", Tunnel: "t1"}, {Name: "nt-t2", Tunnel: "t2"}}
	_, fs := st.Effective()
	rs, errs := Build(st, fs, links)
	if len(errs) > 0 || len(rs.Rules) != 1 {
		t.Fatalf("%v %+v", errs, rs.Rules)
	}
	s := Script(rs)
	for _, want := range []string{
		"tcp dport { 443 } dnat ip to 10.76.0.2",
		`oifname { "nt-t1", "nt-t2" } ip daddr 10.76.0.2 ct status dnat snat ip to 10.76.0.1`,
		"10.76.0.0/30", // the leak rules cover the fixed addresses
	} {
		if !strings.Contains(s, want) {
			t.Errorf("script missing %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "masquerade") {
		t.Errorf("a smart forward is masqueraded:\n%s", s)
	}
	// Only nat and proxy for now.
	st.Forwards[0].Mode = config.ForwardTransparent
	_, fs = st.Effective()
	if _, errs := Build(st, fs, links); len(errs) == 0 {
		t.Error("transparent forward on a smart tunnel accepted")
	}
	// No member up: an error, no rule.
	st.Forwards[0].Mode = ""
	_, fs = st.Effective()
	if rs, errs := Build(st, fs, nil); len(errs) == 0 || len(rs.Rules) != 0 {
		t.Errorf("no member up: %v %+v", errs, rs.Rules)
	}
}
