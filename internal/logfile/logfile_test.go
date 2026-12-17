package logfile

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestWritesAndCreatesTheDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", "a.log")
	w, err := Open(path, 1024, 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("hello\n")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if got := read(t, path); got != "hello\n" {
		t.Errorf("file = %q", got)
	}
}

func TestRotatesAndKeepsTheNewestFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.log")
	w, err := Open(path, 10, 2)
	if err != nil {
		t.Fatal(err)
	}
	// Each line is 6 bytes and the limit is 10, so every write after the first rotates.
	for _, line := range []string{"one-1\n", "two-2\n", "thr-3\n", "fou-4\n", "fiv-5\n", "six-6\n", "sev-7\n"} {
		if _, err := w.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	_ = w.Close()

	if got := read(t, path); got != "sev-7\n" {
		t.Errorf("current = %q", got)
	}
	if got := read(t, path+".1"); got != "six-6\n" {
		t.Errorf(".1 = %q", got)
	}
	if got := read(t, path+".2"); got != "fiv-5\n" {
		t.Errorf(".2 = %q", got)
	}
	if _, err := os.Stat(path + ".3"); !os.IsNotExist(err) {
		t.Errorf("a third rotated file was kept (err %v)", err)
	}
}

func TestAppendsToAnExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.log")
	if err := os.WriteFile(path, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w, err := Open(path, 1024, 1)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("new\n"))
	_ = w.Close()
	if got := read(t, path); got != "old\nnew\n" {
		t.Errorf("file = %q", got)
	}
}

func TestAnExistingLargeFileRotatesOnFirstWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.log")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", 20)), 0o600); err != nil {
		t.Fatal(err)
	}
	w, err := Open(path, 10, 1)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("fresh\n"))
	_ = w.Close()
	if got := read(t, path); got != "fresh\n" {
		t.Errorf("current = %q", got)
	}
	if got := read(t, path+".1"); got != strings.Repeat("x", 20) {
		t.Errorf(".1 = %q", got)
	}
}

func TestConcurrentWritesAreNotLost(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.log")
	w, err := Open(path, 1<<20, 1)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				_, _ = w.Write([]byte("0123456789\n"))
			}
		}()
	}
	wg.Wait()
	_ = w.Close()
	if got := len(read(t, path)); got != 20*50*11 {
		t.Errorf("wrote %d bytes, want %d", got, 20*50*11)
	}
}

func TestOpenRejectsBadLimits(t *testing.T) {
	if _, err := Open(filepath.Join(t.TempDir(), "a.log"), 0, 1); err == nil {
		t.Error("size 0 accepted")
	}
	if _, err := Open(filepath.Join(t.TempDir(), "a.log"), 1, 0); err == nil {
		t.Error("keep 0 accepted")
	}
}

func TestWriteAfterCloseFails(t *testing.T) {
	w, err := Open(filepath.Join(t.TempDir(), "a.log"), 10, 1)
	if err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	if _, err := w.Write([]byte("x")); err == nil {
		t.Error("write after close succeeded")
	}
}
