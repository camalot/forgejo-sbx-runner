// Package launcher registers and controls the Scheduled Task that runs
// `sbx-runner run`. The task runs in the account's interactive session, because
// Windows Sandbox refuses to start without one (docs/wsb-findings.md). For the
// same reason there is no Windows service: a service always runs in session 0.
//
// Nothing here has been run against a real Task Scheduler with a dedicated
// account in this form yet; see docs/DESIGN.md section 15.
package launcher

import (
	"context"
	"errors"
	"strings"
	"time"
)

// Spec is what to run, and as whom.
type Spec struct {
	// Exe is the absolute path of sbx-runner.exe.
	Exe string
	// Args are the arguments after Exe, for example --config <path> run.
	Args []string
	// WorkDir is the working directory of the process.
	WorkDir string
	// Description is shown in the Task Scheduler or the Services list.
	Description string

	// User is the account the task runs as, as .\name, DOMAIN\name or name. The
	// task runs only while that account is logged on.
	User string
}

// Status is what a launcher knows about itself.
type Status struct {
	Registered bool
	// State is the Task Scheduler's word: Ready, Running, Disabled...
	State   string
	Running bool
	// User is the account it runs as.
	User string
	// LogonType is the task's logon type. Anything but LogonInteractive (a task
	// registered by an earlier version) cannot start a sandbox.
	LogonType string
	// LastRun is when it last started; zero when unknown or never.
	LastRun time.Time
	// LastResult describes how the last run ended, from the Task Scheduler result
	// code. Empty when unknown.
	LastResult string
}

// LogonInteractive is the only logon type that can start a sandbox: "run only
// when the user is logged on".
const LogonInteractive = "Interactive"

// Launcher controls one registered launcher.
type Launcher interface {
	// Kind names it for messages: "Scheduled Task".
	Kind() string
	// Register creates it. It fails if one is already registered.
	Register(ctx context.Context, spec Spec) error
	// Unregister deletes it. It does not stop it first.
	Unregister(ctx context.Context) error
	// Start starts it.
	Start(ctx context.Context) error
	// Stop asks the running supervisor to finish its teardown and exit, and waits
	// up to timeout. forced is true when it had to be terminated instead.
	Stop(ctx context.Context, timeout time.Duration) (forced bool, err error)
	// Status reports on it. An unregistered launcher is not an error.
	Status(ctx context.Context) (Status, error)
}

// TaskName is the name of the task.
const TaskName = "sbx-runner"

// Description is the text shown for the task.
const Description = "Runs Forgejo Actions jobs in disposable Windows Sandboxes (sbx-runner run)."

// ErrAlreadyRegistered is returned by Register when the name is taken.
var ErrAlreadyRegistered = errors.New("already registered")

// quoteArg quotes one argument for a Windows command line, the way
// CommandLineToArgvW reads it back.
func quoteArg(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\"") {
		return s
	}
	var b strings.Builder
	b.WriteByte('"')
	backslashes := 0
	for _, r := range s {
		switch r {
		case '\\':
			backslashes++
		case '"':
			b.WriteString(strings.Repeat(`\`, backslashes*2+1))
			b.WriteByte('"')
			backslashes = 0
		default:
			b.WriteString(strings.Repeat(`\`, backslashes))
			backslashes = 0
			b.WriteRune(r)
		}
	}
	b.WriteString(strings.Repeat(`\`, backslashes*2))
	b.WriteByte('"')
	return b.String()
}

// CommandLine joins args into one Windows command-line string.
func CommandLine(args []string) string {
	q := make([]string, len(args))
	for i, a := range args {
		q[i] = quoteArg(a)
	}
	return strings.Join(q, " ")
}
