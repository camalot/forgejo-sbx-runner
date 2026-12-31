package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/camalot/forgejo-sbx-runner/internal/config"
	"github.com/camalot/forgejo-sbx-runner/internal/doctor"
	"github.com/camalot/forgejo-sbx-runner/internal/launcher"
)

// fakeLauncher records what the commands ask of it.
type fakeLauncher struct {
	kind  string
	st    launcher.Status
	calls []string

	spec        launcher.Spec
	registerErr error
	startErr    error
	stopForced  bool
	stopErr     error
	stopTimeout time.Duration
}

func (f *fakeLauncher) Kind() string { return f.kind }
func (f *fakeLauncher) Register(_ context.Context, s launcher.Spec) error {
	f.calls = append(f.calls, "register")
	f.spec = s
	if f.registerErr != nil {
		return f.registerErr
	}
	f.st = launcher.Status{Registered: true, State: "Ready", User: s.User}
	return nil
}
func (f *fakeLauncher) Unregister(context.Context) error {
	f.calls = append(f.calls, "unregister")
	f.st = launcher.Status{}
	return nil
}
func (f *fakeLauncher) Start(context.Context) error {
	f.calls = append(f.calls, "start")
	return f.startErr
}
func (f *fakeLauncher) Stop(_ context.Context, timeout time.Duration) (bool, error) {
	f.calls = append(f.calls, "stop")
	f.stopTimeout = timeout
	if f.stopErr != nil {
		return false, f.stopErr
	}
	f.st.Running, f.st.State = false, "Ready"
	return f.stopForced, nil
}
func (f *fakeLauncher) Status(context.Context) (launcher.Status, error) { return f.st, nil }

func (f *fakeLauncher) did(call string) bool {
	for _, c := range f.calls {
		if c == call {
			return true
		}
	}
	return false
}

type launchEnv struct {
	a       *app
	task    *fakeLauncher
	cfg     string
	data    string
	forgejo *fakeForgejo
}

const (
	runnerSID = "S-1-5-21-1-2-3-1001"
	adminSID  = "S-1-5-21-1-2-3-500"
)

// newLaunchEnv is an elevated admin on a host that passes every host check, with
// an account `.\sbx-runner` that exists.
func newLaunchEnv(t *testing.T) *launchEnv {
	t.Helper()
	f := newFakeForgejo(t)
	cfg, data := writeConfig(t, f.URL)
	if err := mkdir(data); err != nil {
		t.Fatal(err)
	}
	e := &launchEnv{task: &fakeLauncher{kind: "Scheduled Task"}, cfg: cfg, data: data, forgejo: f}
	a := testApp(&fakeDriver{})
	a.newTask = func() launcher.Launcher { return e.task }
	a.currentUser = func() (string, error) { return `.\sbx-runner`, nil }
	a.isElevated = func() bool { return true }
	a.executable = func() (string, error) { return `C:\Program Files\sbx-runner\sbx-runner.exe`, nil }
	a.accountSID = func(account string) (string, error) {
		if account == `.\sbx-runner` {
			return runnerSID, nil
		}
		return "", fmt.Errorf("no account %q on this host", account)
	}
	a.currentSID = func() (string, error) { return adminSID, nil }
	a.lookPath = func(name string) (string, error) { return `C:\Windows\System32\` + name, nil }
	a.describeACL = func(string) (string, error) { return `data HOST\sbx-runner:(OI)(CI)(M)`, nil }
	a.powerShell = func(_ context.Context, script string) (string, error) {
		switch {
		case strings.Contains(script, "CurrentVersion"):
			return `{"EditionID":"Professional","CurrentBuildNumber":"26100"}`, nil
		case strings.Contains(script, "HypervisorPresent"):
			return "True True", nil
		case strings.Contains(script, "Containers-DisposableClientVM"):
			return "Enabled", nil
		case strings.Contains(script, "AvailableFreeSpace"):
			return fmt.Sprint(uint64(100) << 30), nil
		case strings.Contains(script, "Get-LocalGroupMember"):
			return adminSID, nil
		}
		return "", fmt.Errorf("unexpected script %q", script)
	}
	e.a = a
	return e
}

func (e *launchEnv) run(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	cmd := newRootCommandFor(e.a)
	var out strings.Builder
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetArgs(append([]string{"--config", e.cfg}, args...))
	err := cmd.ExecuteContext(context.Background())
	return out.String(), err
}

func TestScheduleRegisterRegistersTheTask(t *testing.T) {
	e := newLaunchEnv(t)
	out, err := e.run(t, "", "schedule", "register", "--user", `.\sbx-runner`)
	if err != nil {
		t.Fatalf("register: %v\n%s", err, out)
	}
	s := e.task.spec
	if s.User != `.\sbx-runner` || s.Exe != `C:\Program Files\sbx-runner\sbx-runner.exe` {
		t.Errorf("spec = %+v", s)
	}
	absCfg, _ := filepath.Abs(e.cfg)
	wantArgs := []string{"--config", absCfg, "run", "--log-file", filepath.Join(e.data, "logs", "sbx-runner.log")}
	if strings.Join(s.Args, "|") != strings.Join(wantArgs, "|") {
		t.Errorf("args = %q, want %q", s.Args, wantArgs)
	}
	if s.WorkDir != e.data {
		t.Errorf("work dir = %q", s.WorkDir)
	}
	for _, want := range []string{"Registered the Scheduled Task", "only while", "logged on", "schedule start"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

func TestScheduleRegisterDefaultsToTheCurrentAccount(t *testing.T) {
	e := newLaunchEnv(t)
	e.a.currentUser = func() (string, error) { return `HOST\me`, nil }
	e.a.accountSID = func(string) (string, error) { return adminSID, nil }
	out, err := e.run(t, "", "schedule", "register")
	// Running as the target account runs the full doctor checks, which fail on
	// this fake host for want of a token; the account is what is being tested.
	if !strings.Contains(out, `HOST\me exists`) {
		t.Fatalf("err = %v\n%s", err, out)
	}

	e.a.currentUser = func() (string, error) { return "", errors.New("no user") }
	if _, err := e.run(t, "", "schedule", "register"); err == nil || !strings.Contains(err.Error(), "--user") {
		t.Fatalf("err = %v", err)
	}
}

func TestScheduleRegisterPassesTheLogLevel(t *testing.T) {
	e := newLaunchEnv(t)
	if out, err := e.run(t, "", "--log-level", "debug", "schedule", "register", "--user", `.\sbx-runner`); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(strings.Join(e.task.spec.Args, " "), "--log-level debug") {
		t.Errorf("spec = %+v", e.task.spec)
	}
}

func TestThereIsNoServiceCommandOrPasswordOption(t *testing.T) {
	e := newLaunchEnv(t)
	for _, args := range [][]string{
		{"service", "status"},
		{"schedule", "register", "--password-stdin"},
		{"schedule", "register", "--highest-privileges"},
	} {
		if _, err := e.run(t, "", args...); err == nil {
			t.Errorf("%v was accepted", args)
		}
	}
	if e.task.did("register") {
		t.Error("registered")
	}
}

func TestRegisterNeedsElevation(t *testing.T) {
	e := newLaunchEnv(t)
	e.a.isElevated = func() bool { return false }
	if _, err := e.run(t, "", "schedule", "register", "--user", `.\sbx-runner`); !errors.Is(err, errNotElevated) {
		t.Fatalf("err = %v", err)
	}
	if e.task.did("register") {
		t.Error("registered")
	}
}

func TestRegisterRefusesWhenTheTaskIsAlreadyRegistered(t *testing.T) {
	e := newLaunchEnv(t)
	e.task.st = launcher.Status{Registered: true}
	if _, err := e.run(t, "", "schedule", "register", "--user", `.\sbx-runner`); err == nil || !strings.Contains(err.Error(), "already registered") {
		t.Fatalf("err = %v", err)
	}
	if e.task.did("register") {
		t.Error("registered over an existing task")
	}
}

func TestRegisterChecksEverythingAndRegistersNothingOnAFailure(t *testing.T) {
	e := newLaunchEnv(t)
	e.a.lookPath = func(string) (string, error) { return "", errors.New("not found") } // wsb missing
	out, err := e.run(t, "", "schedule", "register", "--user", `.\nobody`)
	if err == nil || !strings.Contains(err.Error(), "nothing was registered") {
		t.Fatalf("err = %v\n%s", err, out)
	}
	// One list, not one error at a time.
	for _, want := range []string{"[FAIL] wsb-installed", "[FAIL] account"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if e.task.did("register") {
		t.Error("registered")
	}
}

func TestRegisterDoesNotRunWSBBecauseItFailsWhenElevated(t *testing.T) {
	e := newLaunchEnv(t)
	// What an elevated prompt returned for `wsb list` on the dev host.
	e.a.newDriver = func(cfgArg config.Config) sandboxDriver {
		return &fakeDriver{listErr: errors.New(`wsb list failed (exit 2148734208): Status(StatusCode="Cancelled")`)}
	}
	out, err := e.run(t, "", "schedule", "register", "--user", `.\sbx-runner`)
	if err != nil || !e.task.did("register") {
		t.Fatalf("register: %v\n%s", err, out)
	}
	if strings.Contains(out, "[FAIL]") || !strings.Contains(out, "wsb-installed") || !strings.Contains(out, "doctor --smoke") {
		t.Errorf("output:\n%s", out)
	}
}

func TestDoctorHintsAtElevationWhenWSBIsCancelled(t *testing.T) {
	f := newFakeForgejo(t)
	cfg, data := writeConfig(t, f.URL)
	readyHost(t, data, "good-token")
	a := testApp(&fakeDriver{listErr: errors.New(`Status(StatusCode="Cancelled")`)})
	a.lookPath = func(n string) (string, error) { return `C:\x\` + n, nil }
	out, _ := execute(t, context.Background(), a, "--config", cfg, "doctor")
	if !strings.Contains(out, "[FAIL] wsb") || !strings.Contains(out, "elevated") {
		t.Errorf("output:\n%s", out)
	}
}

func TestRegisterChecksTheTokenOnlyAsTheAccountThatOwnsIt(t *testing.T) {
	e := newLaunchEnv(t)
	out, err := e.run(t, "", "schedule", "register", "--user", `.\sbx-runner`)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if strings.Contains(out, "[FAIL]") || !strings.Contains(out, "[WARN] api-token-file") || !strings.Contains(out, "[WARN] tool-cache-files") ||
		!strings.Contains(out, "Not checked from this account") || !strings.Contains(out, "doctor") {
		t.Errorf("an administrator cannot read the account's token, so it is only looked at, with warnings and no failure:\n%s", out)
	}

	// As the account itself, the full doctor checks run. The host has no token stored, so they fail.
	e2 := newLaunchEnv(t)
	e2.a.currentSID = func() (string, error) { return runnerSID, nil }
	out, err = e2.run(t, "", "schedule", "register", "--user", `.\sbx-runner`)
	if err == nil || !strings.Contains(out, "[FAIL] api-token") || strings.Contains(out, "Not checked from this account") {
		t.Fatalf("err = %v\n%s", err, out)
	}
	if e2.task.did("register") {
		t.Error("registered although the token is missing")
	}
}

func TestRegisterNeedsAConfigFile(t *testing.T) {
	a := &app{}
	if _, err := a.launchSpec(`.\sbx-runner`); err == nil || !strings.Contains(err.Error(), "config") {
		t.Fatalf("err = %v", err)
	}
}

func TestStart(t *testing.T) {
	e := newLaunchEnv(t)
	e.task.st = launcher.Status{Registered: true, State: "Ready", User: `.\sbx-runner`}
	out, err := e.run(t, "", "schedule", "start")
	if err != nil || !e.task.did("start") || !strings.Contains(out, "Started the Scheduled Task") {
		t.Fatalf("start: %v\n%s", err, out)
	}

	// It runs the readiness gate with the registered account.
	if !strings.Contains(out, "[OK  ] account") {
		t.Errorf("no readiness checks ran:\n%s", out)
	}
}

func TestStartRefusesWhenTheHostIsNotReady(t *testing.T) {
	e := newLaunchEnv(t)
	e.task.st = launcher.Status{Registered: true, State: "Ready", User: `.\gone`}
	_, err := e.run(t, "", "schedule", "start")
	if err == nil || !strings.Contains(err.Error(), "nothing was started") || e.task.did("start") {
		t.Fatalf("err = %v, started = %v", err, e.task.did("start"))
	}
}

func TestAPasswordTaskFromAnEarlierVersionIsReported(t *testing.T) {
	e := newLaunchEnv(t)
	e.task.st = launcher.Status{Registered: true, State: "Ready", User: `.\sbx-runner`, LogonType: "Password"}
	_, err := e.run(t, "", "schedule", "start")
	if err == nil || !strings.Contains(err.Error(), "schedule unregister") || e.task.did("start") {
		t.Fatalf("err = %v, calls %v", err, e.task.calls)
	}
	out, err := e.run(t, "", "schedule", "status")
	if err != nil || !strings.Contains(out, "Warning:") || !strings.Contains(out, "Password") {
		t.Fatalf("%v\n%s", err, out)
	}

	e.task.st.LogonType = launcher.LogonInteractive
	out, err = e.run(t, "", "schedule", "status")
	if err != nil || strings.Contains(out, "Warning:") {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestStartWhenNotRegisteredOrAlreadyRunning(t *testing.T) {
	e := newLaunchEnv(t)
	if _, err := e.run(t, "", "schedule", "start"); err == nil || !strings.Contains(err.Error(), "not registered") {
		t.Fatalf("err = %v", err)
	}
	e.task.st = launcher.Status{Registered: true, Running: true, State: "Running", User: `.\sbx-runner`}
	out, err := e.run(t, "", "schedule", "start")
	if err != nil || e.task.did("start") || !strings.Contains(out, "already running") {
		t.Fatalf("err = %v, calls %v\n%s", err, e.task.calls, out)
	}
}

func TestStop(t *testing.T) {
	e := newLaunchEnv(t)
	e.task.st = launcher.Status{Registered: true, Running: true, State: "Running"}
	out, err := e.run(t, "", "schedule", "stop", "--timeout", "90s")
	if err != nil || !e.task.did("stop") || e.task.stopTimeout != 90*time.Second || !strings.Contains(out, "Stopped the Scheduled Task") {
		t.Fatalf("stop: %v, timeout %v\n%s", err, e.task.stopTimeout, out)
	}

	e.task.st = launcher.Status{Registered: true, Running: true}
	e.task.stopForced = true
	out, _ = e.run(t, "", "schedule", "stop")
	if !strings.Contains(out, "terminated") || !strings.Contains(out, "cleanup") {
		t.Errorf("a forced stop should say so:\n%s", out)
	}
	if e.task.stopTimeout != 4*time.Minute {
		t.Errorf("default timeout = %v", e.task.stopTimeout)
	}
}

func TestStopWhenNotRunningOrNotRegistered(t *testing.T) {
	e := newLaunchEnv(t)
	if _, err := e.run(t, "", "schedule", "stop"); err == nil {
		t.Error("stopping an unregistered task succeeded")
	}
	e.task.st = launcher.Status{Registered: true, State: "Ready"}
	out, err := e.run(t, "", "schedule", "stop")
	if err != nil || e.task.did("stop") || !strings.Contains(out, "not running") {
		t.Fatalf("err = %v\n%s", err, out)
	}
}

func TestUnregisterStopsFirstThenRemoves(t *testing.T) {
	e := newLaunchEnv(t)
	e.task.st = launcher.Status{Registered: true, Running: true}
	out, err := e.run(t, "", "schedule", "unregister")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if strings.Join(e.task.calls, ",") != "stop,unregister" {
		t.Errorf("calls = %v", e.task.calls)
	}
}

func TestUnregisterDoesNotRemoveWhenTheStopFails(t *testing.T) {
	e := newLaunchEnv(t)
	e.task.st = launcher.Status{Registered: true, Running: true}
	e.task.stopErr = errors.New("still tearing down")
	_, err := e.run(t, "", "schedule", "unregister")
	if err == nil || e.task.did("unregister") {
		t.Fatalf("err = %v, calls %v", err, e.task.calls)
	}
}

func TestUnregisterNotRegistered(t *testing.T) {
	e := newLaunchEnv(t)
	if _, err := e.run(t, "", "schedule", "unregister"); err == nil {
		t.Fatal("no error")
	}
}

func TestStatus(t *testing.T) {
	e := newLaunchEnv(t)
	e.a.isElevated = func() bool { return false } // status needs no elevation

	out, err := e.run(t, "", "schedule", "status")
	if err != nil || !strings.Contains(out, "not registered") {
		t.Fatalf("%v\n%s", err, out)
	}

	e.task.st = launcher.Status{Registered: true, State: "Ready", User: `HOST\sbx-runner`,
		LastRun: time.Now().Add(-time.Hour), LastResult: "success (exit code 0) (0x00000000)"}
	out, err = e.run(t, "", "schedule", "status")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"is registered", "Ready", `HOST\sbx-runner`, "Last start:", "1h0m0s ago", "Last result:", "success"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

func TestEveryScheduleVerbExists(t *testing.T) {
	root := newRootCommandFor(testApp(&fakeDriver{}))
	for _, verb := range []string{"register", "unregister", "start", "stop", "status"} {
		if c, _, err := root.Find([]string{"schedule", verb}); err != nil || c.Name() != verb {
			t.Errorf("schedule %s: %v", verb, err)
		}
	}
}

func mkdir(p string) error { return os.MkdirAll(p, 0o750) }

func TestGrantServiceUser(t *testing.T) {
	const adminSID, runnerSID = "S-1-5-21-1-2-3-1001", "S-1-5-21-1-2-3-1002"
	a := &app{
		accountSID: func(account string) (string, error) {
			switch account {
			case `.\sbx-runner`:
				return runnerSID, nil
			case `.\admin`:
				return adminSID, nil
			}
			return "", errors.New("no such account")
		},
		currentSID: func() (string, error) { return adminSID, nil },
	}
	if err := a.grantServiceUser(""); err != nil || len(a.serviceGrants) != 0 {
		t.Errorf("no --user: grants = %v, err = %v; want none", a.serviceGrants, err)
	}
	if err := a.grantServiceUser(`.\admin`); err != nil || len(a.serviceGrants) != 0 {
		t.Errorf("--user is the current account: grants = %v, err = %v; want none", a.serviceGrants, err)
	}
	if err := a.grantServiceUser(`.\sbx-runner`); err != nil || len(a.serviceGrants) != 1 || a.serviceGrants[0].SID != runnerSID {
		t.Errorf("other account: grants = %v, err = %v; want one for %s", a.serviceGrants, err, runnerSID)
	}
	if err := a.grantServiceUser(`.\nobody`); err == nil {
		t.Error("an unknown account must be an error")
	}
}

func TestDoctorNoticeWithoutUser(t *testing.T) {
	a := &app{}
	_, notice := a.doctorChecks(doctor.Env{}, "")
	for _, want := range []string{"--user", "reconfigure", "register --user", "tools sync --user"} {
		if !strings.Contains(notice, want) {
			t.Errorf("notice %q should mention %q", notice, want)
		}
	}
	a = &app{
		accountSID: func(string) (string, error) { return "S-1-5-21-1-2-3-1002", nil },
		currentSID: func() (string, error) { return "S-1-5-21-1-2-3-1001", nil },
	}
	if _, notice := a.doctorChecks(doctor.Env{}, `.\sbx-runner`); !strings.Contains(notice, "belong to") {
		t.Errorf("a different --user should say what was not checked: %q", notice)
	}
	a.currentSID = func() (string, error) { return "S-1-5-21-1-2-3-1002", nil }
	if _, notice := a.doctorChecks(doctor.Env{}, `.\sbx-runner`); notice != "" {
		t.Errorf("--user is the current account: notice = %q, want none", notice)
	}
}
