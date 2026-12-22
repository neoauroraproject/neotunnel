package config

import "testing"

func TestProcAddr(t *testing.T) {
	for hex, want := range map[string]string{
		"0100007F":                         "127.0.0.1",
		"017AA8C0":                         "192.168.122.1",
		"00000000":                         "0.0.0.0",
		"00000000000000000000000001000000": "::1",
	} {
		a, ok := procAddr(hex)
		if !ok || a.String() != want {
			t.Errorf("%s = %v %v, want %s", hex, a, ok, want)
		}
	}
}
