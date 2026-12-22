package geo

import (
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	cc, err := parse(strings.NewReader("fl=123\nh=1.1.1.1\nip=203.0.113.9\nloc=de\ncolo=FRA\n"))
	if err != nil || cc != "DE" {
		t.Fatalf("parse = %q, %v", cc, err)
	}
	for _, in := range []string{"loc=XX\n", "loc=T1\n", "ip=1.2.3.4\n", "loc=D3\n"} {
		if cc, err := parse(strings.NewReader(in)); err == nil {
			t.Errorf("parse(%q) = %q, want an error", in, cc)
		}
	}
}

func TestNormalize(t *testing.T) {
	for in, want := range map[string]string{"de": "DE", " IR ": "IR", "XX": "", "DEU": "", "": "", "1a": ""} {
		if got := Normalize(in); got != want {
			t.Errorf("Normalize(%q) = %q, want %q", in, got, want)
		}
	}
}
