package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/camalot/forgejo-sbx-runner/internal/config"
	"github.com/spf13/viper"
)

// runCLI executes the root command with args and returns stdout, stderr and the error.
func runCLI(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	cmd := newRootCommand()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return stdout.String(), stderr.String(), err
}

func loadGenerated(t *testing.T, path string) config.Config {
	t.Helper()
	v := viper.New()
	v.SetConfigFile(path)
	if err := v.ReadInConfig(); err != nil {
		t.Fatalf("read generated config: %v", err)
	}
	cfg, err := config.Decode(v)
	if err != nil {
		t.Fatalf("decode generated config: %v", err)
	}
	return cfg
}

func TestConfigInitWritesInstanceFromFlag(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out.yml")

	stdout, stderr, err := runCLI(t, "config", "init", "--forgejo.instance=https://git.bit13.com", "--forgejo.scope=repo", "--forgejo.owner=acme", "--forgejo.repo=widgets", "--output", path)
	if err != nil {
		t.Fatalf("config init: %v", err)
	}
	if !strings.HasPrefix(stdout, "Wrote ") || stderr != "" {
		t.Errorf("stdout = %q, stderr = %q; want a Wrote line and no note", stdout, stderr)
	}

	cfg := loadGenerated(t, path)
	if cfg.Forgejo.Instance != "https://git.bit13.com" {
		t.Errorf("Forgejo.Instance = %q", cfg.Forgejo.Instance)
	}
	if err := cfg.ValidateForRun(); err != nil {
		t.Errorf("generated config is not runnable: %v", err)
	}
}

func TestConfigInitAcceptsSpaceSeparatedAndOtherFlags(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out.yml")

	_, _, err := runCLI(t, "config", "init",
		"--forgejo.instance", "https://git.bit13.com",
		"--sandbox.network=restricted",
		"--sandbox.memory-in-mb", "8192",
		"--forgejo.name", "box-1",
		"--forgejo.labels", "windows-latest,dotnet",
		"--forgejo.scope", "org",
		"--forgejo.owner", "acme",
		"--tools.profiles", "base,dotnet",
		"--timeouts.boot", "90s",
		"--timeouts.max-idle", "15m",
		"--timeouts.job", "2h",
		"--data-dir", `D:\runner`,
		"--output", path)
	if err != nil {
		t.Fatalf("config init: %v", err)
	}

	cfg := loadGenerated(t, path)
	if cfg.Forgejo.Instance != "https://git.bit13.com" || cfg.Forgejo.Name != "box-1" {
		t.Errorf("unexpected forgejo settings: %+v", cfg.Forgejo)
	}
	if len(cfg.Forgejo.Labels) != 2 || cfg.Forgejo.Labels[1] != "dotnet" {
		t.Errorf("Forgejo.Labels = %v", cfg.Forgejo.Labels)
	}
	if cfg.Forgejo.Scope != "org" || cfg.Forgejo.Owner != "acme" || len(cfg.Tools.Profiles) != 2 {
		t.Errorf("unexpected scope/tools settings: %+v %+v", cfg.Forgejo, cfg.Tools)
	}
	if cfg.Sandbox.Network != "restricted" || cfg.Sandbox.MemoryInMB != 8192 {
		t.Errorf("unexpected sandbox settings: %+v", cfg.Sandbox)
	}
	if cfg.Timeouts.Boot != 90*time.Second || cfg.Timeouts.MaxIdle != 15*time.Minute || cfg.Timeouts.Job != 2*time.Hour {
		t.Errorf("unexpected timeouts: %+v", cfg.Timeouts)
	}
	if cfg.DataDir != `D:\runner` {
		t.Errorf("DataDir = %q", cfg.DataDir)
	}
}

func TestConfigInitWithoutInstanceUsesDefaultsAndWarns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out.yml")

	_, stderr, err := runCLI(t, "config", "init", "--output", path)
	if err != nil {
		t.Fatalf("config init: %v", err)
	}
	if !strings.Contains(stderr, "forgejo.instance") {
		t.Errorf("stderr = %q, want a note about forgejo.instance", stderr)
	}
	cfg := loadGenerated(t, path)
	if cfg.Forgejo.Instance != "" || cfg.Sandbox.Network != "nat" {
		t.Errorf("expected defaults, got %+v", cfg)
	}
}

func TestConfigInitDefaultsToUserConfigDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home) // os.UserHomeDir on Windows
	t.Setenv("HOME", home)        // and elsewhere
	cwd := t.TempDir()
	t.Chdir(cwd)

	if _, _, err := runCLI(t, "config", "init"); err != nil {
		t.Fatalf("config init: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".config", "forgejo", "sbx-runner.yml")); err != nil {
		t.Fatalf("expected the file in ~/.config/forgejo: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cwd, "sbx-runner.yml")); err == nil {
		t.Error("config init wrote into the current directory")
	}
}

func TestLoadConfigSearchOrder(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	t.Chdir(t.TempDir())

	write := func(dir string) string {
		d := filepath.Join(home, ".config", dir)
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(d, "sbx-runner.yml")
		if err := os.WriteFile(p, []byte("forgejo:\n  instance: https://"+dir+".example\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	used := func() string {
		v := viper.New()
		if err := loadConfig(v, ""); err != nil {
			t.Fatal(err)
		}
		return v.ConfigFileUsed()
	}

	legacy := write("sbx-runner")
	if got := used(); got != legacy {
		t.Errorf("only ~/.config/sbx-runner exists: used %q, want %q", got, legacy)
	}
	preferred := write("forgejo")
	if got := used(); got != preferred {
		t.Errorf("both exist: used %q, want ~/.config/forgejo's %q", got, preferred)
	}
}

func TestLoadConfigFindsUserConfigDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	t.Chdir(t.TempDir())

	dir := filepath.Join(home, ".config", "forgejo")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "sbx-runner.yml")
	if err := os.WriteFile(path, []byte("forgejo:\n  instance: https://git.bit13.com\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	v := viper.New()
	if err := loadConfig(v, ""); err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if v.ConfigFileUsed() != path {
		t.Errorf("config file used = %q, want %q", v.ConfigFileUsed(), path)
	}
}

func TestConfigInitRefusesToOverwriteWithoutForce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out.yml")
	if err := os.WriteFile(path, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, _, err := runCLI(t, "config", "init", "--output", path)
	if err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("error = %v, want one that mentions --force", err)
	}
	if got, _ := os.ReadFile(path); string(got) != "original" {
		t.Errorf("existing file was modified: %q", got)
	}

	if _, _, err := runCLI(t, "config", "init", "--force", "--forgejo.instance", "https://git.bit13.com", "--output", path); err != nil {
		t.Fatalf("config init --force: %v", err)
	}
	if got := loadGenerated(t, path); got.Forgejo.Instance != "https://git.bit13.com" {
		t.Errorf("file was not overwritten: %+v", got.Forgejo)
	}
}

func TestConfigInitCreatesParentDirectories(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a", "b", "sbx-runner.yml")
	if _, _, err := runCLI(t, "config", "init", "--output", path); err != nil {
		t.Fatalf("config init: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}

func TestConfigInitRejectsInvalidValues(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out.yml")

	for _, args := range [][]string{
		{"--forgejo.instance", "git.bit13.com"},
		{"--sandbox.network", "host"},
		{"--timeouts.job", "0s"},
		{"--forgejo.scope", "repo"}, // repo scope without owner and repo
	} {
		_, _, err := runCLI(t, append([]string{"config", "init", "--output", path}, args...)...)
		if err == nil {
			t.Errorf("args %v: expected validation error", args)
		}
		if _, statErr := os.Stat(path); statErr == nil {
			t.Errorf("args %v: file was written despite invalid values", args)
		}
	}
}

func TestConfigInitIgnoresInvalidExistingConfig(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile(filepath.Join(dir, "sbx-runner.yml"), []byte("sandbox:\n  network: bogus\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(dir, "fresh.yml")
	if _, _, err := runCLI(t, "config", "init", "--output", out); err != nil {
		t.Fatalf("config init should not load the existing config: %v", err)
	}
}
