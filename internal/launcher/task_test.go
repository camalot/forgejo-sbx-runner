package launcher

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/camalot/forgejo-sbx-runner/internal/instance"
)

// fakePS records every script and answers by what the script does.
type fakePS struct {
	mu      sync.Mutex
	scripts []string
	stdins  []string

	status  []string // successive answers to the status script; the last repeats
	failOn  string   // fail any script containing this text
	failErr error
}

func (f *fakePS) run(_ context.Context, script, stdin string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scripts = append(f.scripts, script)
	f.stdins = append(f.stdins, stdin)
	if f.failOn != "" && strings.Contains(script, f.failOn) {
		return "", f.failErr
	}
	if strings.Contains(script, "Get-ScheduledTaskInfo") {
		out := f.status[0]
		if len(f.status) > 1 {
			f.status = f.status[1:]
		}
		return out, nil
	}
	return "", nil
}

func (f *fakePS) ran(substr string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.scripts {
		if strings.Contains(s, substr) {
			return true
		}
	}
	return false
}

const (
	notRegistered = `{"Registered":false}`
	runningTask   = `{"Registered":true,"State":"Running","User":".\\sbx-runner","LastRun":"2026-12-16T08:00:00.0000000+00:00","LastResult":267009}`
	readyTask     = `{"Registered":true,"State":"Ready","User":".\\sbx-runner","LastRun":"2026-12-16T08:00:00.0000000+00:00","LastResult":0}`
	neverRanTask  = `{"Registered":true,"State":"Ready","User":".\\sbx-runner","LastRun":"1999-11-30T00:00:00.0000000+00:00","LastResult":267011}`
)

func newTask(f *fakePS) *Task {
	return &Task{Name: "sbx-runner", PowerShell: f.run, PollEvery: time.Millisecond, Signal: func() error { return nil }}
}

var spec = Spec{
	Exe:         `C:\Program Files\sbx-runner\sbx-runner.exe`,
	Args:        []string{"--config", `C:\ProgramData\sbx-runner\sbx-runner.yml`, "run", "--log-file", `C:\Logs\a b.log`},
	WorkDir:     `C:\ProgramData\sbx-runner`,
	Description: "desc",
	User:        `.\sbx-runner`,
	Password:    "s3cret-pw",
}

func TestRegisterBuildsTheTaskFromTheDesign(t *testing.T) {
	f := &fakePS{status: []string{notRegistered}}
	if err := newTask(f).Register(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	script := f.scripts[len(f.scripts)-1]
	for _, want := range []string{
		`-Execute 'C:\Program Files\sbx-runner\sbx-runner.exe'`,
		`--config C:\ProgramData\sbx-runner\sbx-runner.yml run --log-file "C:\Logs\a b.log"`,
		`-WorkingDirectory 'C:\ProgramData\sbx-runner'`,
		"New-ScheduledTaskTrigger -AtStartup", "$boot.Delay = 'PT30S'",
		`New-ScheduledTaskTrigger -AtLogOn -User '.\sbx-runner'`,
		"-ExecutionTimeLimit ([TimeSpan]::Zero)", "-StartWhenAvailable", "-RestartCount 3",
		"-RestartInterval (New-TimeSpan -Minutes 1)", "-MultipleInstances IgnoreNew",
		`-User '.\sbx-runner' -Password $pw -RunLevel Limited`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("script missing %q:\n%s", want, script)
		}
	}
}

func TestRegisterSendsThePasswordOnStdinOnly(t *testing.T) {
	f := &fakePS{status: []string{notRegistered}}
	if err := newTask(f).Register(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	for _, s := range f.scripts {
		if strings.Contains(s, "s3cret-pw") {
			t.Errorf("the password is in a script:\n%s", s)
		}
	}
	if got := f.stdins[len(f.stdins)-1]; got != "s3cret-pw\n" {
		t.Errorf("stdin = %q", got)
	}
}

func TestRegisterHighestPrivileges(t *testing.T) {
	f := &fakePS{status: []string{notRegistered}}
	s := spec
	s.HighestPrivileges = true
	if err := newTask(f).Register(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	if !f.ran("-RunLevel Highest") {
		t.Error("RunLevel Highest not requested")
	}
}

func TestRegisterRefusesWhenTheTaskExists(t *testing.T) {
	f := &fakePS{status: []string{readyTask}}
	err := newTask(f).Register(context.Background(), spec)
	if !errors.Is(err, ErrAlreadyRegistered) {
		t.Fatalf("err = %v", err)
	}
	if f.ran("Register-ScheduledTask") {
		t.Error("registered over an existing task")
	}
}

func TestRegisterErrorsNeverEchoThePassword(t *testing.T) {
	f := &fakePS{status: []string{notRegistered}, failOn: "Register-ScheduledTask", failErr: errors.New("bad credentials s3cret-pw")}
	err := newTask(f).Register(context.Background(), spec)
	if err == nil || strings.Contains(err.Error(), "s3cret-pw") {
		t.Fatalf("err = %v", err)
	}
}

func TestRegisterValidatesItsInput(t *testing.T) {
	f := &fakePS{status: []string{notRegistered}}
	noPassword := spec
	noPassword.Password = ""
	multiline := spec
	multiline.Description = "a\nb"
	badPassword := spec
	badPassword.Password = "a\nb"
	for name, s := range map[string]Spec{"no password": noPassword, "multi-line description": multiline, "multi-line password": badPassword} {
		if err := newTask(f).Register(context.Background(), s); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if f.ran("Register-ScheduledTask") {
		t.Error("registered despite invalid input")
	}
}

func TestPSQuote(t *testing.T) {
	tests := map[string]string{
		`plain`:               `'plain'`,
		`it's`:                `'it''s'`,
		"smart \u2018x\u2019": "'smart \u2018\u2018x\u2019\u2019'",
		`; calc #`:            `'; calc #'`,
	}
	for in, want := range tests {
		if got := psQuote(in); got != want {
			t.Errorf("psQuote(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestCommandLineQuoting(t *testing.T) {
	tests := []struct {
		args []string
		want string
	}{
		{[]string{"run"}, "run"},
		{[]string{"--config", `C:\a b\c.yml`}, `--config "C:\a b\c.yml"`},
		{[]string{`C:\dir with space\`}, `"C:\dir with space\\"`},
		{[]string{`say "hi"`}, `"say \"hi\""`},
		{[]string{""}, `""`},
	}
	for _, tt := range tests {
		if got := CommandLine(tt.args); got != tt.want {
			t.Errorf("CommandLine(%q) = %s, want %s", tt.args, got, tt.want)
		}
	}
}

func TestStatus(t *testing.T) {
	ctx := context.Background()
	st, err := newTask(&fakePS{status: []string{notRegistered}}).Status(ctx)
	if err != nil || st.Registered {
		t.Fatalf("unregistered: %+v, %v", st, err)
	}

	st, err = newTask(&fakePS{status: []string{runningTask}}).Status(ctx)
	if err != nil || !st.Registered || !st.Running || st.State != "Running" || st.User != `.\sbx-runner` ||
		!st.LastRun.Equal(time.Date(2026, 12, 16, 8, 0, 0, 0, time.UTC)) || !strings.Contains(st.LastResult, "running") {
		t.Fatalf("running: %+v, %v", st, err)
	}

	st, _ = newTask(&fakePS{status: []string{readyTask}}).Status(ctx)
	if st.Running || !strings.Contains(st.LastResult, "success") {
		t.Fatalf("ready: %+v", st)
	}

	st, _ = newTask(&fakePS{status: []string{neverRanTask}}).Status(ctx)
	if !st.LastRun.IsZero() || st.LastResult != "" {
		t.Fatalf("never ran should have no last run: %+v", st)
	}

	if _, err := newTask(&fakePS{status: []string{"garbage"}}).Status(ctx); err == nil {
		t.Error("unparseable output accepted")
	}
	boom := &fakePS{status: []string{""}, failOn: "Get-ScheduledTask", failErr: fmt.Errorf("no module")}
	if _, err := newTask(boom).Status(ctx); err == nil {
		t.Error("a PowerShell failure was swallowed")
	}
}

func TestDescribeTaskResult(t *testing.T) {
	if got := describeTaskResult(0x8007052E); !strings.Contains(got, "logon failure") || !strings.Contains(got, "0x8007052E") {
		t.Errorf("got %q", got)
	}
	if got := describeTaskResult(0x12345678); got != "0x12345678" {
		t.Errorf("got %q", got)
	}
}

func TestStartAndUnregisterRunTheRightCmdlets(t *testing.T) {
	f := &fakePS{status: []string{readyTask}}
	task := newTask(f)
	if err := task.Start(context.Background()); err != nil || !f.ran("Start-ScheduledTask -TaskName 'sbx-runner'") {
		t.Errorf("Start: %v, scripts %v", err, f.scripts)
	}
	if err := task.Unregister(context.Background()); err != nil || !f.ran("Unregister-ScheduledTask -TaskName 'sbx-runner' -Confirm:$false") {
		t.Errorf("Unregister: %v, scripts %v", err, f.scripts)
	}
}

func TestStopWhenNotRunningDoesNothing(t *testing.T) {
	f := &fakePS{status: []string{readyTask}}
	task := newTask(f)
	task.Signal = func() error { t.Error("signalled a task that is not running"); return nil }
	forced, err := task.Stop(context.Background(), time.Second)
	if forced || err != nil || f.ran("Stop-ScheduledTask") {
		t.Errorf("forced %v, err %v", forced, err)
	}
}

func TestStopWaitsForAGracefulExit(t *testing.T) {
	// Running for the first check and the first poll, then ended.
	f := &fakePS{status: []string{runningTask, runningTask, readyTask}}
	signalled := false
	task := newTask(f)
	task.Signal = func() error { signalled = true; return nil }
	forced, err := task.Stop(context.Background(), 5*time.Second)
	if err != nil || forced || !signalled {
		t.Fatalf("forced %v, err %v, signalled %v", forced, err, signalled)
	}
	if f.ran("Stop-ScheduledTask") {
		t.Error("terminated a task that exited by itself")
	}
}

func TestStopTerminatesAfterTheTimeout(t *testing.T) {
	f := &fakePS{status: []string{runningTask}}
	forced, err := newTask(f).Stop(context.Background(), 20*time.Millisecond)
	if err != nil || !forced || !f.ran("Stop-ScheduledTask -TaskName 'sbx-runner'") {
		t.Fatalf("forced %v, err %v", forced, err)
	}
}

func TestStopTerminatesAtOnceWhenNoRunIsWatching(t *testing.T) {
	f := &fakePS{status: []string{runningTask}}
	task := newTask(f)
	task.Signal = func() error { return instance.ErrNotRunning }
	start := time.Now()
	forced, err := task.Stop(context.Background(), time.Minute)
	if err != nil || !forced || time.Since(start) > 5*time.Second {
		t.Fatalf("forced %v, err %v, took %v", forced, err, time.Since(start))
	}
}

func TestStopDoesNotTerminateBlindlyWhenSignallingFails(t *testing.T) {
	f := &fakePS{status: []string{runningTask}}
	task := newTask(f)
	task.Signal = func() error { return errors.New("access denied") }
	if _, err := task.Stop(context.Background(), time.Second); err == nil || f.ran("Stop-ScheduledTask") {
		t.Fatalf("err = %v; ran Stop-ScheduledTask = %v", err, f.ran("Stop-ScheduledTask"))
	}
}

func TestStopOfAnUnregisteredTaskIsAnError(t *testing.T) {
	if _, err := newTask(&fakePS{status: []string{notRegistered}}).Stop(context.Background(), time.Second); err == nil {
		t.Fatal("no error")
	}
}
