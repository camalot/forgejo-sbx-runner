//go:build !windows

package cli

import (
	"errors"
	"io"
)

// promptConsolePassword is only available on Windows.
func promptConsolePassword(io.Writer, string) (string, error) {
	return "", errors.New("password prompts are only available on Windows")
}
