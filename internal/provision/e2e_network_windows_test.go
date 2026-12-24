//go:build windows

package provision

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/camalot/forgejo-sbx-runner/internal/config"
	"github.com/camalot/forgejo-sbx-runner/internal/forgejo"
	"github.com/camalot/forgejo-sbx-runner/internal/sandbox"
)

var hostPortRe = regexp.MustCompile(`^[A-Za-z0-9.-]+:[0-9]{1,5}$`)

// runNetworkProbe boots a networked sandbox, runs the real bootstrap.ps1 with
// cfg, and returns what a probe script, installed as a tool so that it runs
// after the network policy, could reach. Each target is "label=host:port".
type probeResult struct {
	reach  map[string]bool
	log    string // bootstrap.log
	status string // status.json
	code   int    // exit code of bootstrap.ps1
}

func runNetworkProbe(t *testing.T, cfg config.Config, targets []string) probeResult {
	t.Helper()
	work := t.TempDir()

	stub := filepath.Join(work, "forgejo-runner.exe")
	build := exec.Command("go", "build", "-o", stub, "./testdata/fakerunner")
	build.Env = append(os.Environ(), "GOOS=windows", "GOARCH=amd64", "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build fakerunner: %v\n%s", err, out)
	}

	quoted := make([]string, len(targets))
	for i, tg := range targets {
		quoted[i] = "'" + tg + "'"
	}
	probe := `$results = foreach ($t in @(` + strings.Join(quoted, ",") + `)) {
  $label, $hp = $t -split '=', 2
  $h, $p = $hp -split ':', 2
  $c = New-Object System.Net.Sockets.TcpClient
  $ok = $false
  try { $ok = $c.BeginConnect($h, [int]$p, $null, $null).AsyncWaitHandle.WaitOne(4000) -and $c.Connected } catch { }
  $c.Close()
  "$label=$ok"
}
Set-Content -LiteralPath C:\sbx\out\net.txt -Value $results`

	cfg.DataDir = filepath.Join(work, "data")
	cfg.Tools.Profiles = []string{"base"}
	manifest := []Tool{
		{Name: "forgejo-runner", Version: "0.0.1", Source: stub, SHA256: fileSHA(t, stub), Kind: KindCopy, PathAdd: []string{"."}, Profiles: []string{"base"}},
		{Name: "netprobe", Version: "1", Source: stub, SHA256: fileSHA(t, stub), Kind: KindScript, File: "probe.bin", Install: probe, Profiles: []string{"base"}},
	}
	doc, _ := yaml.Marshal(map[string]any{"tools": manifest})
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.ToolsManifestPath(), doc, 0o644); err != nil {
		t.Fatal(err)
	}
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

	mgr, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	run, err := mgr.Prepare(context.Background(), forgejo.Runner{ID: 1, UUID: "11111111-2222-3333-4444-555555555555", Token: "e2etokenvalue0123"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(run.Dir) })

	drv := sandbox.NewWSB(sandbox.WSBOptions{})
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	if err := drv.Preflight(ctx); err != nil {
		t.Fatalf("Preflight: %v", err)
	}
	bootCtx, bootCancel := context.WithTimeout(ctx, 120*time.Second)
	defer bootCancel()
	handle, err := drv.Start(bootCtx, sandbox.Spec{ConfigXML: run.ConfigXML})
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		stopCtx, stopCancel := context.WithTimeout(context.Background(), time.Minute)
		defer stopCancel()
		if err := drv.Stop(stopCtx, handle); err != nil {
			t.Errorf("Stop: %v", err)
		}
	}
	t.Cleanup(stop)
	if err != nil {
		t.Fatalf("Start: %v\nconfig: %s", err, run.ConfigXML)
	}

	code, err := drv.Exec(ctx, handle, run.Command)
	out := filepath.Join(run.Dir, "out")
	read := func(name string) string {
		b, _ := os.ReadFile(filepath.Join(out, name))
		return string(b)
	}
	res := probeResult{log: read("bootstrap.log"), status: read("status.json"), code: code}
	t.Logf("bootstrap.log:\n%s", res.log)
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	res.reach = map[string]bool{}
	for _, line := range strings.Split(strings.ReplaceAll(read("net.txt"), "\r\n", "\n"), "\n") {
		if label, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			res.reach[label] = strings.EqualFold(v, "true")
		}
	}
	t.Logf("reachability: %v", res.reach)
	stop()
	return res
}

// TestSandboxNetworkPolicy runs the restricted network policy in a real
// Windows Sandbox. It needs three private addresses that the guest can reach
// when unrestricted, for example hosts on the LAN:
//
//	SBX_TEST_NET_FORGEJO  host:port used as the Forgejo instance (always allowed)
//	SBX_TEST_NET_EXTRA    host:port listed in sandbox.allow_hosts
//	SBX_TEST_NET_BLOCKED  host:port that must be unreachable
//
// A first run with sandbox.network: nat proves all three are reachable, so a
// pass for the blocked target cannot be a target that was never reachable.
func TestSandboxNetworkPolicy(t *testing.T) {
	if os.Getenv("SBX_WSB_INTEGRATION") != "1" {
		t.Skip("set SBX_WSB_INTEGRATION=1 to boot a real Windows Sandbox")
	}
	forgejoHP, extraHP, blockedHP := os.Getenv("SBX_TEST_NET_FORGEJO"), os.Getenv("SBX_TEST_NET_EXTRA"), os.Getenv("SBX_TEST_NET_BLOCKED")
	for name, v := range map[string]string{"SBX_TEST_NET_FORGEJO": forgejoHP, "SBX_TEST_NET_EXTRA": extraHP, "SBX_TEST_NET_BLOCKED": blockedHP} {
		if !hostPortRe.MatchString(v) {
			t.Skipf("set %s to a private host:port the sandbox can reach (got %q)", name, v)
		}
	}
	targets := []string{"forgejo=" + forgejoHP, "extra=" + extraHP, "blocked=" + blockedHP, "public=example.com:443"}

	cfg := config.Defaults()
	cfg.Forgejo.Instance = "http://" + forgejoHP
	cfg.Forgejo.Scope = config.ScopeInstance
	extraHost, _, _ := strings.Cut(extraHP, ":")

	t.Run("nat baseline reaches everything", func(t *testing.T) {
		res := runNetworkProbe(t, cfg, targets)
		if res.code != 0 {
			t.Fatalf("bootstrap exited %d: %s", res.code, res.status)
		}
		for _, label := range []string{"forgejo", "extra", "blocked", "public"} {
			if !res.reach[label] {
				t.Fatalf("with sandbox.network: nat %s was unreachable, so the restricted result would prove nothing: %v", label, res.reach)
			}
		}
	})

	t.Run("restricted allows Forgejo, listed hosts and the internet only", func(t *testing.T) {
		restricted := cfg
		restricted.Sandbox.Network = "restricted"
		restricted.Sandbox.AllowHosts = []string{extraHost}
		res := runNetworkProbe(t, restricted, targets)
		if res.code != 0 {
			t.Fatalf("bootstrap exited %d: %s", res.code, res.status)
		}
		want := map[string]bool{"forgejo": true, "extra": true, "blocked": false, "public": true}
		for label, w := range want {
			if res.reach[label] != w {
				t.Errorf("%s reachable = %v, want %v (all: %v)", label, res.reach[label], w, res.reach)
			}
		}
		if !strings.Contains(res.log, "network policy applied") {
			t.Errorf("bootstrap.log does not say the policy was applied:\n%s", res.log)
		}
	})

	t.Run("restricted fails the cycle when an allowed name does not resolve", func(t *testing.T) {
		restricted := cfg
		restricted.Sandbox.Network = "restricted"
		restricted.Sandbox.AllowHosts = []string{"does-not-exist.invalid"}
		res := runNetworkProbe(t, restricted, targets)
		if res.code != 70 || !strings.Contains(res.status, "does-not-exist.invalid") {
			t.Errorf("bootstrap exited %d with status %s, want 70 naming the host", res.code, res.status)
		}
		if len(res.reach) != 0 {
			t.Errorf("tools ran after the policy failed: %v", res.reach)
		}
	})
}
