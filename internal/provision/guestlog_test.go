package provision

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/camalot/forgejo-sbx-runner/internal/config"
)

func logFixture(t *testing.T) (*Manager, Run, string) {
	t.Helper()
	cfg := config.Defaults()
	cfg.DataDir = t.TempDir()
	cfg.Forgejo.Instance = "https://forgejo.example"
	cfg.Forgejo.Scope = config.ScopeInstance
	m, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(cfg.RunsDir(), "run1")
	out := filepath.Join(dir, "out")
	if err := os.MkdirAll(out, 0o750); err != nil {
		t.Fatal(err)
	}
	return m, Run{ID: "run1", Dir: dir}, out
}

func appendTo(t *testing.T, path, s string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteString(s); err != nil {
		t.Fatal(err)
	}
}

func texts(lines []GuestLine) string {
	var parts []string
	for _, l := range lines {
		parts = append(parts, l.Source+":"+l.Text)
	}
	return strings.Join(parts, "|")
}

func TestReadGuestLogsReturnsOnlyNewCompleteLines(t *testing.T) {
	m, run, out := logFixture(t)
	offsets := map[string]int64{}
	read := func() string {
		lines, err := m.ReadGuestLogs(context.Background(), run, offsets)
		if err != nil {
			t.Fatal(err)
		}
		return texts(lines)
	}

	if got := read(); got != "" {
		t.Errorf("no logs yet, got %q", got)
	}

	appendTo(t, filepath.Join(out, "bootstrap.log"), "\xef\xbb\xbfone\r\ntwo\r\npart")
	if got := read(); got != "bootstrap:one|bootstrap:two" {
		t.Errorf("first read = %q (a partial line must wait, a BOM must be dropped)", got)
	}
	if got := read(); got != "" {
		t.Errorf("nothing new, got %q", got)
	}

	appendTo(t, filepath.Join(out, "bootstrap.log"), "ial\nthree\n")
	appendTo(t, filepath.Join(out, "runner.log"), "runner says hi\n")
	if got := read(); got != "bootstrap:partial|bootstrap:three|runner:runner says hi" {
		t.Errorf("second read = %q", got)
	}
}

func TestReadGuestLogsDistrustsTheGuest(t *testing.T) {
	m, run, out := logFixture(t)
	offsets := map[string]int64{}

	var b strings.Builder
	b.WriteString("clean\x1b[31m red\x00 text\n")
	b.WriteString(strings.Repeat("x", 5000) + "\n")
	for i := 0; i < 250; i++ {
		fmt.Fprintf(&b, "flood %d\n", i)
	}
	appendTo(t, filepath.Join(out, "runner.log"), b.String())

	lines, err := m.ReadGuestLogs(context.Background(), run, offsets)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) > maxLiveLines+1 {
		t.Errorf("returned %d lines; the guest must not be able to flood the log", len(lines))
	}
	if strings.ContainsAny(lines[0].Text, "\x1b\x00") {
		t.Errorf("control characters survived: %q", lines[0].Text)
	}
	for _, l := range lines {
		if len(l.Text) > maxLiveLineSize {
			t.Errorf("a %d-byte line got through", len(l.Text))
		}
	}
	if !strings.Contains(lines[len(lines)-1].Text, "more lines not shown") {
		t.Errorf("the cut must be announced, last line = %q", lines[len(lines)-1].Text)
	}
}

func TestReadGuestLogsIgnoresLinksAndForeignDirectories(t *testing.T) {
	m, run, out := logFixture(t)
	secret := filepath.Join(t.TempDir(), "secret.txt")
	_ = os.WriteFile(secret, []byte("host secret\n"), 0o600)
	if err := os.Symlink(secret, filepath.Join(out, "bootstrap.log")); err != nil {
		t.Skipf("cannot create a symlink here: %v", err)
	}
	if lines, _ := m.ReadGuestLogs(context.Background(), run, map[string]int64{}); len(lines) != 0 {
		t.Errorf("followed a link out of the run directory: %v", lines)
	}

	outside := Run{Dir: t.TempDir()}
	_ = os.MkdirAll(filepath.Join(outside.Dir, "out"), 0o750)
	appendTo(t, filepath.Join(outside.Dir, "out", "runner.log"), "x\n")
	if lines, _ := m.ReadGuestLogs(context.Background(), outside, map[string]int64{}); len(lines) != 0 {
		t.Error("read a directory outside the runs directory")
	}
}

func TestReadGuestLogsRestartsWhenAFileShrinks(t *testing.T) {
	m, run, out := logFixture(t)
	offsets := map[string]int64{}
	p := filepath.Join(out, "runner.log")
	appendTo(t, p, "a long first line\n")
	_, _ = m.ReadGuestLogs(context.Background(), run, offsets)

	_ = os.WriteFile(p, []byte("new\n"), 0o600)
	lines, _ := m.ReadGuestLogs(context.Background(), run, offsets)
	if texts(lines) != "runner:new" {
		t.Errorf("after truncation = %q", texts(lines))
	}
}
