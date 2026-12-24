//go:build windows

package provision

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/camalot/forgejo-sbx-runner/internal/config"
	"github.com/camalot/forgejo-sbx-runner/internal/forgejo"
	"github.com/camalot/forgejo-sbx-runner/internal/sandbox"
)

func fileSHA(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// TestSandboxEndToEnd drives the real pieces together: tool cache, Prepare,
// a booted Windows Sandbox running bootstrap.ps1 as SYSTEM, job pick-up
// detection and Finish. It is skipped unless SBX_WSB_INTEGRATION=1 (see
// docs/wsb-findings.md) because it boots a sandbox and needs about two
// minutes. A stub stands in for forgejo-runner.
func TestSandboxEndToEnd(t *testing.T) {
	if os.Getenv("SBX_WSB_INTEGRATION") != "1" {
		t.Skip("set SBX_WSB_INTEGRATION=1 to boot a real Windows Sandbox")
	}
	work := t.TempDir()

	// 1. Build the stub runner for the guest.
	stub := filepath.Join(work, "forgejo-runner.exe")
	build := exec.Command("go", "build", "-o", stub, "./testdata/fakerunner")
	build.Env = append(os.Environ(), "GOOS=windows", "GOARCH=amd64", "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build fakerunner: %v\n%s", err, out)
	}

	// 2. A zip tool and a script tool, to exercise those install paths.
	zipPath := filepath.Join(work, "hello.zip")
	zf, _ := os.Create(zipPath)
	zw := zip.NewWriter(zf)
	w, _ := zw.Create("bin/hello.cmd")
	fmt.Fprint(w, "@echo hello\r\n")
	_ = zw.Close()
	_ = zf.Close()

	cfg := config.Defaults()
	cfg.DataDir = filepath.Join(work, "data")
	cfg.Forgejo.Instance = "https://forgejo.invalid/"
	cfg.Forgejo.Scope = config.ScopeInstance
	cfg.Tools.Profiles = []string{"base"}

	manifest := []Tool{
		{Name: "forgejo-runner", Version: "0.0.1", Source: stub, SHA256: fileSHA(t, stub), Kind: KindCopy, PathAdd: []string{"."}, Profiles: []string{"base"}},
		{Name: "hello", Version: "1", Source: zipPath, SHA256: fileSHA(t, zipPath), Kind: KindZip, PathAdd: []string{"bin"}, Profiles: []string{"base"}},
		{Name: "marker", Version: "1", Source: stub, SHA256: fileSHA(t, stub), Kind: KindScript, File: "marker.bin",
			Install: `Set-Content -LiteralPath (Join-Path $ToolDir 'marker.txt') -Value 'ok'`, Profiles: []string{"base"}},
	}
	doc, _ := yaml.Marshal(map[string]any{"tools": manifest})
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.ToolsManifestPath(), doc, 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. provision-tools equivalent.
	m, err := LoadManifest(cfg.ToolsManifestPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ToolCacheDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ProtectToolCache(cfg.ToolCacheDir(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := SyncTools(context.Background(), cfg.ToolCacheDir(), mustSelect(t, m, cfg.Tools.Profiles), nil); err != nil {
		t.Fatal(err)
	}

	// 4. Prepare with real icacls permissions.
	mgr, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	run, err := mgr.Prepare(context.Background(), forgejo.Runner{ID: 1, UUID: "11111111-2222-3333-4444-555555555555", Token: "e2etokenvalue0123"})
	if err != nil {
		t.Fatal(err)
	}
	finished := false
	t.Cleanup(func() {
		if !finished {
			_ = os.RemoveAll(run.Dir)
		}
	})

	// 5. Boot, run bootstrap, watch for pick-up.
	// The stub needs no network, so keep the sandbox offline for this test.
	if !strings.Contains(run.ConfigXML, "<Networking>Default</Networking>") {
		t.Fatalf("unexpected networking element in %s", run.ConfigXML)
	}
	run.ConfigXML = strings.Replace(run.ConfigXML, "<Networking>Default</Networking>", "<Networking>Disable</Networking>", 1)

	drv := sandbox.NewWSB(sandbox.WSBOptions{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := drv.Preflight(ctx); err != nil {
		t.Fatalf("Preflight: %v", err)
	}

	bootCtx, bootCancel := context.WithTimeout(ctx, 120*time.Second)
	defer bootCancel()
	handle, err := drv.Start(bootCtx, sandbox.Spec{ConfigXML: run.ConfigXML})
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), time.Minute)
		defer stopCancel()
		if err := drv.Stop(stopCtx, handle); err != nil {
			t.Errorf("Stop: %v", err)
		}
	})
	if err != nil {
		t.Fatalf("Start: %v\nconfig: %s", err, run.ConfigXML)
	}

	type result struct {
		code int
		err  error
	}
	done := make(chan result, 1)
	go func() {
		code, err := drv.Exec(ctx, handle, run.Command)
		done <- result{code, err}
	}()

	pickedUp := false
	var res result
poll:
	for {
		select {
		case res = <-done:
			break poll
		case <-time.After(300 * time.Millisecond):
			if ok, err := mgr.JobPickedUp(ctx, run); err != nil {
				t.Fatal(err)
			} else if ok {
				pickedUp = true
			}
		}
	}
	if ok, _ := mgr.JobPickedUp(ctx, run); ok {
		pickedUp = true
	}

	// 6. Inspect what the guest left behind before Finish deletes it.
	out := filepath.Join(run.Dir, "out")
	read := func(name string) string {
		b, _ := os.ReadFile(filepath.Join(out, name))
		return string(b)
	}
	runnerLog, bootstrapLog, status := read("runner.log"), read("bootstrap.log"), read("status.json")
	t.Logf("bootstrap.log:\n%s\nrunner.log:\n%s\nstatus.json:\n%s", bootstrapLog, runnerLog, status)

	if res.err != nil || res.code != 0 {
		t.Fatalf("Exec = %d, %v; want 0, nil", res.code, res.err)
	}
	if strings.Contains(runnerLog, "FAIL") {
		t.Errorf("the stub runner reported problems in the guest environment:\n%s", runnerLog)
	}
	for _, want := range []string{"ok read config.yml", "ok token file readable", "ok zip tool on PATH", "ok script tool ran", "ok in\\ is read-only", "ok HOME", "done"} {
		if !strings.Contains(runnerLog, want) {
			t.Errorf("runner.log missing %q", want)
		}
	}
	if !pickedUp {
		t.Error("JobPickedUp never became true while the runner was running")
	}
	var st guestStatus
	if err := json.Unmarshal([]byte(status), &st); err != nil {
		t.Errorf("status.json is not valid JSON (byte-order mark?): %v", err)
	} else if !st.JobStarted || st.ExitCode == nil || *st.ExitCode != 0 {
		t.Errorf("status.json = %+v", st)
	}
	if strings.Contains(bootstrapLog+runnerLog+status, "\uFEFF") {
		t.Error("the guest wrote a byte-order mark")
	}

	// 7. Teardown in the supervisor's order.
	if err := drv.Stop(ctx, handle); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	rep, err := mgr.Finish(ctx, run)
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	finished = true
	t.Logf("report:\n%s", rep.Summary)
	if !strings.Contains(rep.Summary, "job_started=true") || strings.Contains(rep.Summary, "\uFEFF") {
		t.Errorf("report = %q", rep.Summary)
	}
	if _, err := os.Stat(run.Dir); !os.IsNotExist(err) {
		t.Errorf("run directory still exists: %v", err)
	}
}
