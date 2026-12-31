// Package logfile is a size-rotated log file. Nobody watches the output of an
// unattended run, so `run` writes its log here.
package logfile

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// Writer appends to a file and rotates it when it would grow past a size:
// path becomes path.1, path.1 becomes path.2, and so on up to the number of
// files kept; the oldest is deleted. It is safe for concurrent use.
type Writer struct {
	path     string
	maxBytes int64
	keep     int

	mu   sync.Mutex
	f    *os.File
	size int64
}

// Open opens path for appending, creating its directory. maxBytes is the size
// that triggers rotation and keep is how many rotated files to retain; both
// must be positive.
func Open(path string, maxBytes int64, keep int) (*Writer, error) {
	if maxBytes <= 0 || keep <= 0 {
		return nil, fmt.Errorf("log file limits must be positive (size %d, files %d)", maxBytes, keep)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, fmt.Errorf("create log directory: %w", err)
	}
	w := &Writer{path: path, maxBytes: maxBytes, keep: keep}
	if err := w.open(); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *Writer) open() error {
	f, err := os.OpenFile(w.path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o640) //nolint:gosec // G304: the operator chooses the log path
	if err != nil {
		return fmt.Errorf("open log file: %w", err)
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("open log file: %w", err)
	}
	w.f, w.size = f, fi.Size()
	return nil
}

// Write appends p. A rotation that fails (for example because another program
// has the file open) is not an error: logging continues in the current file and
// the next write tries again.
func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return 0, os.ErrClosed
	}
	if w.size > 0 && w.size+int64(len(p)) > w.maxBytes {
		w.rotate()
	}
	n, err := w.f.Write(p)
	w.size += int64(n)
	return n, err
}

// rotate shifts the files up by one and starts a new current file. On any
// failure it keeps appending to whatever file is open.
func (w *Writer) rotate() {
	if err := w.f.Close(); err != nil {
		return
	}
	w.f = nil
	// Reopen in every case so Write always has a file.
	defer func() {
		if err := w.open(); err != nil {
			w.f = nil
		}
	}()

	_ = os.Remove(w.numbered(w.keep))
	for i := w.keep - 1; i >= 1; i-- {
		if err := os.Rename(w.numbered(i), w.numbered(i+1)); err != nil && !os.IsNotExist(err) {
			return
		}
	}
	_ = os.Rename(w.path, w.numbered(1))
}

func (w *Writer) numbered(i int) string { return fmt.Sprintf("%s.%d", w.path, i) }

// Close closes the file.
func (w *Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return nil
	}
	err := w.f.Close()
	w.f = nil
	return err
}
