//go:build !linux

package portowner

func describe(string, uint16) string { return "" }
