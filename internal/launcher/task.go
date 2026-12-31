package launcher

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/camalot/forgejo-sbx-runner/internal/instance"
)

// PowerShellFunc runs a script and returns its standard output.
type PowerShellFunc func(ctx context.Context, script string) (string, error)

// Task is the Scheduled Task launcher. It drives the ScheduledTasks PowerShell
// module, which every supported Windows version has.
type Task struct {
	// Name is the task's name in the root folder of the Task Scheduler.
	Name string
	// PowerShell runs scripts. Nil uses powershell.exe.
	PowerShell PowerShellFunc
	// Signal asks `run` to stop gracefully. Nil uses the stop event.
	Signal func() error
	// PollEvery is how often Start and Stop check the task's state. Default 2s.
	PollEvery time.Duration
	// StartWait is how long Start waits for the task to be running. Default 10s.
	StartWait time.Duration
}

// NewTask returns a launcher for the task called name.
func NewTask(name string) *Task { return &Task{Name: name} }

// Kind implements Launcher.
func (t *Task) Kind() string { return "Scheduled Task" }

func (t *Task) ps(ctx context.Context, script string) (string, error) {
	if t.PowerShell != nil {
		return t.PowerShell(ctx, script)
	}
	return runPowerShell(ctx, script)
}

func (t *Task) pollEvery() time.Duration {
	if t.PollEvery > 0 {
		return t.PollEvery
	}
	return 2 * time.Second
}

func runPowerShell(ctx context.Context, script string) (string, error) {
	// The script is built by this package from fixed text and quoted values.
	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script) //nolint:gosec // G204: see above
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			first, _, _ := strings.Cut(strings.TrimSpace(string(ee.Stderr)), "\n")
			return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(first))
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// psQuote returns s as a PowerShell single-quoted string. PowerShell also reads
// the typographic single quotes as quote characters, so they are doubled too.
func psQuote(s string) string {
	var b strings.Builder
	b.WriteByte('\'')
	for _, r := range s {
		b.WriteRune(r)
		switch r {
		case '\'', '‘', '’', '‚', '‛':
			b.WriteRune(r)
		}
	}
	b.WriteByte('\'')
	return b.String()
}

// checkPlain rejects values that cannot be a single line.
func checkPlain(name, s string) error {
	if strings.ContainsAny(s, "\r\n\x00") {
		return fmt.Errorf("%s must not contain line breaks", name)
	}
	return nil
}

// userExpr returns the PowerShell expression for an account name. The Task
// Scheduler does not take the .\name form, so it becomes COMPUTERNAME\name.
func userExpr(user string) string {
	if name, ok := strings.CutPrefix(user, `.\`); ok {
		return `"$env:COMPUTERNAME\" + ` + psQuote(name)
	}
	return psQuote(user)
}

// registerScript builds the script that creates the task. Settings follow
// DESIGN.md 15.5.
func (t *Task) registerScript(s Spec) (string, error) {
	for name, v := range map[string]string{"task name": t.Name, "executable": s.Exe, "arguments": CommandLine(s.Args),
		"working directory": s.WorkDir, "description": s.Description, "user": s.User} {
		if err := checkPlain(name, v); err != nil {
			return "", err
		}
	}
	var b strings.Builder
	b.WriteString("$ErrorActionPreference = 'Stop'\n")
	fmt.Fprintf(&b, "$user = %s\n", userExpr(s.User))
	fmt.Fprintf(&b, "$action = New-ScheduledTaskAction -Execute %s -Argument %s", psQuote(s.Exe), psQuote(CommandLine(s.Args)))
	if s.WorkDir != "" {
		fmt.Fprintf(&b, " -WorkingDirectory %s", psQuote(s.WorkDir))
	}
	b.WriteString("\n")
	// Only at the account's logon, delayed so vmcompute and networking are up
	// when the logon is automatic at boot (F3). There is no boot trigger: with no
	// session there is nothing that could start.
	b.WriteString("$logon = New-ScheduledTaskTrigger -AtLogOn -User $user\n$logon.Delay = 'PT30S'\n")
	// Interactive is "run only when the user is logged on": no password is stored.
	// Limited because wsb fails from an elevated process.
	b.WriteString("$principal = New-ScheduledTaskPrincipal -UserId $user -LogonType Interactive -RunLevel Limited\n")
	// No time limit, start when available, restart 3 times a minute apart,
	// never a second instance. Battery settings matter on a laptop host.
	b.WriteString("$settings = New-ScheduledTaskSettingsSet -ExecutionTimeLimit ([TimeSpan]::Zero) -StartWhenAvailable " +
		"-RestartCount 3 -RestartInterval (New-TimeSpan -Minutes 1) -MultipleInstances IgnoreNew " +
		"-AllowStartIfOnBatteries -DontStopIfGoingOnBatteries\n")
	fmt.Fprintf(&b, "Register-ScheduledTask -TaskName %s -Description %s -Action $action -Trigger $logon -Principal $principal -Settings $settings | Out-Null\n",
		psQuote(t.Name), psQuote(s.Description))
	return b.String(), nil
}

// Register implements Launcher.
func (t *Task) Register(ctx context.Context, s Spec) error {
	if strings.TrimSpace(s.User) == "" {
		return errors.New("an account is required")
	}
	st, err := t.Status(ctx)
	if err != nil {
		return err
	}
	if st.Registered {
		return fmt.Errorf("the %s %q is %w", t.Kind(), t.Name, ErrAlreadyRegistered)
	}
	script, err := t.registerScript(s)
	if err != nil {
		return err
	}
	if _, err := t.ps(ctx, script); err != nil {
		return fmt.Errorf("register the %s: %w", t.Kind(), err)
	}
	return nil
}

// Unregister implements Launcher.
func (t *Task) Unregister(ctx context.Context) error {
	if err := checkPlain("task name", t.Name); err != nil {
		return err
	}
	_, err := t.ps(ctx, fmt.Sprintf("$ErrorActionPreference = 'Stop'; Unregister-ScheduledTask -TaskName %s -Confirm:$false", psQuote(t.Name)))
	if err != nil {
		return fmt.Errorf("unregister the %s: %w", t.Kind(), err)
	}
	return nil
}

// Start implements Launcher. The Task Scheduler accepts a start request for an
// account that is not logged on and then does nothing, so Start waits to see the
// task running.
func (t *Task) Start(ctx context.Context) error {
	if _, err := t.ps(ctx, fmt.Sprintf("$ErrorActionPreference = 'Stop'; Start-ScheduledTask -TaskName %s", psQuote(t.Name))); err != nil {
		return fmt.Errorf("start the %s: %w", t.Kind(), err)
	}
	wait := t.StartWait
	if wait <= 0 {
		wait = 10 * time.Second
	}
	deadline := time.Now().Add(wait)
	for {
		st, err := t.Status(ctx)
		if err != nil {
			return err
		}
		if st.Running {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the %s is not running after %s: it starts only while %s is logged on; "+
				"if that account is logged on, `run` exited at once (see the log file)", t.Kind(), wait, st.User)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(t.pollEvery()):
		}
	}
}

// Stop implements Launcher. Ending a Scheduled Task terminates its process, which
// would leave a sandbox and a Forgejo runner behind, so it first signals `run` to
// finish its teardown and only terminates the task after timeout.
func (t *Task) Stop(ctx context.Context, timeout time.Duration) (bool, error) {
	st, err := t.Status(ctx)
	if err != nil {
		return false, err
	}
	if !st.Registered {
		return false, fmt.Errorf("the %s %q is not registered", t.Kind(), t.Name)
	}
	if !st.Running {
		return false, nil
	}

	signal := t.Signal
	if signal == nil {
		signal = func() error { return instance.SignalStop(instance.StopEventName) }
	}
	switch err := signal(); {
	case err == nil:
		every := t.pollEvery()
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return false, ctx.Err()
			case <-time.After(every):
			}
			if st, err := t.Status(ctx); err == nil && !st.Running {
				return false, nil
			}
		}
	case errors.Is(err, instance.ErrNotRunning):
		// `run` has not started its stop watcher, so it has no sandbox to tear down.
	default:
		return false, fmt.Errorf("ask the runner to stop: %w", err)
	}

	if _, err := t.ps(ctx, fmt.Sprintf("$ErrorActionPreference = 'Stop'; Stop-ScheduledTask -TaskName %s", psQuote(t.Name))); err != nil {
		return true, fmt.Errorf("stop the %s: %w", t.Kind(), err)
	}
	return true, nil
}

// taskInfo is what the status script prints.
type taskInfo struct {
	Registered bool   `json:"Registered"`
	State      string `json:"State"`
	User       string `json:"User"`
	LogonType  string `json:"LogonType"`
	LastRun    string `json:"LastRun"`
	LastResult int64  `json:"LastResult"`
}

// Status implements Launcher.
func (t *Task) Status(ctx context.Context) (Status, error) {
	if err := checkPlain("task name", t.Name); err != nil {
		return Status{}, err
	}
	n := psQuote(t.Name)
	script := "$ErrorActionPreference = 'Stop'\n" +
		"$t = Get-ScheduledTask -TaskName " + n + " -ErrorAction SilentlyContinue\n" +
		"if (-not $t) { '{\"Registered\":false}'; exit 0 }\n" +
		"$i = Get-ScheduledTaskInfo -TaskName " + n + "\n" +
		"[pscustomobject]@{ Registered = $true; State = [string]$t.State; User = [string]$t.Principal.UserId; LogonType = [string]$t.Principal.LogonType; " +
		"LastRun = $i.LastRunTime.ToString('o'); LastResult = [int64]$i.LastTaskResult } | ConvertTo-Json -Compress"
	out, err := t.ps(ctx, script)
	if err != nil {
		return Status{}, fmt.Errorf("read the %s: %w", t.Kind(), err)
	}
	var info taskInfo
	if err := json.Unmarshal([]byte(out), &info); err != nil {
		return Status{}, fmt.Errorf("read the %s: unexpected output %q", t.Kind(), out)
	}
	if !info.Registered {
		return Status{}, nil
	}
	st := Status{Registered: true, State: info.State, Running: info.State == "Running", User: info.User, LogonType: info.LogonType}
	// A task that never ran reports a date in 1999.
	if when, err := time.Parse(time.RFC3339Nano, info.LastRun); err == nil && when.Year() >= 2000 {
		st.LastRun = when
		st.LastResult = describeTaskResult(uint32(info.LastResult)) //nolint:gosec // G115: a Task Scheduler result is a 32-bit code
	}
	return st, nil
}

// describeTaskResult names the Task Scheduler result codes an operator is most
// likely to meet, and falls back to hex.
func describeTaskResult(code uint32) string {
	names := map[uint32]string{
		0x00000000: "success (exit code 0)",
		0x00041301: "the task is running",
		0x00041303: "the task has not run yet",
		0x00041306: "the task was terminated by the user",
		0xC000013A: "the process was ended with Ctrl+C",
		0x800710E0: "the request was refused: the account may not be logged on",
		0x80070005: "access denied",
		0x80070002: "the executable or a path was not found",
	}
	if n, ok := names[code]; ok {
		return fmt.Sprintf("%s (0x%08X)", n, code)
	}
	return fmt.Sprintf("0x%08X", code)
}
