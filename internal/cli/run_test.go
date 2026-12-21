package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/camalot/forgejo-sbx-runner/internal/config"
	"github.com/camalot/forgejo-sbx-runner/internal/credential"
	"github.com/camalot/forgejo-sbx-runner/internal/forgejo"
	"github.com/camalot/forgejo-sbx-runner/internal/provision"
	"github.com/camalot/forgejo-sbx-runner/internal/sandbox"
)

// fakeDriver is a sandbox backend that records calls. onExec runs in Exec.
type fakeDriver struct {
	mu       sync.Mutex
	running  []sandbox.Handle // sandboxes List reports
	calls    []string
	onExec   func()
	startErr error // Start fails with this when set
	listErr  error // List fails with this when set
}

func (d *fakeDriver) record(s string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, s)
}

func (d *fakeDriver) Preflight(context.Context) error {
	d.record("preflight")
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.running) > 0 {
		return sandbox.ErrBusy
	}
	return nil
}

func (d *fakeDriver) Start(context.Context, sandbox.Spec) (sandbox.Handle, error) {
	d.record("start")
	if d.startErr != nil {
		return sandbox.Handle{}, d.startErr
	}
	return sandbox.Handle{ID: "new"}, nil
}

func (d *fakeDriver) Exec(context.Context, sandbox.Handle, sandbox.Command) (int, error) {
	d.record("exec")
	if d.onExec != nil {
		d.onExec()
	}
	return 0, nil
}

func (d *fakeDriver) Stop(_ context.Context, h sandbox.Handle) error {
	d.record("stop " + h.ID)
	d.mu.Lock()
	defer d.mu.Unlock()
	kept := d.running[:0]
	for _, r := range d.running {
		if r.ID != h.ID {
			kept = append(kept, r)
		}
	}
	d.running = kept
	return nil
}

func (d *fakeDriver) List(context.Context) ([]sandbox.Handle, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.listErr != nil {
		return nil, d.listErr
	}
	return append([]sandbox.Handle(nil), d.running...), nil
}

func (d *fakeDriver) has(call string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, c := range d.calls {
		if c == call {
			return true
		}
	}
	return false
}

// fakeProvisioner stands in for the run-directory manager.
type fakeProvisioner struct{}

func (fakeProvisioner) Prepare(context.Context, forgejo.Runner) (provision.Run, error) {
	return provision.Run{ID: "r", Dir: "unused", ConfigXML: "<Configuration/>"}, nil
}
func (fakeProvisioner) JobPickedUp(context.Context, provision.Run) (bool, error) { return true, nil }
func (fakeProvisioner) Finish(context.Context, provision.Run) (provision.Report, error) {
	return provision.Report{}, nil
}

func testApp(d *fakeDriver) *app {
	return &app{
		newSource:      func() provision.Updater { return fakeSource{content: map[string]string{"t": "a"}} },
		newDriver:      func(config.Config) sandboxDriver { return d },
		newProvisioner: func(config.Config) (provision.Provisioner, error) { return fakeProvisioner{}, nil },
		// Real named kernel objects would make the tests depend on whether a real
		// runner is active on the machine running them.
		lockRun: func() (func(), bool, error) { return func() {}, true, nil },
		watchStop: func(ctx context.Context) (context.Context, context.CancelFunc, error) {
			c, cancel := context.WithCancel(ctx)
			return c, cancel, nil
		},
		inService: func() bool { return false },
	}
}

func storeToken(t *testing.T, dataDir, token string) {
	t.Helper()
	if err := credential.NewStore(filepath.Join(dataDir, "credentials")).Save(credential.ForgejoToken, []byte(token)); err != nil {
		t.Fatal(err)
	}
}

// execute runs the CLI with the app's fakes and returns combined output.
func execute(t *testing.T, ctx context.Context, a *app, args ...string) (string, error) {
	t.Helper()
	cmd := newRootCommandFor(a)
	var out strings.Builder
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(ctx)
	return out.String(), err
}

func TestRunRunsACycleThenStopsOnCancel(t *testing.T) {
	f := newFakeForgejo(t)
	cfg, data := writeConfig(t, f.URL)
	readyHost(t, data, "good-token")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := &fakeDriver{onExec: cancel} // stop after the first job
	out, err := execute(t, ctx, testApp(d), "--config", cfg, "run")
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}

	for _, call := range []string{"preflight", "start", "exec", "stop new"} {
		if !d.has(call) {
			t.Errorf("driver never saw %q; calls = %v", call, d.calls)
		}
	}
	if !strings.Contains(strings.Join(f.requests, ","), "DELETE /api/v1/admin/actions/runners/5") {
		t.Errorf("the ephemeral runner was not deleted: %v", f.requests)
	}
	for _, want := range []string{"starting", "cycle finished", "stopped"} {
		if !strings.Contains(out, want) {
			t.Errorf("log missing %q:\n%s", want, out)
		}
	}
	for _, secret := range []string{"good-token", "runner-token"} {
		if strings.Contains(out, secret) {
			t.Errorf("log leaks %q", secret)
		}
	}
}

func TestRunCleansUpLeftoversAtStartup(t *testing.T) {
	f := newFakeForgejo(t)
	cfg, data := writeConfig(t, f.URL)
	readyHost(t, data, "good-token")
	if err := os.MkdirAll(filepath.Join(data, "runs", "stale", "in"), 0o750); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := &fakeDriver{running: []sandbox.Handle{{ID: "orphan"}}, onExec: cancel}
	out, err := execute(t, ctx, testApp(d), "--config", cfg, "run")
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	if !d.has("stop orphan") {
		t.Error("the orphaned sandbox was not stopped")
	}
	if _, err := os.Stat(filepath.Join(data, "runs", "stale")); !os.IsNotExist(err) {
		t.Error("the stale run directory was not removed")
	}
}

func TestRunNoCleanupRefusesWhenASandboxIsRunning(t *testing.T) {
	f := newFakeForgejo(t)
	cfg, data := writeConfig(t, f.URL)
	readyHost(t, data, "good-token")

	d := &fakeDriver{running: []sandbox.Handle{{ID: "orphan"}}}
	_, err := execute(t, context.Background(), testApp(d), "--config", cfg, "run", "--no-cleanup")
	if !errors.Is(err, sandbox.ErrBusy) {
		t.Fatalf("err = %v, want ErrBusy", err)
	}
	if d.has("stop orphan") {
		t.Error("--no-cleanup must not stop sandboxes")
	}
}

func TestRunNeedsAStoredToken(t *testing.T) {
	f := newFakeForgejo(t)
	cfg, _ := writeConfig(t, f.URL)
	_, err := execute(t, context.Background(), testApp(&fakeDriver{}), "--config", cfg, "run")
	if !errors.Is(err, credential.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestRunNeedsForgejoConfig(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "sbx-runner.yml")
	_ = os.WriteFile(cfg, []byte(fmt.Sprintf("data_dir: '%s'\n", dir)), 0o600)
	_, err := execute(t, context.Background(), testApp(&fakeDriver{}), "--config", cfg, "run")
	if err == nil || !strings.Contains(err.Error(), "forgejo.instance") {
		t.Fatalf("err = %v", err)
	}
}

func TestRunRejectsABadLogLevel(t *testing.T) {
	f := newFakeForgejo(t)
	cfg, _ := writeConfig(t, f.URL)
	_, err := execute(t, context.Background(), testApp(&fakeDriver{}), "--config", cfg, "--log-level", "loud", "run")
	if err == nil || !strings.Contains(err.Error(), "log-level") {
		t.Fatalf("err = %v", err)
	}
}

func TestRunFailsFastWhenForgejoIsTooOld(t *testing.T) {
	f := newFakeForgejo(t)
	f.version = "14.0.0"
	cfg, data := writeConfig(t, f.URL)
	readyHost(t, data, "good-token")

	d := &fakeDriver{}
	_, err := execute(t, context.Background(), testApp(d), "--config", cfg, "run")
	if err == nil || !strings.Contains(err.Error(), "Forgejo") {
		t.Fatalf("err = %v", err)
	}
	if d.has("start") {
		t.Error("no sandbox may boot against an unsupported Forgejo")
	}
}

func TestCleanupCommand(t *testing.T) {
	f := newFakeForgejo(t)
	cfg, data := writeConfig(t, f.URL)
	if err := os.MkdirAll(filepath.Join(data, "runs", "stale", "in"), 0o750); err != nil {
		t.Fatal(err)
	}
	d := &fakeDriver{running: []sandbox.Handle{{ID: "orphan"}}}

	out, err := execute(t, context.Background(), testApp(d), "--config", cfg, "cleanup", "--dry-run")
	if err != nil {
		t.Fatalf("dry run: %v\n%s", err, out)
	}
	if !strings.Contains(out, "Would remove sandbox orphan") || d.has("stop orphan") {
		t.Errorf("dry run output %q, calls %v", out, d.calls)
	}

	out, err = execute(t, context.Background(), testApp(d), "--config", cfg, "cleanup")
	if err != nil {
		t.Fatalf("cleanup: %v\n%s", err, out)
	}
	if !strings.Contains(out, "Removed sandbox orphan") || !strings.Contains(out, "Removed run directory") {
		t.Errorf("output = %q", out)
	}

	out, err = execute(t, context.Background(), testApp(d), "--config", cfg, "cleanup")
	if err != nil || !strings.Contains(out, "Nothing to clean up") {
		t.Errorf("second cleanup = %q, %v", out, err)
	}
}

func TestDoctorCommand(t *testing.T) {
	f := newFakeForgejo(t)
	cfg, data := writeConfig(t, f.URL)
	readyHost(t, data, "good-token")

	a := testApp(&fakeDriver{})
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
		}
		return "", fmt.Errorf("unexpected script %q", script)
	}

	out, err := execute(t, context.Background(), a, "--config", cfg, "doctor")
	// wsb.exe may be absent on the machine running the tests, and the tool
	// manifest is not set up, so doctor is expected to fail overall; what
	// matters is which checks passed and that every check ran.
	if err == nil {
		t.Errorf("doctor should fail without a tool manifest:\n%s", out)
	}
	for _, want := range []string{"[OK  ] windows", "[OK  ] api-token", "[OK  ] forgejo", "[FAIL] tools", "[OK  ] disk"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "good-token") {
		t.Error("doctor printed the token")
	}
}

// readyHost stores a token and a one-tool manifest, the state after
// `register` and `tools init`, so a run only has the tool cache left to fill.
func readyHost(t *testing.T, dataDir, token string) {
	t.Helper()
	storeToken(t, dataDir, token)
	if err := os.WriteFile(filepath.Join(dataDir, "tools.yml"), []byte(manifestFor("t", "1")), 0o600); err != nil {
		t.Fatal(err)
	}
}

const orphanList = `[
 {"id": 11, "uuid": "u-11", "name": "windows-sbx", "description": "sbx-runner ephemeral runner", "ephemeral": true, "status": "offline"},
 {"id": 12, "uuid": "u-12", "name": "windows-sbx", "description": "sbx-runner ephemeral runner", "ephemeral": true, "status": "idle"},
 {"id": 13, "uuid": "u-13", "name": "gpu-runner", "description": "hand made", "ephemeral": false, "status": "idle"}
]`

func TestCleanupDeletesOrphanedForgejoRunners(t *testing.T) {
	f := newFakeForgejo(t)
	f.listBody = orphanList
	cfg, data := writeConfig(t, f.URL)
	storeToken(t, data, "good-token")

	out, err := execute(t, context.Background(), testApp(&fakeDriver{}), "--config", cfg, "cleanup", "--dry-run")
	if err != nil {
		t.Fatalf("dry run: %v\n%s", err, out)
	}
	if !strings.Contains(out, "Would delete Forgejo runner 11") || !strings.Contains(out, "Would delete Forgejo runner 12") || strings.Contains(out, "runner 13") {
		t.Errorf("dry run output:\n%s", out)
	}
	if strings.Contains(strings.Join(f.requests, ","), "DELETE") {
		t.Errorf("dry run deleted something: %v", f.requests)
	}

	out, err = execute(t, context.Background(), testApp(&fakeDriver{}), "--config", cfg, "cleanup")
	if err != nil {
		t.Fatalf("cleanup: %v\n%s", err, out)
	}
	reqs := strings.Join(f.requests, ",")
	if !strings.Contains(out, "Deleted Forgejo runner 11") || !strings.Contains(reqs, "DELETE /api/v1/admin/actions/runners/11") ||
		!strings.Contains(reqs, "DELETE /api/v1/admin/actions/runners/12") || strings.Contains(reqs, "runners/13") {
		t.Errorf("output:\n%s\nrequests: %v", out, f.requests)
	}
	if strings.Contains(out, "Nothing to clean up") {
		t.Errorf("said nothing to clean up after deleting runners:\n%s", out)
	}
}

func TestCleanupSkipForgejoLeavesRunnersAlone(t *testing.T) {
	f := newFakeForgejo(t)
	f.listBody = orphanList
	cfg, data := writeConfig(t, f.URL)
	storeToken(t, data, "good-token")

	out, err := execute(t, context.Background(), testApp(&fakeDriver{}), "--config", cfg, "cleanup", "--skip-forgejo")
	if err != nil || len(f.requests) != 0 {
		t.Errorf("err %v, requests %v\n%s", err, f.requests, out)
	}
}

func TestCleanupWithoutATokenCleansTheHostAndSaysSo(t *testing.T) {
	f := newFakeForgejo(t)
	cfg, _ := writeConfig(t, f.URL)
	d := &fakeDriver{running: []sandbox.Handle{{ID: "orphan"}}}

	out, err := execute(t, context.Background(), testApp(d), "--config", cfg, "cleanup")
	if err != nil {
		t.Fatalf("cleanup: %v\n%s", err, out)
	}
	if !d.has("stop orphan") || !strings.Contains(out, "Forgejo runners not checked") || len(f.requests) != 0 {
		t.Errorf("calls %v, requests %v\n%s", d.calls, f.requests, out)
	}
}

func TestCleanupFailsWhenForgejoRefusesTheListing(t *testing.T) {
	f := newFakeForgejo(t)
	f.listCode = http.StatusForbidden
	cfg, data := writeConfig(t, f.URL)
	storeToken(t, data, "good-token")

	_, err := execute(t, context.Background(), testApp(&fakeDriver{}), "--config", cfg, "cleanup")
	if err == nil {
		t.Fatal("want an error when Forgejo refuses the listing")
	}
}

func TestRunDeletesOrphanedRunnersAtStartup(t *testing.T) {
	f := newFakeForgejo(t)
	f.listBody = orphanList
	cfg, data := writeConfig(t, f.URL)
	readyHost(t, data, "good-token")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := &fakeDriver{onExec: cancel}
	out, err := execute(t, ctx, testApp(d), "--config", cfg, "run")
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	reqs := strings.Join(f.requests, ",")
	if !strings.Contains(reqs, "DELETE /api/v1/admin/actions/runners/11") || !strings.Contains(reqs, "DELETE /api/v1/admin/actions/runners/12") {
		t.Errorf("orphans were not deleted: %v", f.requests)
	}
	if !d.has("start") {
		t.Errorf("no cycle ran: %v", d.calls)
	}
}

func TestRunNoCleanupLeavesOrphanedRunnersAlone(t *testing.T) {
	f := newFakeForgejo(t)
	f.listBody = orphanList
	cfg, data := writeConfig(t, f.URL)
	readyHost(t, data, "good-token")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err := execute(t, ctx, testApp(&fakeDriver{onExec: cancel}), "--config", cfg, "run", "--no-cleanup")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(f.requests, ","), "runners/11") {
		t.Errorf("--no-cleanup deleted a runner: %v", f.requests)
	}
}

func TestRunStillStartsWhenTheOrphanListingFails(t *testing.T) {
	f := newFakeForgejo(t)
	f.listCode = http.StatusInternalServerError
	cfg, data := writeConfig(t, f.URL)
	readyHost(t, data, "good-token")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := &fakeDriver{onExec: cancel}
	out, err := execute(t, ctx, testApp(d), "--config", cfg, "run")
	if err != nil || !d.has("start") || !strings.Contains(out, "could not remove orphaned Forgejo runners") {
		t.Errorf("err %v, calls %v\n%s", err, d.calls, out)
	}
}
