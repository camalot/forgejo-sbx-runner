package provision

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/camalot/forgejo-sbx-runner/internal/config"
	"github.com/camalot/forgejo-sbx-runner/internal/forgejo"
	"github.com/camalot/forgejo-sbx-runner/internal/winacl"
)

type aclCall struct {
	Path   string
	IsDir  bool
	Grants []winacl.Grant
}

type fakePerms struct {
	calls   []aclCall
	failOn  string // path suffix whose Reset fails
	userSID string
}

func (f *fakePerms) UserSID() (string, error) { return "S-1-5-21-1-2-3-1001", nil }
func (f *fakePerms) Reset(path string, isDir bool, g ...winacl.Grant) error {
	if f.failOn != "" && strings.HasSuffix(path, f.failOn) {
		return errors.New("icacls failed")
	}
	f.calls = append(f.calls, aclCall{path, isDir, g})
	return nil
}

// testEnv builds a config rooted in a temp dir with a populated tool cache.
type testEnv struct {
	cfg   config.Config
	perms *fakePerms
	mgr   *Manager
}

func newEnv(t *testing.T, mutate ...func(*config.Config)) *testEnv {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Defaults()
	cfg.DataDir = dir
	cfg.Forgejo.Instance = "https://forgejo.example/"
	cfg.Forgejo.Scope = config.ScopeInstance
	cfg.Forgejo.Labels = []string{"windows-latest", "dotnet"}
	for _, m := range mutate {
		m(&cfg)
	}

	runner := Tool{Name: "forgejo-runner", Version: "13.0.0", Source: "x", SHA256: sha, Kind: KindCopy, File: "forgejo-runner.exe", PathAdd: []string{"."}, Profiles: []string{"base"}}
	git := Tool{Name: "git", Version: "2.47.1", Source: "x", SHA256: sha, Kind: KindZip, File: "git.zip", PathAdd: []string{"cmd"}, Profiles: []string{"base"}}
	extra := Tool{Name: "dotnet", Version: "9", Source: "x", SHA256: sha, Kind: KindMSI, File: "dotnet.msi", Profiles: []string{"dotnet"}}
	var manifest strings.Builder
	manifest.WriteString("tools:\n")
	for _, tl := range []Tool{runner, git, extra} {
		data, _ := yaml.Marshal(tl)
		manifest.WriteString("  - " + strings.ReplaceAll(strings.TrimRight(string(data), "\n"), "\n", "\n    ") + "\n")
		p := tl.CachePath(cfg.ToolCacheDir())
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("binary"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(cfg.ToolsManifestPath(), []byte(manifest.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	perms := &fakePerms{}
	mgr, err := NewManager(cfg, WithPermissions(perms))
	if err != nil {
		t.Fatal(err)
	}
	return &testEnv{cfg: cfg, perms: perms, mgr: mgr}
}

var testRunner = forgejo.Runner{ID: 7, UUID: "11111111-2222-3333-4444-555555555555", Token: "abcdef0123456789"}

func TestPrepareWritesGuestFiles(t *testing.T) {
	env := newEnv(t)
	run, err := env.mgr.Prepare(context.Background(), testRunner)
	if err != nil {
		t.Fatal(err)
	}
	in := filepath.Join(run.Dir, "in")

	if !strings.HasPrefix(filepath.Dir(run.Dir), env.cfg.RunsDir()) || run.ID == "" {
		t.Errorf("run dir %q is not under %q", run.Dir, env.cfg.RunsDir())
	}
	if tok, _ := os.ReadFile(filepath.Join(in, "token")); string(tok) != testRunner.Token {
		t.Errorf("token file = %q, want the bare token with no newline", tok)
	}
	if script, _ := os.ReadFile(filepath.Join(in, "bootstrap.ps1")); !strings.Contains(string(script), "one-job") {
		t.Error("bootstrap.ps1 was not written")
	}
	if _, err := os.Stat(filepath.Join(run.Dir, "out")); err != nil {
		t.Error("out directory missing")
	}

	if run.Command.WorkDir != `C:\sbx` || !strings.HasSuffix(run.Command.Line, `-File C:\sbx\in\bootstrap.ps1`) ||
		!strings.Contains(run.Command.Line, "-ExecutionPolicy Bypass") {
		t.Errorf("command = %+v", run.Command)
	}
}

func TestPrepareRendersGuestRunnerConfig(t *testing.T) {
	env := newEnv(t, func(c *config.Config) { c.Timeouts.Job = 90 * time.Minute })
	run, err := env.mgr.Prepare(context.Background(), testRunner)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(run.Dir, "in", "config.yml"))

	var doc struct {
		Runner struct {
			Capacity int      `yaml:"capacity"`
			Timeout  string   `yaml:"timeout"`
			Labels   []string `yaml:"labels"`
		} `yaml:"runner"`
		Host struct {
			WorkdirParent string `yaml:"workdir_parent"`
		} `yaml:"host"`
		Server struct {
			Connections map[string]struct {
				URL      string `yaml:"url"`
				UUID     string `yaml:"uuid"`
				Token    string `yaml:"token"`
				TokenURL string `yaml:"token_url"`
			} `yaml:"connections"`
		} `yaml:"server"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatalf("config.yml is not valid YAML: %v\n%s", err, data)
	}
	if got := strings.Join(doc.Runner.Labels, ","); got != "windows-latest:host,dotnet:host" {
		t.Errorf("labels = %s, want :host suffixes", got)
	}
	if doc.Runner.Capacity != 1 || doc.Runner.Timeout != "1h30m0s" || doc.Host.WorkdirParent != `C:\work\jobs` {
		t.Errorf("runner/host = %+v %+v", doc.Runner, doc.Host)
	}
	conn, ok := doc.Server.Connections["default"]
	if !ok || len(doc.Server.Connections) != 1 {
		t.Fatalf("one-job needs exactly one connection, got %v", doc.Server.Connections)
	}
	if conn.URL != "https://forgejo.example/" || conn.UUID != testRunner.UUID || conn.TokenURL != "file:///C:/sbx/in/token" {
		t.Errorf("connection = %+v", conn)
	}
	if conn.Token != "" || strings.Contains(string(data), testRunner.Token) {
		t.Error("the runner token must be referenced by file, never inlined in config.yml")
	}
}

func TestPrepareRendersPlanForSelectedProfiles(t *testing.T) {
	read := func(env *testEnv) bootstrapPlan {
		run, err := env.mgr.Prepare(context.Background(), testRunner)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := os.ReadFile(filepath.Join(run.Dir, "in", "plan.json"))
		var p bootstrapPlan
		if err := json.Unmarshal(data, &p); err != nil {
			t.Fatal(err)
		}
		return p
	}

	p := read(newEnv(t))
	if len(p.Tools) != 2 || p.Tools[0].Name != "forgejo-runner" || p.Tools[1].Name != "git" {
		t.Fatalf("base plan = %+v", p.Tools)
	}
	if p.Tools[0].File != `C:\sbx\tools\forgejo-runner\13.0.0\forgejo-runner.exe` || p.Tools[1].PathAdd[0] != "cmd" {
		t.Errorf("tool entries = %+v", p.Tools)
	}

	p = read(newEnv(t, func(c *config.Config) { c.Tools.Profiles = []string{"base", "dotnet"} }))
	if len(p.Tools) != 3 {
		t.Errorf("base+dotnet plan has %d tools, want 3", len(p.Tools))
	}
}

func readPlan(t *testing.T, env *testEnv) bootstrapPlan {
	t.Helper()
	run, err := env.mgr.Prepare(context.Background(), testRunner)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(run.Dir, "in", "plan.json"))
	if err != nil {
		t.Fatal(err)
	}
	var p bootstrapPlan
	if err := json.Unmarshal(data, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPlanLeavesTheNetworkAloneByDefault(t *testing.T) {
	p := readPlan(t, newEnv(t, func(c *config.Config) { c.Sandbox.AllowHosts = []string{"ignored.example"} }))
	if p.Network.Restricted || len(p.Network.Allow) != 0 {
		t.Errorf("nat network plan = %+v, want unrestricted with no allow list", p.Network)
	}
}

func TestPlanRestrictedAlwaysAllowsTheForgejoInstance(t *testing.T) {
	p := readPlan(t, newEnv(t, func(c *config.Config) {
		c.Sandbox.Network = "restricted"
		c.Forgejo.Instance = "https://Git.Example.com:3000/forgejo"
	}))
	if !p.Network.Restricted || !reflect.DeepEqual(p.Network.Allow, []string{"Git.Example.com"}) {
		t.Errorf("plan network = %+v, want Forgejo host only (no scheme, port or path)", p.Network)
	}
}

func TestPlanRestrictedAddsConfiguredHostsWithoutDuplicates(t *testing.T) {
	p := readPlan(t, newEnv(t, func(c *config.Config) {
		c.Sandbox.Network = "restricted"
		c.Forgejo.Instance = "http://10.1.2.3:3000"
		c.Sandbox.AllowHosts = []string{"packages.example", "10.1.2.3", "PACKAGES.example", "10.20.0.0/24"}
	}))
	want := []string{"10.1.2.3", "packages.example", "10.20.0.0/24"}
	if !reflect.DeepEqual(p.Network.Allow, want) {
		t.Errorf("allow = %v, want %v", p.Network.Allow, want)
	}
}

func TestPlanRestrictedHandlesAnIPv6Instance(t *testing.T) {
	p := readPlan(t, newEnv(t, func(c *config.Config) {
		c.Sandbox.Network = "restricted"
		c.Forgejo.Instance = "https://[fd00::5]:3000"
	}))
	if !reflect.DeepEqual(p.Network.Allow, []string{"fd00::5"}) {
		t.Errorf("allow = %v, want the bare IPv6 address", p.Network.Allow)
	}
}

func TestBootstrapAppliesTheNetworkPolicyBeforeTools(t *testing.T) {
	script := string(bootstrapScript)
	policy := strings.Index(script, "Set-NetworkPolicy $plan.network")
	tools := strings.Index(script, "foreach ($tool in @($plan.tools))")
	if policy < 0 || tools < 0 || policy > tools {
		t.Errorf("the network policy must be applied before tools install (policy at %d, tools at %d)", policy, tools)
	}
	for _, want := range []string{"Container:*", "DefaultOutboundAction Block", "still allows all outbound traffic"} {
		if !strings.Contains(script, want) {
			t.Errorf("bootstrap.ps1 no longer contains %q", want)
		}
	}
}

func TestPrepareSandboxConfigMapsFoldersAndIsRestrictive(t *testing.T) {
	env := newEnv(t, func(c *config.Config) { c.Sandbox.MemoryInMB = 6144 })
	run, err := env.mgr.Prepare(context.Background(), testRunner)
	if err != nil {
		t.Fatal(err)
	}

	var doc xmlConfig
	if err := xml.Unmarshal([]byte(run.ConfigXML), &doc); err != nil {
		t.Fatalf("ConfigXML is not valid XML: %v\n%s", err, run.ConfigXML)
	}
	if doc.VGpu != "Disable" || doc.ClipboardRedirection != "Disable" || doc.AudioInput != "Disable" ||
		doc.VideoInput != "Disable" || doc.PrinterRedirection != "Disable" || doc.Networking != "Default" || doc.MemoryInMB != 6144 {
		t.Errorf("config = %+v", doc)
	}

	want := map[string]struct {
		host     string
		readOnly bool
	}{
		`C:\sbx\in`:    {filepath.Join(run.Dir, "in"), true},
		`C:\sbx\out`:   {filepath.Join(run.Dir, "out"), false},
		`C:\sbx\tools`: {env.cfg.ToolCacheDir(), true},
	}
	if len(doc.MappedFolders) != len(want) {
		t.Fatalf("mapped %d folders, want %d: %s", len(doc.MappedFolders), len(want), run.ConfigXML)
	}
	for _, f := range doc.MappedFolders {
		w, ok := want[f.SandboxFolder]
		if !ok || f.HostFolder != w.host || f.ReadOnly != w.readOnly {
			t.Errorf("mapping %+v, want host=%s readOnly=%v", f, w.host, w.readOnly)
		}
	}
}

func TestPrepareOmitsMemoryWhenUnset(t *testing.T) {
	run, err := newEnv(t).mgr.Prepare(context.Background(), testRunner)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(run.ConfigXML, "MemoryInMB") {
		t.Errorf("MemoryInMB must be omitted so the platform default applies:\n%s", run.ConfigXML)
	}
}

func TestPrepareSkipsToolsMappingWhenNoToolsSelected(t *testing.T) {
	env := newEnv(t, func(c *config.Config) { c.Tools.Profiles = []string{"none"} })
	run, err := env.mgr.Prepare(context.Background(), testRunner)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(run.ConfigXML, `C:\sbx\tools`) {
		t.Errorf("an unused tools mapping would make `wsb start` fail if the folder is absent:\n%s", run.ConfigXML)
	}
}

func TestPrepareRestrictsAccess(t *testing.T) {
	env := newEnv(t)
	run, err := env.mgr.Prepare(context.Background(), testRunner)
	if err != nil {
		t.Fatal(err)
	}
	if len(env.perms.calls) != 2 {
		t.Fatalf("acl calls = %+v", env.perms.calls)
	}
	runDir, out := env.perms.calls[0], env.perms.calls[1]
	if runDir.Path != run.Dir || !runDir.IsDir || out.Path != filepath.Join(run.Dir, "out") {
		t.Errorf("unexpected targets: %+v %+v", runDir, out)
	}
	hasGrant := func(c aclCall, sid, rights string) bool {
		for _, g := range c.Grants {
			if g.SID == sid && g.Rights == rights {
				return true
			}
		}
		return false
	}
	if !hasGrant(runDir, winacl.SIDSystem, winacl.ReadExecute) || !hasGrant(out, winacl.SIDSystem, winacl.Modify) {
		t.Errorf("SYSTEM needs read on the run dir and modify on out: %+v %+v", runDir, out)
	}
	if len(runDir.Grants) != 2 || len(out.Grants) != 2 {
		t.Errorf("only the service account and SYSTEM may have access: %+v %+v", runDir, out)
	}

	// The secret must not be written before the directory is locked down.
	if _, err := os.Stat(filepath.Join(run.Dir, "in", "token")); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareFailureLeavesNothingBehind(t *testing.T) {
	t.Run("acl failure", func(t *testing.T) {
		env := newEnv(t)
		env.perms.failOn = "out"
		if _, err := env.mgr.Prepare(context.Background(), testRunner); err == nil || !strings.Contains(err.Error(), "icacls failed") {
			t.Fatalf("err = %v", err)
		}
		entries, _ := os.ReadDir(env.cfg.RunsDir())
		if len(entries) != 0 {
			t.Errorf("run directory left behind: %v", entries)
		}
	})
	t.Run("tool missing from cache", func(t *testing.T) {
		env := newEnv(t)
		if err := os.RemoveAll(filepath.Join(env.cfg.ToolCacheDir(), "git")); err != nil {
			t.Fatal(err)
		}
		_, err := env.mgr.Prepare(context.Background(), testRunner)
		if err == nil || !strings.Contains(err.Error(), "tools sync") || !strings.Contains(err.Error(), "git") {
			t.Fatalf("err = %v", err)
		}
		if _, statErr := os.Stat(env.cfg.RunsDir()); statErr == nil {
			entries, _ := os.ReadDir(env.cfg.RunsDir())
			if len(entries) != 0 {
				t.Errorf("run directory created before the cache check: %v", entries)
			}
		}
	})
	t.Run("missing manifest", func(t *testing.T) {
		env := newEnv(t)
		_ = os.Remove(env.cfg.ToolsManifestPath())
		if _, err := env.mgr.Prepare(context.Background(), testRunner); err == nil {
			t.Fatal("expected an error")
		}
	})
}

func TestNewManagerRejectsUnsupportedConfig(t *testing.T) {
	good := config.Defaults()
	good.Forgejo.Instance = "https://f.example"
	good.Forgejo.Scope = config.ScopeInstance

	tests := map[string]func(*config.Config){
		"label with suffix": func(c *config.Config) { c.Forgejo.Labels = []string{"windows-latest:host"} },
		"no instance":       func(c *config.Config) { c.Forgejo.Instance = "" },
		"no scope":          func(c *config.Config) { c.Forgejo.Scope = "" },
	}
	for name, mutate := range tests {
		cfg := good
		cfg.Forgejo.Labels = []string{"windows-latest"}
		mutate(&cfg)
		if _, err := NewManager(cfg); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestJobPickedUp(t *testing.T) {
	env := newEnv(t)
	run, err := env.mgr.Prepare(context.Background(), testRunner)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := env.mgr.JobPickedUp(context.Background(), run); ok || err != nil {
		t.Fatalf("before marker: %v, %v", ok, err)
	}
	if err := os.WriteFile(filepath.Join(run.Dir, "out", "job-started"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if ok, err := env.mgr.JobPickedUp(context.Background(), run); !ok || err != nil {
		t.Fatalf("after marker: %v, %v", ok, err)
	}
}

func prepared(t *testing.T) (*testEnv, Run) {
	t.Helper()
	env := newEnv(t)
	run, err := env.mgr.Prepare(context.Background(), testRunner)
	if err != nil {
		t.Fatal(err)
	}
	return env, run
}

func TestFinishSummarizesAndDeletesRunDirectory(t *testing.T) {
	env, run := prepared(t)
	out := filepath.Join(run.Dir, "out")
	_ = os.WriteFile(filepath.Join(out, "status.json"), []byte(`{"exit_code": 0, "job_started": true, "bootstrap_seconds": 41.5, "total_seconds": 130.2, "error": null}`), 0o644)
	_ = os.WriteFile(filepath.Join(out, "bootstrap.log"), []byte("line1\nline2\n"), 0o644)
	_ = os.WriteFile(filepath.Join(out, "runner.log"), []byte("runner says hi\n"), 0o644)

	rep, err := env.mgr.Finish(context.Background(), run)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"job_started=true", "exit_code=0", "bootstrap_seconds=41.5", "total_seconds=130.2", "line2", "runner says hi"} {
		if !strings.Contains(rep.Summary, want) {
			t.Errorf("summary missing %q:\n%s", want, rep.Summary)
		}
	}
	if rep.BootstrapSeconds == nil || *rep.BootstrapSeconds != 41.5 {
		t.Errorf("BootstrapSeconds = %v, want 41.5", rep.BootstrapSeconds)
	}
	if _, err := os.Stat(run.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("run directory still exists: %v", err)
	}
}

func TestFinishWithoutGuestOutputStillDeletes(t *testing.T) {
	env, run := prepared(t)
	rep, err := env.mgr.Finish(context.Background(), run)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rep.Summary, "no status.json") {
		t.Errorf("summary = %q", rep.Summary)
	}
	if _, err := os.Stat(run.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Error("run directory not deleted")
	}
}

func TestFinishTreatsGuestOutputAsUntrusted(t *testing.T) {
	env, run := prepared(t)
	out := filepath.Join(run.Dir, "out")

	_ = os.WriteFile(filepath.Join(out, "status.json"), []byte(`{"error": "bad\u001b[31m escape", "exit_code": "not a number"}`), 0o644)
	big := strings.Repeat("A", 5<<20) + "\nTHE-END\n"
	_ = os.WriteFile(filepath.Join(out, "runner.log"), []byte(big), 0o644)
	_ = os.WriteFile(filepath.Join(out, "bootstrap.log"), []byte("ok\x1b[2J\x07line\n"), 0o644)

	rep, err := env.mgr.Finish(context.Background(), run)
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(rep.Summary, "\x1b\x07") {
		t.Errorf("control characters reached the host log: %q", rep.Summary)
	}
	if len(rep.Summary) > 8<<10 {
		t.Errorf("summary is %d bytes; guest output must be bounded", len(rep.Summary))
	}
	if !strings.Contains(rep.Summary, "THE-END") {
		t.Error("expected the end of an oversized log")
	}
}

func TestFinishDoesNotFollowSymlinkedStatus(t *testing.T) {
	env, run := prepared(t)
	secret := filepath.Join(t.TempDir(), "host-secret.txt")
	_ = os.WriteFile(secret, []byte("HOST-SECRET-VALUE"), 0o644)
	if err := os.Symlink(secret, filepath.Join(run.Dir, "out", "status.json")); err != nil {
		t.Skipf("cannot create symlinks here: %v", err)
	}

	rep, err := env.mgr.Finish(context.Background(), run)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rep.Summary, "HOST-SECRET-VALUE") {
		t.Fatal("a symlink planted by the guest leaked a host file into the report")
	}
	if b, _ := os.ReadFile(secret); string(b) != "HOST-SECRET-VALUE" {
		t.Error("the symlink target was modified or deleted")
	}
}

func TestFinishDoesNotFollowJunctionsWhenDeleting(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("junctions are Windows only")
	}
	env, run := prepared(t)
	victim := t.TempDir()
	keep := filepath.Join(victim, "keep.txt")
	_ = os.WriteFile(keep, []byte("must survive"), 0o644)

	junction := filepath.Join(run.Dir, "out", "link")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", junction, victim).CombinedOutput(); err != nil {
		t.Skipf("cannot create a junction: %v: %s", err, out)
	}
	if _, err := env.mgr.Finish(context.Background(), run); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(keep); err != nil || string(b) != "must survive" {
		t.Fatalf("deleting the run directory followed a junction and removed host files: %v", err)
	}
	if _, err := os.Stat(run.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Error("run directory not deleted")
	}
}

func TestFinishRefusesPathsOutsideRunsDir(t *testing.T) {
	env := newEnv(t)
	for _, dir := range []string{env.cfg.DataDir, env.cfg.RunsDir(), filepath.Dir(env.cfg.DataDir), "", filepath.Join(env.cfg.RunsDir(), "..", "toolcache")} {
		if _, err := env.mgr.Finish(context.Background(), Run{Dir: dir}); err == nil {
			t.Errorf("Finish(%q) should refuse", dir)
		}
	}
	if _, err := os.Stat(env.cfg.ToolCacheDir()); err != nil {
		t.Fatal("tool cache was damaged")
	}
}

func TestRunIDsAreUnique(t *testing.T) {
	env := newEnv(t)
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		id, err := env.mgr.newID()
		if err != nil || seen[id] {
			t.Fatalf("id %q repeated or failed: %v", id, err)
		}
		seen[id] = true
	}
}

func TestFinishToleratesByteOrderMarks(t *testing.T) {
	env, run := prepared(t)
	out := filepath.Join(run.Dir, "out")
	bom := "\uFEFF"
	_ = os.WriteFile(filepath.Join(out, "status.json"), []byte(bom+`{"exit_code": 3, "job_started": true}`), 0o644)
	_ = os.WriteFile(filepath.Join(out, "bootstrap.log"), []byte(bom+"first line\n"), 0o644)

	rep, err := env.mgr.Finish(context.Background(), run)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rep.Summary, "exit_code=3") || strings.Contains(rep.Summary, "not valid JSON") {
		t.Errorf("a BOM from Windows PowerShell broke status.json parsing:\n%s", rep.Summary)
	}
	if strings.Contains(rep.Summary, bom) || !strings.Contains(rep.Summary, "first line") {
		t.Errorf("summary = %q", rep.Summary)
	}
}

func TestPrepareFailsForAToolWithoutAnArm64Build(t *testing.T) {
	env := newEnv(t)
	mgr, err := NewManager(env.cfg, WithPermissions(&fakePerms{}), WithArch(ArchARM64))
	if err != nil {
		t.Fatal(err)
	}
	_, err = mgr.Prepare(context.Background(), testRunner)
	if err == nil || !strings.Contains(err.Error(), "no arm64 build") {
		t.Fatalf("err = %v, want a missing arm64 build error", err)
	}
	if entries, _ := os.ReadDir(env.cfg.RunsDir()); len(entries) != 0 {
		t.Errorf("a failed Prepare left run directories behind: %v", entries)
	}
}

func TestProtectToolCacheGrantsExtraAccounts(t *testing.T) {
	perms := &fakePerms{}
	extra := winacl.Grant{SID: "S-1-5-21-9-9-9-1002", Rights: winacl.Full}
	if err := ProtectToolCache(t.TempDir(), perms, extra); err != nil {
		t.Fatal(err)
	}
	if len(perms.calls) != 1 || len(perms.calls[0].Grants) != 3 || perms.calls[0].Grants[2] != extra {
		t.Fatalf("grants = %+v, want this account, SYSTEM and the extra account", perms.calls)
	}
}
