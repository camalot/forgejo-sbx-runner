package provision

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// GuestLine is one line the guest wrote to its logs.
type GuestLine struct {
	Source string // "bootstrap" or "runner"
	Text   string
}

// LogReader is implemented by a Provisioner that can show the guest's logs
// while the sandbox runs. The supervisor uses it, when present, to make
// progress visible; without it the logs appear only in the final report.
type LogReader interface {
	// ReadGuestLogs returns the complete lines written since the last call.
	// offsets records how far each log has been read and is updated; pass the
	// same map on every call for one run.
	ReadGuestLogs(ctx context.Context, run Run, offsets map[string]int64) ([]GuestLine, error)
}

// Limits on what one ReadGuestLogs call returns. The guest is untrusted and
// must not be able to flood the host's log.
const (
	maxLiveBytes    = 64 << 10
	maxLiveLines    = 100
	maxLiveLineSize = 500
)

var guestLogs = []struct{ file, source string }{
	{"bootstrap.log", "bootstrap"},
	{"runner.log", "runner"},
}

var _ LogReader = (*Manager)(nil)

// ReadGuestLogs implements LogReader.
func (m *Manager) ReadGuestLogs(_ context.Context, run Run, offsets map[string]int64) ([]GuestLine, error) {
	if !m.underRunsDir(run.Dir) {
		return nil, nil
	}
	var out []GuestLine
	for _, l := range guestLogs {
		lines := readNewLines(filepath.Join(run.Dir, "out", l.file), offsets, l.source)
		for _, t := range lines {
			out = append(out, GuestLine{Source: l.source, Text: t})
		}
	}
	return out, nil
}

// readNewLines returns the complete lines after offsets[key] in path, and
// advances the offset past them. A trailing partial line is left for the next
// call. Anything that is not a regular file (a link the guest planted) is
// ignored. Errors read as "nothing new": the file may simply not exist yet.
func readNewLines(path string, offsets map[string]int64, key string) []string {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return nil
	}
	off := offsets[key]
	if fi.Size() < off { // truncated or replaced
		off = 0
	}
	if fi.Size() == off {
		return nil
	}
	f, err := os.Open(path) //nolint:gosec // G304: a fixed log name inside a run directory the supervisor created
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return nil
	}
	buf, err := io.ReadAll(io.LimitReader(f, maxLiveBytes))
	if err != nil && len(buf) == 0 {
		return nil
	}
	end := strings.LastIndexByte(string(buf), '\n')
	if end < 0 {
		if len(buf) < maxLiveBytes {
			return nil // a partial line; wait for the rest
		}
		end = len(buf) - 1 // one enormous line: take it rather than stall
	}
	offsets[key] = off + int64(end) + 1

	var lines []string
	for _, raw := range strings.Split(strings.ReplaceAll(string(buf[:end+1]), "\r\n", "\n"), "\n") {
		if t := sanitize(raw, maxLiveLineSize); t != "" {
			lines = append(lines, t)
		}
	}
	if len(lines) > maxLiveLines {
		skipped := len(lines) - maxLiveLines
		lines = append(lines[:maxLiveLines], fmt.Sprintf("[... %d more lines not shown]", skipped))
	}
	return lines
}
