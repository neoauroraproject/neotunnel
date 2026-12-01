//go:build !linux

package instance

func kernelPreflight(*Instance, bool) []string { return nil }
