package provision

import (
	"os"
	"path/filepath"
	"testing"
)

func TestStaleRunsAndRemoveRuns(t *testing.T) {
	runs := filepath.Join(t.TempDir(), "runs")

	if got, err := StaleRuns(runs); err != nil || len(got) != 0 {
		t.Fatalf("missing runs dir: %v, %v", got, err)
	}

	for _, d := range []string{"a/out", "b/in"} {
		if err := os.MkdirAll(filepath.Join(runs, d), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(runs, "a", "out", "x.log"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	dirs, err := StaleRuns(runs)
	if err != nil || len(dirs) != 2 {
		t.Fatalf("StaleRuns = %v, %v", dirs, err)
	}
	if err := RemoveRuns(runs, dirs); err != nil {
		t.Fatal(err)
	}
	if left, _ := StaleRuns(runs); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
	if _, err := os.Stat(runs); err != nil {
		t.Errorf("the runs directory itself must survive: %v", err)
	}
}

func TestRemoveRunsRefusesPathsOutsideTheRunsDir(t *testing.T) {
	base := t.TempDir()
	runs := filepath.Join(base, "runs")
	victim := filepath.Join(base, "victim")
	nested := filepath.Join(runs, "a", "deeper")
	for _, d := range []string{runs, victim, nested} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	for _, bad := range []string{victim, runs, nested, filepath.Join(runs, "..", "victim")} {
		if err := RemoveRuns(runs, []string{bad}); err == nil {
			t.Errorf("RemoveRuns accepted %q", bad)
		}
	}
	for _, d := range []string{victim, nested} {
		if _, err := os.Stat(d); err != nil {
			t.Errorf("%s was removed: %v", d, err)
		}
	}
}
