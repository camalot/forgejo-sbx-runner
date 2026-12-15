package sandbox

import "context"

// Spec describes the sandbox to boot.
type Spec struct {
	// ConfigXML is the complete Windows Sandbox configuration document. It is
	// passed to `wsb start --config` as an XML string, not a file path.
	ConfigXML string
}

// Handle identifies a running sandbox. The zero value means no sandbox.
type Handle struct {
	ID string
}

// Command is a process to run inside the guest as SYSTEM.
type Command struct {
	Line    string // command line, e.g. powershell -File C:\sbx\in\bootstrap.ps1
	WorkDir string // guest working directory
}

// Driver controls the sandbox backend. Windows Sandbox allows one instance per
// host, so a Driver manages at most one sandbox at a time.
type Driver interface {
	// Preflight verifies the host can run the backend (edition, build,
	// feature, virtualization). It is called once at startup.
	Preflight(ctx context.Context) error

	// Start boots a sandbox and returns once the guest accepts Exec. If the
	// sandbox got an id but never became ready, Start returns that Handle
	// together with the error so the caller can Stop it. ctx carries the boot
	// timeout.
	Start(ctx context.Context, spec Spec) (Handle, error)

	// Exec runs cmd in the guest, blocks until the process exits, and returns
	// its exit code. When ctx ends it must kill the host-side process and
	// return promptly. A non-zero exit code is not an error; err is reserved
	// for failures to run the command or read its result.
	Exec(ctx context.Context, h Handle, cmd Command) (exitCode int, err error)

	// Stop forcefully stops the sandbox and confirms it is gone. It is
	// idempotent: stopping a sandbox that no longer exists returns nil.
	Stop(ctx context.Context, h Handle) error
}

// Lister is implemented by drivers that can enumerate running sandboxes. The
// cleanup and doctor commands need it; the supervisor does not.
type Lister interface {
	// List returns the sandboxes that are currently running.
	List(ctx context.Context) ([]Handle, error)
}
