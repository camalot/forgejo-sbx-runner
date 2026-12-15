package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/camalot/forgejo-sbx-runner/internal/provision"
)

// fakeSource serves tools from memory.
type fakeSource struct {
	latest  map[string]provision.Release
	content map[string]string // by tool name
}

func (f fakeSource) Latest(_ context.Context, t provision.Tool) (provision.Release, error) {
	r, ok := f.latest[t.Name]
	if !ok {
		return provision.Release{}, errors.New("unknown tool")
	}
	return r, nil
}

func (f fakeSource) Fetch(_ context.Context, t provision.Tool, dst io.Writer) error {
	c, ok := f.content[t.Name]
	if !ok {
		return errors.New("404")
	}
	_, err := io.WriteString(dst, c)
	return err
}

func toolsApp(src provision.Updater) *app {
	a := testApp(&fakeDriver{})
	a.newSource = func() provision.Updater { return src }
	return a
}

// toolsConfig returns a config path and the manifest path inside its data dir.
func toolsConfig(t *testing.T) (cfg, manifest, data string) {
	t.Helper()
	cfg, data = writeConfig(t, "https://forgejo.example")
	return cfg, filepath.Join(data, "tools.yml"), data
}

const hashA = "ca978112ca1bbdcafac231b39a23dc4da786eff8147c4e72b9807785afee48bb" // sha256("a")

func manifestFor(name, version string) string {
	return "tools:\n  - name: " + name + "\n    version: \"" + version + "\"\n    winget: A.B\n    sha256: " + hashA +
		"\n    kind: copy\n    file: " + name + ".exe\n"
}

func TestToolsInitWritesTheDefaultsAndRefusesToOverwrite(t *testing.T) {
	cfg, manifest, _ := toolsConfig(t)
	a := toolsApp(fakeSource{})

	out, err := execute(t, context.Background(), a, "--config", cfg, "tools", "init")
	if err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	got, err := os.ReadFile(manifest)
	if err != nil || string(got) != string(provision.DefaultManifest()) {
		t.Fatalf("manifest not written correctly: %v", err)
	}

	if err := os.WriteFile(manifest, []byte("tools: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := execute(t, context.Background(), a, "--config", cfg, "tools", "init"); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("overwrite without --force: err = %v", err)
	}
	if got, _ := os.ReadFile(manifest); string(got) != "tools: []\n" {
		t.Error("init clobbered the existing manifest")
	}

	if out, err := execute(t, context.Background(), a, "--config", cfg, "tools", "init", "--force"); err != nil {
		t.Fatalf("force: %v\n%s", err, out)
	}
	if got, _ := os.ReadFile(manifest); string(got) != string(provision.DefaultManifest()) {
		t.Error("--force did not replace the manifest")
	}
}

func TestToolsPath(t *testing.T) {
	cfg, manifest, data := toolsConfig(t)
	a := toolsApp(fakeSource{})
	out, err := execute(t, context.Background(), a, "--config", cfg, "tools", "path")
	if err != nil || strings.TrimSpace(out) != manifest {
		t.Errorf("path = %q, %v; want %q", out, err, manifest)
	}
	out, err = execute(t, context.Background(), a, "--config", cfg, "tools", "path", "--cache")
	if err != nil || strings.TrimSpace(out) != filepath.Join(data, "toolcache") {
		t.Errorf("path --cache = %q, %v", out, err)
	}
}

func TestToolsEditValidatesAfterTheEditorCloses(t *testing.T) {
	cfg, manifest, _ := toolsConfig(t)
	if err := os.MkdirAll(filepath.Dir(manifest), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifest, []byte(manifestFor("a", "1")), 0o600); err != nil {
		t.Fatal(err)
	}

	a := toolsApp(fakeSource{})
	var opened string
	a.editor = func(_ context.Context, path string) error { opened = path; return nil }
	out, err := execute(t, context.Background(), a, "--config", cfg, "tools", "edit")
	if err != nil || opened != manifest || !strings.Contains(out, "is valid (1 tools)") {
		t.Fatalf("edit: %q, %v (opened %q)", out, err, opened)
	}

	a.editor = func(_ context.Context, path string) error {
		return os.WriteFile(path, []byte("tools:\n  - name: x\n"), 0o600)
	}
	if _, err := execute(t, context.Background(), a, "--config", cfg, "tools", "edit"); err == nil || !strings.Contains(err.Error(), "not valid") {
		t.Errorf("a broken edit must be reported: %v", err)
	}

	a.editor = func(context.Context, string) error { return errors.New("editor crashed") }
	if _, err := execute(t, context.Background(), a, "--config", cfg, "tools", "edit"); err == nil {
		t.Error("editor failure must be reported")
	}
}

func TestToolsCommandsPointAtInitWhenThereIsNoManifest(t *testing.T) {
	cfg, _, _ := toolsConfig(t)
	a := toolsApp(fakeSource{})
	a.editor = func(context.Context, string) error { return nil }
	for _, sub := range []string{"edit", "list", "sync", "update", "diff"} {
		_, err := execute(t, context.Background(), a, "--config", cfg, "tools", sub)
		if err == nil || !strings.Contains(err.Error(), "tools init") {
			t.Errorf("tools %s: err = %v, want a pointer to `tools init`", sub, err)
		}
	}
}

func TestToolsSyncFetchesThroughTheSourceAndListShowsTheCache(t *testing.T) {
	cfg, manifest, data := toolsConfig(t)
	_ = os.MkdirAll(data, 0o750)
	_ = os.WriteFile(manifest, []byte(manifestFor("a", "1")), 0o600)
	a := toolsApp(fakeSource{content: map[string]string{"a": "a"}}) // sha256("a") == hashA

	out, err := execute(t, context.Background(), a, "--config", cfg, "tools", "list")
	if err != nil || !strings.Contains(out, "missing") || !strings.Contains(out, "winget A.B") {
		t.Fatalf("list before sync: %q, %v", out, err)
	}

	out, err = execute(t, context.Background(), a, "--config", cfg, "tools", "sync")
	if err != nil || !strings.Contains(out, "a 1: downloaded") {
		t.Fatalf("sync: %q, %v", out, err)
	}
	out, err = execute(t, context.Background(), a, "--config", cfg, "tools", "list")
	if err != nil || !strings.Contains(out, "cached") || strings.Contains(out, "missing") {
		t.Errorf("list after sync: %q, %v", out, err)
	}

	// The old command name still works.
	out, err = execute(t, context.Background(), a, "--config", cfg, "provision-tools")
	if err != nil || !strings.Contains(out, "up to date") {
		t.Errorf("provision-tools alias: %q, %v", out, err)
	}
}

func TestToolsSyncRejectsAHashMismatchFromTheSource(t *testing.T) {
	cfg, manifest, data := toolsConfig(t)
	_ = os.MkdirAll(data, 0o750)
	_ = os.WriteFile(manifest, []byte(manifestFor("a", "1")), 0o600)
	a := toolsApp(fakeSource{content: map[string]string{"a": "tampered"}})
	if _, err := execute(t, context.Background(), a, "--config", cfg, "tools", "sync"); err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("err = %v", err)
	}
}

func updateFixture(t *testing.T) (cfg, manifest string, src fakeSource) {
	t.Helper()
	cfg, manifest, data := toolsConfig(t)
	_ = os.MkdirAll(data, 0o750)
	if err := os.WriteFile(manifest, []byte(manifestFor("a", "1")), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfg, manifest, fakeSource{latest: map[string]provision.Release{"a": {Version: "2"}}, content: map[string]string{"a": "new"}}
}

func TestToolsUpdateAppliesAfterConfirmation(t *testing.T) {
	cfg, manifest, src := updateFixture(t)
	a := toolsApp(src)

	cmd := newRootCommandFor(a)
	var out strings.Builder
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetIn(strings.NewReader("y\n"))
	cmd.SetArgs([]string{"--config", cfg, "tools", "update"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("update: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "a: 1 -> 2") {
		t.Errorf("output = %q", out.String())
	}
	m, err := provision.LoadManifest(manifest)
	if err != nil || m.Tools[0].Version != "2" || m.Tools[0].SHA256 == hashA {
		t.Fatalf("manifest = %+v, %v", m.Tools, err)
	}
}

func TestToolsUpdateDeclinedDryRunAndNoAnswerChangeNothing(t *testing.T) {
	cfg, manifest, src := updateFixture(t)
	before, _ := os.ReadFile(manifest)
	a := toolsApp(src)

	for name, args := range map[string][]string{
		"dry run":   {"--config", cfg, "tools", "update", "--dry-run"},
		"declined":  {"--config", cfg, "tools", "update"},
		"no answer": {"--config", cfg, "tools", "update"},
	} {
		cmd := newRootCommandFor(a)
		var out strings.Builder
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		input := ""
		if name == "declined" {
			input = "n\n"
		}
		cmd.SetIn(strings.NewReader(input))
		cmd.SetArgs(args)
		err := cmd.Execute()
		if name == "no answer" && (err == nil || !strings.Contains(err.Error(), "--yes")) {
			t.Errorf("no answer: err = %v, want a pointer to --yes", err)
		}
		if after, _ := os.ReadFile(manifest); string(after) != string(before) {
			t.Errorf("%s changed the manifest", name)
		}
	}
}

func TestToolsUpdateYesAndNamedTools(t *testing.T) {
	cfg, manifest, src := updateFixture(t)
	a := toolsApp(src)

	if _, err := execute(t, context.Background(), a, "--config", cfg, "tools", "update", "--yes", "nope"); err == nil || !strings.Contains(err.Error(), `no tool named "nope"`) {
		t.Errorf("unknown tool: err = %v", err)
	}
	if out, err := execute(t, context.Background(), a, "--config", cfg, "tools", "update", "--yes", "a"); err != nil {
		t.Fatalf("update --yes: %v\n%s", err, out)
	}
	if m, _ := provision.LoadManifest(manifest); m.Tools[0].Version != "2" {
		t.Errorf("version = %s", m.Tools[0].Version)
	}
	out, err := execute(t, context.Background(), a, "--config", cfg, "tools", "update", "--yes")
	if err != nil || !strings.Contains(out, "Nothing to update") {
		t.Errorf("second update: %q, %v", out, err)
	}
}

func TestToolsUpdateReportsAToolItCouldNotCheck(t *testing.T) {
	cfg, _, _ := updateFixture(t)
	a := toolsApp(fakeSource{}) // knows no tool
	out, err := execute(t, context.Background(), a, "--config", cfg, "tools", "update", "--yes")
	if err == nil || !strings.Contains(out, "could not check") {
		t.Errorf("out = %q, err = %v", out, err)
	}
}

func TestToolsDiffAgainstTheDefaults(t *testing.T) {
	cfg, manifest, data := toolsConfig(t)
	_ = os.MkdirAll(data, 0o750)
	a := toolsApp(fakeSource{})

	_ = os.WriteFile(manifest, provision.DefaultManifest(), 0o600)
	out, err := execute(t, context.Background(), a, "--config", cfg, "tools", "diff")
	if err != nil || !strings.Contains(out, "matches the defaults") {
		t.Errorf("identical: %q, %v", out, err)
	}

	_ = os.WriteFile(manifest, []byte(manifestFor("mine", "9")), 0o600)
	out, err = execute(t, context.Background(), a, "--config", cfg, "tools", "diff")
	if err != nil || !strings.Contains(out, "mine 9: only in your manifest") || !strings.Contains(out, "forgejo-runner") {
		t.Errorf("different: %q, %v", out, err)
	}
}
