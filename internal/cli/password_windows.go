//go:build windows

package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/windows"
)

// promptConsolePassword asks for a password on the console without echoing it.
func promptConsolePassword(out io.Writer, prompt string) (string, error) {
	h := windows.Handle(os.Stdin.Fd()) //nolint:gosec // G115: a handle value fits a uintptr
	var mode uint32
	if err := windows.GetConsoleMode(h, &mode); err != nil {
		return "", errors.New("standard input is not a terminal: pass --password-stdin to read the password from it")
	}
	if err := windows.SetConsoleMode(h, mode&^windows.ENABLE_ECHO_INPUT); err != nil {
		return "", fmt.Errorf("turn off echo: %w", err)
	}
	defer func() { _ = windows.SetConsoleMode(h, mode) }()

	_, _ = fmt.Fprint(out, prompt)
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	_, _ = fmt.Fprintln(out)
	if err != nil && (err != io.EOF || line == "") {
		return "", fmt.Errorf("read the password: %w", err)
	}
	return strings.TrimRight(line, "\r\n"), nil
}
