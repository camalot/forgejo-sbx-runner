package provision

import (
	"context"

	"github.com/camalot/forgejo-sbx-runner/internal/forgejo"
	"github.com/camalot/forgejo-sbx-runner/internal/sandbox"
)

// Run is a prepared per-cycle run directory and everything needed to boot and
// drive a sandbox from it.
type Run struct {
	ID        string
	Dir       string // host run directory
	ConfigXML string // Windows Sandbox configuration for sandbox.Spec
	Command   sandbox.Command
}

// Report summarizes what the guest left in out\ (status.json and log tails).
// It is for the supervisor log only.
type Report struct {
	Summary string
	// BootstrapSeconds is how long the guest's bootstrap took, from status.json.
	// Nil when the guest did not report it (bootstrap did not finish).
	BootstrapSeconds *float64
}

// Provisioner builds and disposes of per-cycle run directories.
type Provisioner interface {
	// Prepare creates the run directory for runner and renders its files. On
	// error it removes anything it created.
	Prepare(ctx context.Context, r forgejo.Runner) (Run, error)

	// JobPickedUp reports whether the guest runner has accepted a job, based
	// on the runner log in out\ or Forgejo's API.
	JobPickedUp(ctx context.Context, run Run) (bool, error)

	// Finish reads the guest's results, then deletes the run directory. It
	// deletes even when reading fails, and must only be called after the
	// sandbox has stopped.
	Finish(ctx context.Context, run Run) (Report, error)
}
