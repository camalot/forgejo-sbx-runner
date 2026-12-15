//go:build !windows

package credential

import "errors"

var errUnsupported = errors.New("DPAPI is only available on Windows")

func protect([]byte) ([]byte, error)   { return nil, errUnsupported }
func unprotect([]byte) ([]byte, error) { return nil, errUnsupported }
