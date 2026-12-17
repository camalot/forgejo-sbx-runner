package health

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/camalot/forgejo-sbx-runner/internal/supervisor"
)

// ErrNoFile means there is no health file: `run` has never started here, or the
// file was removed.
var ErrNoFile = errors.New("no health file")

// RefreshInterval is how often `run` asks a Recorder to rewrite the file so that
// UpdatedAt stays current.
const RefreshInterval = 15 * time.Second

// Recorder keeps the current Snapshot and writes it to a file. It implements
// supervisor.Observer. The zero value is not usable; use NewRecorder.
type Recorder struct {
	path string
	now  func() time.Time

	mu      sync.Mutex
	snap    Snapshot
	lastErr string // last write error reported, to avoid repeating it

	// OnWriteError is called when the file cannot be written, once per distinct
	// error. It may be nil.
	OnWriteError func(error)
}

// NewRecorder returns a Recorder for this process. It does not write until
// Flush or Run.
func NewRecorder(path, version string, pid int) *Recorder {
	return newRecorder(path, version, pid, time.Now)
}

func newRecorder(path, version string, pid int, now func() time.Time) *Recorder {
	t := now()
	return &Recorder{
		path: path,
		now:  now,
		snap: Snapshot{PID: pid, Version: version, StartedAt: t, UpdatedAt: t, State: "starting", StateSince: t},
	}
}

// Snapshot returns a copy of the current state, stamped with the current time
// as UpdatedAt, which is what a reader sees as of now.
func (r *Recorder) Snapshot() Snapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.snap
	s.UpdatedAt = r.now()
	return s
}

// StateChanged records the supervisor's new state and writes the file.
func (r *Recorder) StateChanged(st supervisor.State) {
	r.mu.Lock()
	t := r.now()
	if string(st) != r.snap.State {
		r.snap.State, r.snap.StateSince = string(st), t
	}
	r.snap.UpdatedAt = t
	r.mu.Unlock()
	_ = r.Flush()
}

// CycleFinished records a finished cycle and writes the file. A cycle that was
// cancelled because `run` is stopping counts as neither a failure nor a success.
func (r *Recorder) CycleFinished(res supervisor.CycleResult) {
	r.mu.Lock()
	t := r.now()
	info := &CycleInfo{At: t, Outcome: res.Outcome.String(), JobPickedUp: res.JobPickedUp, ExitCode: res.ExitCode}
	if err := errors.Join(res.Err, res.TeardownErr); err != nil {
		info.Error = err.Error()
	}
	r.snap.Cycles++
	r.snap.LastCycle = info
	switch {
	case res.Outcome == supervisor.OutcomeCanceled:
		// Neither: the operator asked for a stop.
	case res.NeedsBackoff():
		r.snap.ConsecutiveFailures++
	default:
		r.snap.ConsecutiveFailures = 0
		ok := t
		r.snap.LastSuccess = &ok
	}
	r.snap.UpdatedAt = t
	r.mu.Unlock()
	_ = r.Flush()
}

// Flush writes the current snapshot, replacing the file atomically. A failure is
// returned and also reported once through OnWriteError.
func (r *Recorder) Flush() error {
	snap := r.Snapshot()
	err := write(r.path, snap)

	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case err == nil:
		r.lastErr = ""
	case err.Error() != r.lastErr:
		r.lastErr = err.Error()
		if r.OnWriteError != nil {
			r.OnWriteError(err)
		}
	}
	return err
}

// Run refreshes the file every `every` (RefreshInterval is the usual value)
// until ctx ends. The refresh is what lets a reader tell a dead process from a
// quiet one.
func (r *Recorder) Run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			_ = r.Flush()
		}
	}
}

// write replaces path with the JSON for s, through a temporary file in the same
// directory so a reader never sees a partial file.
func write(path string, s Snapshot) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return fmt.Errorf("write health file: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "health.*.tmp")
	if err != nil {
		return fmt.Errorf("write health file: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // no-op after a successful rename
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write health file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write health file: %w", err)
	}
	// Windows refuses to replace a file a reader has open for an instant; retry briefly.
	var renameErr error
	for range 5 {
		if renameErr = os.Rename(tmp.Name(), path); renameErr == nil {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return fmt.Errorf("write health file: %w", renameErr)
}

// Read loads the health file at path. A missing file returns ErrNoFile.
func Read(path string) (Snapshot, error) {
	data, err := os.ReadFile(path) //nolint:gosec // G304: the path is <data_dir>\health.json from the operator's configuration
	if errors.Is(err, fs.ErrNotExist) {
		return Snapshot{}, fmt.Errorf("%w at %s: `sbx-runner run` has not started on this host", ErrNoFile, path)
	}
	if err != nil {
		return Snapshot{}, fmt.Errorf("read health file: %w", err)
	}
	var s Snapshot
	if err := json.Unmarshal(data, &s); err != nil {
		return Snapshot{}, fmt.Errorf("parse health file %s: %w", path, err)
	}
	return s, nil
}
