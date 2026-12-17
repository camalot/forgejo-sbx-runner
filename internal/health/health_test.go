package health

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/camalot/forgejo-sbx-runner/internal/supervisor"
)

var t0 = time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)

func snap(mutate func(*Snapshot)) Snapshot {
	s := Snapshot{PID: 1, StartedAt: t0, UpdatedAt: t0, State: "waiting-for-job", StateSince: t0}
	if mutate != nil {
		mutate(&s)
	}
	return s
}

func TestEvaluate(t *testing.T) {
	tests := []struct {
		name   string
		snap   Snapshot
		age    time.Duration
		stale  time.Duration
		want   Level
		reason string
	}{
		{name: "fresh and idle", snap: snap(nil), age: 10 * time.Second, want: LevelOK},
		{name: "two failures are still ok", snap: snap(func(s *Snapshot) { s.ConsecutiveFailures = 2 }), age: time.Second, want: LevelOK},
		{
			name: "three failures in a row", age: time.Second, want: LevelFailing, reason: "3 cycles failed in a row: boom",
			snap: snap(func(s *Snapshot) { s.ConsecutiveFailures = 3; s.LastCycle = &CycleInfo{Error: "boom"} }),
		},
		{name: "stale beats failing", snap: snap(func(s *Snapshot) { s.ConsecutiveFailures = 9 }), age: 5 * time.Minute, want: LevelStale, reason: "not updated for 5m0s"},
		{name: "custom stale limit", snap: snap(nil), age: 20 * time.Second, stale: 10 * time.Second, want: LevelStale},
		{name: "stopped", snap: snap(func(s *Snapshot) { s.State = "stopped" }), age: time.Hour, want: LevelStopped, reason: "stopped"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rep := tt.snap.Evaluate(t0.Add(tt.age), tt.stale)
			if rep.Status != tt.want {
				t.Fatalf("status = %s (%v), want %s", rep.Status, rep.Reasons, tt.want)
			}
			if rep.Healthy() != (tt.want == LevelOK) {
				t.Errorf("Healthy() = %v", rep.Healthy())
			}
			if tt.reason != "" && !strings.Contains(strings.Join(rep.Reasons, ";"), tt.reason) {
				t.Errorf("reasons = %v, want %q", rep.Reasons, tt.reason)
			}
		})
	}
}

// clock is a controllable time source.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newTestRecorder(t *testing.T) (*Recorder, *clock, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sub", "health.json")
	c := &clock{t: t0}
	return newRecorder(path, "1.2.3", 42, c.now), c, path
}

func TestRecorderWritesAndReadReturnsIt(t *testing.T) {
	r, c, path := newTestRecorder(t)
	if err := r.Flush(); err != nil {
		t.Fatal(err)
	}
	c.add(time.Minute)
	r.StateChanged(supervisor.StateBooting)

	got, err := Read(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.PID != 42 || got.Version != "1.2.3" || got.State != "booting" || !got.StartedAt.Equal(t0) ||
		!got.StateSince.Equal(t0.Add(time.Minute)) || !got.UpdatedAt.Equal(t0.Add(time.Minute)) {
		t.Errorf("snapshot = %+v", got)
	}
}

func TestStateSinceOnlyMovesWhenTheStateChanges(t *testing.T) {
	r, c, _ := newTestRecorder(t)
	r.StateChanged(supervisor.StateWaiting)
	c.add(time.Minute)
	r.StateChanged(supervisor.StateWaiting)
	if got := r.Snapshot().StateSince; !got.Equal(t0) {
		t.Errorf("StateSince = %v, want the time of the first change %v", got, t0)
	}
}

func TestCycleAccounting(t *testing.T) {
	r, c, _ := newTestRecorder(t)
	failed := supervisor.CycleResult{Outcome: supervisor.OutcomeFailed, Err: errors.New("register: down")}
	r.CycleFinished(failed)
	r.CycleFinished(failed)
	if s := r.Snapshot(); s.ConsecutiveFailures != 2 || s.Cycles != 2 || s.LastSuccess != nil || s.LastCycle.Error != "register: down" {
		t.Fatalf("after two failures: %+v / %+v", s, s.LastCycle)
	}

	// A cancelled cycle (shutdown) changes neither count.
	r.CycleFinished(supervisor.CycleResult{Outcome: supervisor.OutcomeCanceled})
	if s := r.Snapshot(); s.ConsecutiveFailures != 2 || s.LastSuccess != nil {
		t.Fatalf("cancel changed the counts: %+v", s)
	}

	// A teardown problem is a failure even when the job ran.
	r.CycleFinished(supervisor.CycleResult{Outcome: supervisor.OutcomeJob, TeardownErr: errors.New("stop sandbox")})
	if s := r.Snapshot(); s.ConsecutiveFailures != 3 {
		t.Fatalf("teardown failure not counted: %+v", s)
	}

	// A job (even one with a non-zero guest exit code) resets the streak.
	c.add(time.Hour)
	r.CycleFinished(supervisor.CycleResult{Outcome: supervisor.OutcomeJob, JobPickedUp: true, ExitCode: 7})
	s := r.Snapshot()
	if s.ConsecutiveFailures != 0 || s.LastSuccess == nil || !s.LastSuccess.Equal(t0.Add(time.Hour)) || s.LastCycle.ExitCode != 7 || !s.LastCycle.JobPickedUp {
		t.Fatalf("after a job: %+v / %+v", s, s.LastCycle)
	}

	// An idle recycle is also not a failure.
	r.CycleFinished(supervisor.CycleResult{Outcome: supervisor.OutcomeFailed, Err: errors.New("x")})
	r.CycleFinished(supervisor.CycleResult{Outcome: supervisor.OutcomeIdleTimeout})
	if s := r.Snapshot(); s.ConsecutiveFailures != 0 {
		t.Errorf("idle timeout kept the failure streak: %+v", s)
	}
}

func TestSnapshotIsStampedWithTheCurrentTime(t *testing.T) {
	r, c, _ := newTestRecorder(t)
	c.add(90 * time.Second)
	if got := r.Snapshot().UpdatedAt; !got.Equal(t0.Add(90 * time.Second)) {
		t.Errorf("UpdatedAt = %v", got)
	}
}

func TestRunRefreshesUntilCancelled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "health.json")
	r := NewRecorder(path, "v", 1) // real clock: the refresh must move UpdatedAt
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.Run(ctx, 10*time.Millisecond); close(done) }()

	deadline := time.Now().Add(5 * time.Second)
	var first time.Time
	for time.Now().Before(deadline) {
		s, err := Read(path)
		if err == nil {
			if first.IsZero() {
				first = s.UpdatedAt
			} else if s.UpdatedAt.After(first) {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if s, err := Read(path); err != nil || !s.UpdatedAt.After(first) {
		t.Errorf("UpdatedAt did not advance: first %v, now %+v, err %v", first, s, err)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

func TestFlushReportsEachDistinctWriteErrorOnce(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// A path under a regular file cannot be created.
	r := newRecorder(filepath.Join(blocker, "health.json"), "v", 1, time.Now)
	var errs []error
	r.OnWriteError = func(err error) { errs = append(errs, err) }
	if err := r.Flush(); err == nil {
		t.Fatal("Flush into an impossible path succeeded")
	}
	_ = r.Flush()
	if len(errs) != 1 {
		t.Errorf("OnWriteError called %d times, want 1", len(errs))
	}
}

func TestReadMissingFile(t *testing.T) {
	_, err := Read(filepath.Join(t.TempDir(), "health.json"))
	if !errors.Is(err, ErrNoFile) {
		t.Fatalf("err = %v, want ErrNoFile", err)
	}
}

func TestReadRejectsGarbage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "health.json")
	_ = os.WriteFile(path, []byte("{not json"), 0o600)
	if _, err := Read(path); err == nil || errors.Is(err, ErrNoFile) {
		t.Fatalf("err = %v", err)
	}
}

func TestWriteLeavesNoTemporaryFiles(t *testing.T) {
	r, _, path := newTestRecorder(t)
	for range 3 {
		r.StateChanged(supervisor.StateWaiting)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "health.json" {
		t.Errorf("directory holds %v, want only health.json", entries)
	}
}

func TestHandler(t *testing.T) {
	live := snap(nil)
	live.UpdatedAt = time.Now()
	h := Handler(func() Snapshot { return live }, time.Minute)

	get := func(method string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, "/healthz", nil))
		return rec
	}

	rec := get(http.MethodGet)
	var rep Report
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &rep) != nil || rep.Status != LevelOK {
		t.Fatalf("healthy: %d %s", rec.Code, rec.Body)
	}

	live.ConsecutiveFailures = FailingAfter
	if rec = get(http.MethodGet); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"failing"`) {
		t.Fatalf("failing: %d %s", rec.Code, rec.Body)
	}
	if rec = get(http.MethodHead); rec.Code != http.StatusServiceUnavailable || rec.Body.Len() != 0 {
		t.Fatalf("HEAD: %d %q", rec.Code, rec.Body)
	}
	if rec = get(http.MethodPost); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST: %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/other", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("other path: %d", rec.Code)
	}
}

func TestServeAnswersOverTCPAndStopsOnCancel(t *testing.T) {
	ln, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	live := snap(nil)
	live.UpdatedAt = time.Now()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, ln, Handler(func() Snapshot { return live }, time.Minute)) }()

	resp, err := http.Get("http://" + ln.Addr().String() + "/healthz") //nolint:noctx // test against a local listener
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d", resp.StatusCode)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Serve: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return after cancel")
	}
}

func TestListenFailsWhenThePortIsTaken(t *testing.T) {
	ln, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	if _, err := Listen(ln.Addr().String()); err == nil {
		t.Fatal("a second listener on the same port succeeded")
	}
}
