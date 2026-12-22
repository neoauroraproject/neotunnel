// Package geo finds the country of this server's public IP, for the flag
// the panel shows next to it: Cloudflare's trace page says where the
// address asking it is (its "loc=" line), so no address database ships with
// NeoTunnel and the address goes to no one but Cloudflare.
package geo

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// traceURLs are asked in turn; both answer by IP, so a broken resolver
// doesn't matter.
var traceURLs = []string{"https://1.1.1.1/cdn-cgi/trace", "https://1.0.0.1/cdn-cgi/trace"}

// Country returns the two-letter code (ISO 3166-1, upper case) of the
// country this server's traffic comes from.
func Country(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var last error
	for _, u := range traceURLs {
		req, _ := http.NewRequestWithContext(ctx, "GET", u, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			last = err
			continue
		}
		cc, err := parse(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if err == nil {
			return cc, nil
		}
		last = err
	}
	return "", last
}

// parse reads the "loc=XX" line of a trace page.
func parse(r io.Reader) (string, error) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "loc="); ok {
			if cc := Normalize(v); cc != "" {
				return cc, nil
			}
			return "", fmt.Errorf("no country for this address (%q)", v)
		}
	}
	return "", fmt.Errorf("no location in the answer")
}

// Normalize returns a valid country code in upper case, or "" (Cloudflare's
// XX and T1 name no country).
func Normalize(s string) string {
	s = strings.ToUpper(strings.TrimSpace(s))
	if len(s) != 2 || s == "XX" || s == "T1" || s[0] < 'A' || s[0] > 'Z' || s[1] < 'A' || s[1] > 'Z' {
		return ""
	}
	return s
}
