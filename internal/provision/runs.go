package provision

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// StaleRuns lists the run directories under runsDir. A missing runsDir means
// there are none. Only call this to decide what to clean when no sandbox is
// running: a live cycle's directory is indistinguishable from a leftover one.
func StaleRuns(runsDir string) ([]string, error) {
	entries, err := os.ReadDir(runsDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list run directories: %w", err)
	}
	var dirs []string
	for _, e := range entries {
		// Anything here was made by the supervisor; remove files too so a
		// half-written entry cannot linger.
		dirs = append(dirs, filepath.Join(runsDir, e.Name()))
	}
	return dirs, nil
}

// RemoveRuns deletes each of dirs, which must be direct children of runsDir.
// It tries all of them and joins the errors.
func RemoveRuns(runsDir string, dirs []string) error {
	var errs []error
	for _, d := range dirs {
		if filepath.Dir(filepath.Clean(d)) != filepath.Clean(runsDir) {
			errs = append(errs, fmt.Errorf("refusing to remove %q: not directly inside the runs directory", d))
			continue
		}
		if err := removeAll(d); err != nil {
			errs = append(errs, fmt.Errorf("remove %s: %w", d, err))
		}
	}
	return errors.Join(errs...)
}
