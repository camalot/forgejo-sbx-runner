// Package launcher registers and controls the two ways to run `sbx-runner run`
// unattended: a Scheduled Task (the default) and a Windows service. Both take the
// same Spec and offer the same verbs, so the commands are written once.
//
// Nothing here has been run against a real Task Scheduler or Service Control
// Manager with a dedicated account yet; see docs/DESIGN.md section 15.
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

	// User is the dedicated local account, as DOMAIN\name or .\name.
	User string
	// Password is the account's password. It is handed to the Task Scheduler or
	// the Service Control Manager and is never logged or put on a command line.
	Password string
	// HighestPrivileges runs the task with the account's highest privileges
	// (ignored by services).
	HighestPrivileges bool
}

// Status is what a launcher knows about itself.
type Status struct {
	Registered bool
	// State is the launcher's own word: Ready, Running, Disabled for a task;
	// Running, Stopped, StartPending... for a service.
	State   string
	Running bool
	// User is the account it runs as.
	User string
	// LastRun is when it last started; zero when unknown or never.
	LastRun time.Time
	// LastResult describes how the last run ended: a Task Scheduler result code
	// or a service exit code. Empty when unknown.
	LastResult string
}

// Launcher controls one registered launcher.
type Launcher interface {
	// Kind names it for messages: "Scheduled Task" or "Windows service".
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

// ServiceName is the name of both the task and the service.
const ServiceName = "sbx-runner"

// Description is the text shown for both.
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
