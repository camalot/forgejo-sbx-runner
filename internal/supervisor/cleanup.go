package supervisor

import (
	"context"
	"errors"
	"fmt"

	"github.com/camalot/forgejo-sbx-runner/internal/forgejo"
	"github.com/camalot/forgejo-sbx-runner/internal/provision"
	"github.com/camalot/forgejo-sbx-runner/internal/sandbox"
)

// CleanupDriver is what Cleanup needs from a sandbox backend.
type CleanupDriver interface {
	sandbox.Driver
	sandbox.Lister
}

// CleanupResult says what Cleanup found. With DryRun it lists what would be
// removed; otherwise it lists what was.
type CleanupResult struct {
	Sandboxes []string // ids of sandboxes that were running
	RunDirs   []string // run directories left under <data_dir>\runs
}

// Empty reports whether there was nothing to clean.
func (r CleanupResult) Empty() bool {
	return len(r.Sandboxes) == 0 && len(r.RunDirs) == 0
}

// Cleanup stops every running sandbox, then deletes leftover run directories
// (which hold single-use tokens). Windows Sandbox allows one instance per
// host, so any sandbox found is assumed to be an orphan of a crashed
// supervisor; that includes one a person started by hand. The order matters:
// directories are only deleted once no sandbox can still have them mapped.
// If a sandbox cannot be stopped, directories are left alone.
func Cleanup(ctx context.Context, drv CleanupDriver, runsDir string, dryRun bool) (CleanupResult, error) {
	var res CleanupResult

	running, err := drv.List(ctx)
	if err != nil {
		return res, fmt.Errorf("list sandboxes: %w", err)
	}
	for _, h := range running {
		res.Sandboxes = append(res.Sandboxes, h.ID)
	}

	if res.RunDirs, err = provision.StaleRuns(runsDir); err != nil {
		return res, err
	}
	if dryRun {
		return res, nil
	}

	var errs []error
	for _, h := range running {
		if err := drv.Stop(ctx, h); err != nil {
			errs = append(errs, fmt.Errorf("stop sandbox %s: %w", h.ID, err))
		}
	}
	if len(errs) > 0 {
		return res, errors.Join(errs...)
	}
	if err := provision.RemoveRuns(runsDir, res.RunDirs); err != nil {
		return res, err
	}
	return res, nil
}

// RunnerCleaner is what CleanupRunners needs from Forgejo.
type RunnerCleaner interface {
	// Orphans lists the runners this configuration created and never removed.
	Orphans(ctx context.Context) ([]forgejo.RunnerInfo, error)
	Delete(ctx context.Context, r forgejo.Runner) error
}

// CleanupRunners deletes the runners a crashed supervisor left in Forgejo.
// Forgejo removes an ephemeral runner only after it has run a job, so a runner
// that never got one stays until someone deletes it. With dryRun it only lists
// them. It returns the runners it found (all of them with dryRun, otherwise
// those it deleted) and joins the errors of any it could not delete.
func CleanupRunners(ctx context.Context, rc RunnerCleaner, dryRun bool) ([]forgejo.RunnerInfo, error) {
	found, err := rc.Orphans(ctx)
	if err != nil {
		return nil, err
	}
	if dryRun {
		return found, nil
	}
	var done []forgejo.RunnerInfo
	var errs []error
	for _, r := range found {
		if err := rc.Delete(ctx, forgejo.Runner{ID: r.ID, UUID: r.UUID}); err != nil {
			errs = append(errs, err)
			continue
		}
		done = append(done, r)
	}
	return done, errors.Join(errs...)
}
