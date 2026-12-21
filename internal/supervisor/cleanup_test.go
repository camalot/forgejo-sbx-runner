package supervisor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/camalot/forgejo-sbx-runner/internal/forgejo"
	"github.com/camalot/forgejo-sbx-runner/internal/sandbox"
)

type fakeCleanupDriver struct {
	*fakes
	running []sandbox.Handle
	listErr error
	stopped []string
	stopErr error
}

func (d *fakeCleanupDriver) List(context.Context) ([]sandbox.Handle, error) {
	return d.running, d.listErr
}

func (d *fakeCleanupDriver) Stop(_ context.Context, h sandbox.Handle) error {
	d.stopped = append(d.stopped, h.ID)
	return d.stopErr
}

func runsWith(t *testing.T, names ...string) string {
	t.Helper()
	runs := filepath.Join(t.TempDir(), "runs")
	for _, n := range names {
		if err := os.MkdirAll(filepath.Join(runs, n, "in"), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	return runs
}

func TestCleanupStopsSandboxesThenRemovesRunDirs(t *testing.T) {
	runs := runsWith(t, "r1", "r2")
	d := &fakeCleanupDriver{fakes: &fakes{}, running: []sandbox.Handle{{ID: "s1"}}}

	res, err := Cleanup(context.Background(), d, runs, false)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(d.stopped, []string{"s1"}) || !reflect.DeepEqual(res.Sandboxes, []string{"s1"}) {
		t.Errorf("stopped %v, reported %v", d.stopped, res.Sandboxes)
	}
	if len(res.RunDirs) != 2 {
		t.Errorf("RunDirs = %v", res.RunDirs)
	}
	if left, _ := os.ReadDir(runs); len(left) != 0 {
		t.Errorf("run directories left: %v", left)
	}
}

func TestCleanupDryRunChangesNothing(t *testing.T) {
	runs := runsWith(t, "r1")
	d := &fakeCleanupDriver{fakes: &fakes{}, running: []sandbox.Handle{{ID: "s1"}}}

	res, err := Cleanup(context.Background(), d, runs, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.stopped) != 0 {
		t.Errorf("dry run stopped %v", d.stopped)
	}
	if res.Empty() {
		t.Error("dry run should still report what it found")
	}
	if left, _ := os.ReadDir(runs); len(left) != 1 {
		t.Errorf("dry run removed directories: %v", left)
	}
}

func TestCleanupKeepsRunDirsWhenASandboxWontStop(t *testing.T) {
	runs := runsWith(t, "r1")
	d := &fakeCleanupDriver{fakes: &fakes{}, running: []sandbox.Handle{{ID: "s1"}}, stopErr: errors.New("stuck")}

	if _, err := Cleanup(context.Background(), d, runs, false); err == nil {
		t.Fatal("expected the stop failure")
	}
	if left, _ := os.ReadDir(runs); len(left) != 1 {
		t.Error("run directories must stay while a sandbox may still have them mapped")
	}
}

func TestCleanupOnACleanHost(t *testing.T) {
	d := &fakeCleanupDriver{fakes: &fakes{}}
	res, err := Cleanup(context.Background(), d, filepath.Join(t.TempDir(), "missing"), false)
	if err != nil || !res.Empty() {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
}

func TestCleanupReportsListFailure(t *testing.T) {
	d := &fakeCleanupDriver{fakes: &fakes{}, listErr: errors.New("no wsb")}
	if _, err := Cleanup(context.Background(), d, t.TempDir(), false); err == nil {
		t.Fatal("expected error")
	}
}

type fakeRunnerCleaner struct {
	orphans    []forgejo.RunnerInfo
	listErr    error
	deleted    []int64
	failDelete map[int64]bool
}

func (f *fakeRunnerCleaner) Orphans(context.Context) ([]forgejo.RunnerInfo, error) {
	return f.orphans, f.listErr
}

func (f *fakeRunnerCleaner) Delete(_ context.Context, r forgejo.Runner) error {
	if f.failDelete[r.ID] {
		return errors.New("forbidden")
	}
	f.deleted = append(f.deleted, r.ID)
	return nil
}

func TestCleanupRunnersDeletesOrphans(t *testing.T) {
	f := &fakeRunnerCleaner{orphans: []forgejo.RunnerInfo{{ID: 1}, {ID: 2}}}
	got, err := CleanupRunners(context.Background(), f, false)
	if err != nil || len(got) != 2 || !reflect.DeepEqual(f.deleted, []int64{1, 2}) {
		t.Errorf("got %v, deleted %v, err %v", got, f.deleted, err)
	}
}

func TestCleanupRunnersDryRunDeletesNothing(t *testing.T) {
	f := &fakeRunnerCleaner{orphans: []forgejo.RunnerInfo{{ID: 1}}}
	got, err := CleanupRunners(context.Background(), f, true)
	if err != nil || len(got) != 1 || len(f.deleted) != 0 {
		t.Errorf("got %v, deleted %v, err %v", got, f.deleted, err)
	}
}

func TestCleanupRunnersKeepsGoingAfterAFailedDelete(t *testing.T) {
	f := &fakeRunnerCleaner{orphans: []forgejo.RunnerInfo{{ID: 1}, {ID: 2}, {ID: 3}}, failDelete: map[int64]bool{2: true}}
	got, err := CleanupRunners(context.Background(), f, false)
	if err == nil {
		t.Fatal("want the failed delete reported")
	}
	if !reflect.DeepEqual(f.deleted, []int64{1, 3}) || len(got) != 2 {
		t.Errorf("deleted %v, reported %v", f.deleted, got)
	}
}

func TestCleanupRunnersReportsAListFailure(t *testing.T) {
	_, err := CleanupRunners(context.Background(), &fakeRunnerCleaner{listErr: errors.New("down")}, false)
	if err == nil {
		t.Fatal("want an error")
	}
}
