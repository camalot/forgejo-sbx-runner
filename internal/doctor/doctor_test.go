package doctor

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
	"github.com/camalot/forgejo-sbx-runner/internal/credential"
	"github.com/camalot/forgejo-sbx-runner/internal/sandbox"
)

func TestRunAllRunsEveryCheckAndReportsFailures(t *testing.T) {
	ran := 0
	mk := func(st Status) Check {
		return Check{Name: st.String(), Run: func(context.Context) (Status, string) { ran++; return st, "d" }}
	}
	results := RunAll(context.Background(), []Check{mk(OK), mk(Fail), mk(Warn)})
	if ran != 3 || len(results) != 3 {
		t.Fatalf("ran %d, results %d; a failure must not skip later checks", ran, len(results))
	}
	if !Failed(results) {
		t.Error("Failed = false with a Fail result")
	}
	if Failed(results[:1]) || Failed([]Result{{Status: Warn}}) {
		t.Error("OK and Warn must not count as failure")
	}
}

func TestRunAllStopsWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	results := RunAll(ctx, []Check{{Name: "x", Run: func(context.Context) (Status, string) { t.Error("ran"); return OK, "" }}})
	if len(results) != 1 || results[0].Status != Fail {
		t.Fatalf("results = %+v", results)
	}
}

func TestPrintSummarizes(t *testing.T) {
	var b strings.Builder
	Print(&b, []Result{{"a", OK, "fine"}, {"b", Warn, "hmm"}, {"c", Fail, "bad"}})
	out := b.String()
	for _, want := range []string{"[OK  ] a: fine", "[WARN] b: hmm", "[FAIL] c: bad", "3 checks, 1 warnings, 1 failures."} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestJudgeWindows(t *testing.T) {
	tests := []struct {
		info osInfo
		want Status
	}{
		{osInfo{"Professional", "26100"}, OK},
		{osInfo{"Enterprise", "26200"}, OK},
		{osInfo{"EducationN", "26100"}, OK},
		{osInfo{"ProfessionalWorkstation", "26100"}, OK},
		{osInfo{"Core", "26100"}, Fail},           // Home
		{osInfo{"ServerStandard", "26100"}, Fail}, // Server
		{osInfo{"Professional", "22631"}, Fail},   // 23H2: no wsb.exe
		{osInfo{"Professional", "abc"}, Warn},
	}
	for _, tt := range tests {
		if got, detail := judgeWindows(tt.info); got != tt.want {
			t.Errorf("%+v = %v (%s), want %v", tt.info, got, detail, tt.want)
		}
	}
}

// psScript maps a substring of the script to canned output.
func psScript(answers map[string]string) func(context.Context, string) (string, error) {
	return func(_ context.Context, script string) (string, error) {
		for k, v := range answers {
			if strings.Contains(script, k) {
				if v == "ERR" {
					return "", errors.New("access denied")
				}
				return v, nil
			}
		}
		return "", fmt.Errorf("unexpected script %q", script)
	}
}

func TestCheckWindowsParsesPowerShellOutput(t *testing.T) {
	e := Env{PowerShell: psScript(map[string]string{"CurrentVersion": `{"EditionID":"Professional","CurrentBuildNumber":"26100"}`})}
	if st, d := e.checkWindows(context.Background()); st != OK {
		t.Errorf("%v %s", st, d)
	}
	e.PowerShell = psScript(map[string]string{"CurrentVersion": "not json"})
	if st, _ := e.checkWindows(context.Background()); st != Warn {
		t.Errorf("unparseable output = %v, want Warn", st)
	}
	e.PowerShell = psScript(map[string]string{"CurrentVersion": "ERR"})
	if st, _ := e.checkWindows(context.Background()); st != Warn {
		t.Errorf("powershell failure = %v, want Warn", st)
	}
}

func TestCheckVirtualization(t *testing.T) {
	for out, want := range map[string]Status{
		"False True":  OK,
		"True False":  OK, // hypervisor hides the firmware flag
		"False False": Fail,
		"garbage":     Warn,
		"ERR":         Warn,
	} {
		e := Env{PowerShell: psScript(map[string]string{"HypervisorPresent": out})}
		if got, d := e.checkVirtualization(context.Background()); got != want {
			t.Errorf("%q = %v (%s), want %v", out, got, d, want)
		}
	}
}

func TestCheckFeature(t *testing.T) {
	for out, want := range map[string]Status{"Enabled": OK, "Disabled": Fail, "ERR": Warn} {
		e := Env{PowerShell: psScript(map[string]string{"Containers-DisposableClientVM": out})}
		if got, d := e.checkFeature(context.Background()); got != want {
			t.Errorf("%q = %v (%s), want %v", out, got, d, want)
		}
	}
}

type fakeLister struct {
	ids []string
	err error
}

func (f fakeLister) List(context.Context) ([]sandbox.Handle, error) {
	var hs []sandbox.Handle
	for _, id := range f.ids {
		hs = append(hs, sandbox.Handle{ID: id})
	}
	return hs, f.err
}

func TestCheckWSB(t *testing.T) {
	found := func(string) (string, error) { return `C:\wsb.exe`, nil }
	missing := func(string) (string, error) { return "", errors.New("not found") }
	tests := []struct {
		name string
		env  Env
		want Status
	}{
		{"clean", Env{LookPath: found, Sandbox: fakeLister{}}, OK},
		{"sandbox running", Env{LookPath: found, Sandbox: fakeLister{ids: []string{"abc"}}}, Warn},
		{"wsb missing", Env{LookPath: missing, Sandbox: fakeLister{}}, Fail},
		{"wsb broken", Env{LookPath: found, Sandbox: fakeLister{err: errors.New("boom")}}, Fail},
		{"skipped", Env{}, Warn},
	}
	for _, tt := range tests {
		if got, d := tt.env.checkWSB(context.Background()); got != tt.want {
			t.Errorf("%s = %v (%s), want %v", tt.name, got, d, tt.want)
		}
	}
}

func TestCheckToken(t *testing.T) {
	tests := []struct {
		name string
		load func() (string, error)
		want Status
	}{
		{"stored", func() (string, error) { return "tok", nil }, OK},
		{"missing", func() (string, error) { return "", fmt.Errorf("x: %w", credential.ErrNotFound) }, Fail},
		{"unreadable", func() (string, error) { return "", errors.New("decrypt failed") }, Fail},
	}
	for _, tt := range tests {
		e := Env{Token: tt.load}
		st, detail := e.checkToken(context.Background())
		if st != tt.want {
			t.Errorf("%s = %v (%s), want %v", tt.name, st, detail, tt.want)
		}
	}
}

type fakeForgejo struct {
	versionErr, accessErr error
}

func (f fakeForgejo) CheckVersion(context.Context) (string, error) { return "17.0.3", f.versionErr }
func (f fakeForgejo) VerifyAccess(context.Context) error           { return f.accessErr }

func forgejoEnv(f fakeForgejo) Env {
	cfg := config.Defaults()
	cfg.Forgejo.Instance = "https://forgejo.example"
	cfg.Forgejo.Scope = config.ScopeInstance
	return Env{
		Config:  cfg,
		Token:   func() (string, error) { return "tok", nil },
		Forgejo: func(string) (ForgejoChecker, error) { return f, nil },
	}
}

func TestCheckForgejo(t *testing.T) {
	tests := []struct {
		name string
		f    fakeForgejo
		want Status
	}{
		{"healthy", fakeForgejo{}, OK},
		{"too old or unreachable", fakeForgejo{versionErr: errors.New("version 14 is too old")}, Fail},
		{"token cannot manage runners", fakeForgejo{accessErr: errors.New("403")}, Fail},
	}
	for _, tt := range tests {
		e := forgejoEnv(tt.f)
		if got, d := e.checkForgejo(context.Background()); got != tt.want {
			t.Errorf("%s = %v (%s), want %v", tt.name, got, d, tt.want)
		}
	}

	e := forgejoEnv(fakeForgejo{})
	e.Config.Forgejo.Instance = ""
	if got, _ := e.checkForgejo(context.Background()); got != Fail {
		t.Errorf("missing instance = %v, want Fail", got)
	}
	e = forgejoEnv(fakeForgejo{})
	e.Token = func() (string, error) { return "", credential.ErrNotFound }
	if got, _ := e.checkForgejo(context.Background()); got != Fail {
		t.Errorf("no token = %v, want Fail", got)
	}
}

const toolsYAML = `tools:
  - name: git
    version: "2.50.0"
    source: https://example.com/git.zip
    sha256: 0000000000000000000000000000000000000000000000000000000000000000
    kind: zip
    path_add: [cmd]
`

func TestCheckTools(t *testing.T) {
	data := t.TempDir()
	cfg := config.Defaults()
	cfg.DataDir = data
	e := Env{Config: cfg}

	if got, _ := e.checkTools(context.Background()); got != Fail {
		t.Errorf("no manifest = %v, want Fail", got)
	}

	if err := os.WriteFile(filepath.Join(data, "tools.yml"), []byte(toolsYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, d := e.checkTools(context.Background()); got != Fail || !strings.Contains(d, "tools sync") {
		t.Errorf("uncached = %v (%s), want Fail pointing at tools sync", got, d)
	}

	cached := filepath.Join(cfg.ToolCacheDir(), "git", "2.50.0", "git.zip")
	if err := os.MkdirAll(filepath.Dir(cached), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cached, []byte("zip"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, d := e.checkTools(context.Background()); got != OK {
		t.Errorf("cached = %v (%s), want OK", got, d)
	}

	e.Config.Tools.Profiles = []string{"nonexistent"}
	if got, _ := e.checkTools(context.Background()); got != Fail {
		t.Errorf("empty profile = %v, want Fail", got)
	}
}

func TestCheckDisk(t *testing.T) {
	cfg := config.Defaults()
	cfg.DataDir = filepath.Join(t.TempDir(), "not", "created", "yet")
	for _, tt := range []struct {
		out  string
		want Status
	}{
		{fmt.Sprint(uint64(100) << 30), OK},
		{fmt.Sprint(uint64(10) << 30), Warn},
		{fmt.Sprint(uint64(1) << 30), Fail},
		{"junk", Warn},
	} {
		e := Env{Config: cfg, PowerShell: psScript(map[string]string{"AvailableFreeSpace": tt.out})}
		if got, d := e.checkDisk(context.Background()); got != tt.want {
			t.Errorf("%s = %v (%s), want %v", tt.out, got, d, tt.want)
		}
	}
}

type smokeDriver struct {
	startErr, stopErr error
	stopped           bool
}

func (d *smokeDriver) Preflight(context.Context) error { return nil }
func (d *smokeDriver) Start(context.Context, sandbox.Spec) (sandbox.Handle, error) {
	return sandbox.Handle{ID: "s"}, d.startErr
}
func (d *smokeDriver) Exec(context.Context, sandbox.Handle, sandbox.Command) (int, error) {
	return 0, nil
}
func (d *smokeDriver) Stop(context.Context, sandbox.Handle) error { d.stopped = true; return d.stopErr }

func TestSmoke(t *testing.T) {
	run := func(d *smokeDriver) (Status, string) {
		return Smoke(d, time.Second).Run(context.Background())
	}

	d := &smokeDriver{}
	if st, detail := run(d); st != OK || !d.stopped {
		t.Errorf("success = %v (%s), stopped=%v", st, detail, d.stopped)
	}

	d = &smokeDriver{startErr: errors.New("exit 1: sandbox_setup_incomplete")}
	if st, detail := run(d); st != Fail || !d.stopped || !strings.Contains(detail, "first-run") {
		t.Errorf("setup incomplete = %v (%s), stopped=%v: must stop and explain", st, detail, d.stopped)
	}

	d = &smokeDriver{stopErr: errors.New("stuck")}
	if st, _ := run(d); st != Fail {
		t.Errorf("stop failure = %v, want Fail", st)
	}
}

func TestChecksIncludesEveryCheckInOrder(t *testing.T) {
	var names []string
	for _, c := range Checks(Env{}) {
		names = append(names, c.Name)
	}
	want := "windows,virtualization,sandbox-feature,wsb,api-token,forgejo,tools,xget,winget,disk"
	if strings.Join(names, ",") != want {
		t.Errorf("checks = %v", names)
	}
}
