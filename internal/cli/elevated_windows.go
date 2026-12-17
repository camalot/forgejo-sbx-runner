//go:build windows

package cli

import "golang.org/x/sys/windows"

// tokenElevated reports whether this process runs with an elevated token.
func tokenElevated() bool { return windows.GetCurrentProcessToken().IsElevated() }
