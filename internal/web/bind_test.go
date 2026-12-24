package web_test

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// Every form field bound with data-bind="root.…" needs its root in app.js's
// setPath: without it what the user types is dropped without a word (the
// address pool form always sent an empty name).
func TestBoundFieldsHaveRoots(t *testing.T) {
	b, err := os.ReadFile("static/app.js")
	if err != nil {
		t.Fatal(err)
	}
	js := string(b)
	m := regexp.MustCompile(`const roots = \{(.*?)\};`).FindStringSubmatch(js)
	if m == nil {
		t.Fatal("setPath's roots not found")
	}
	roots := map[string]bool{}
	for _, r := range strings.Split(m[1], ",") {
		name, _, _ := strings.Cut(r, ":")
		roots[strings.TrimSpace(name)] = true
	}
	binds := regexp.MustCompile(`data-bind="(\w+)\.`).FindAllStringSubmatch(js, -1)
	if len(binds) < 20 {
		t.Fatalf("only %d bound fields found", len(binds))
	}
	for _, x := range binds {
		if !roots[x[1]] {
			t.Errorf("a field is bound to %q, which setPath doesn't know", x[1])
		}
	}
}
