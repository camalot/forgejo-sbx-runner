//go:build !windows

package cli

// tokenElevated is always false off Windows.
func tokenElevated() bool { return false }
