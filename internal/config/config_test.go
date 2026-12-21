package config

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/viper"
)

func TestDecodeAppliesDefaults(t *testing.T) {
	cfg, err := Decode(viper.New())
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}

	if cfg.Forgejo.Name != "windows-sbx" {
		t.Errorf("Forgejo.Name = %q, want windows-sbx", cfg.Forgejo.Name)
	}
	if len(cfg.Forgejo.Labels) != 1 || cfg.Forgejo.Labels[0] != "windows-latest" {
		t.Errorf("Forgejo.Labels = %v, want [windows-latest]", cfg.Forgejo.Labels)
	}
	if cfg.Sandbox.Network != "nat" {
		t.Errorf("Sandbox.Network = %q, want nat", cfg.Sandbox.Network)
	}
	if cfg.Timeouts.Boot != 120*time.Second || cfg.Timeouts.MaxIdle != 30*time.Minute || cfg.Timeouts.Job != 3*time.Hour {
		t.Errorf("unexpected timeout defaults: %+v", cfg.Timeouts)
	}
}

func TestDecodeReadsConfiguredValues(t *testing.T) {
	v := viper.New()
	v.SetConfigType("yaml")
	if err := v.ReadConfig(strings.NewReader(`
data_dir: D:/runner
forgejo:
  instance: https://forgejo.example/
  name: win-host-01
  labels: [windows-latest, dotnet]
  scope: repo
  owner: acme
  repo: widgets
tools:
  manifest: D:/runner/tools.yml
  profiles: [base, dotnet]
sandbox:
  memory_in_mb: 8192
  network: restricted
timeouts:
  boot: 90s
  max_idle: 15m
  job: 2h
`)); err != nil {
		t.Fatalf("ReadConfig: %v", err)
	}

	cfg, err := Decode(v)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if cfg.DataDir != "D:/runner" || cfg.Forgejo.Instance != "https://forgejo.example/" || cfg.Forgejo.Name != "win-host-01" {
		t.Errorf("unexpected settings: %+v", cfg)
	}
	if cfg.Forgejo.Scope != ScopeRepo || cfg.Forgejo.Owner != "acme" || cfg.Forgejo.Repo != "widgets" {
		t.Errorf("unexpected scope settings: %+v", cfg.Forgejo)
	}
	if cfg.Tools.Manifest != "D:/runner/tools.yml" || len(cfg.Tools.Profiles) != 2 {
		t.Errorf("unexpected tools settings: %+v", cfg.Tools)
	}
	if cfg.Sandbox.MemoryInMB != 8192 || cfg.Sandbox.Network != "restricted" {
		t.Errorf("unexpected sandbox settings: %+v", cfg.Sandbox)
	}
	if cfg.Timeouts.Boot != 90*time.Second || cfg.Timeouts.MaxIdle != 15*time.Minute || cfg.Timeouts.Job != 2*time.Hour {
		t.Errorf("unexpected timeout settings: %+v", cfg.Timeouts)
	}
	if err := cfg.ValidateForRun(); err != nil {
		t.Errorf("ValidateForRun: %v", err)
	}
}

func TestDecodeReadsEnvironmentValues(t *testing.T) {
	t.Setenv("SBX_RUNNER_FORGEJO_INSTANCE", "https://forgejo.example/")
	t.Setenv("SBX_RUNNER_TIMEOUTS_JOB", "90m")
	v := viper.New()
	v.SetEnvPrefix("SBX_RUNNER")
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_", "-", "_"))
	v.AutomaticEnv()

	cfg, err := Decode(v)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if cfg.Forgejo.Instance != "https://forgejo.example/" {
		t.Errorf("Forgejo.Instance = %q, want environment value", cfg.Forgejo.Instance)
	}
	if cfg.Timeouts.Job != 90*time.Minute {
		t.Errorf("Timeouts.Job = %s, want 90m", cfg.Timeouts.Job)
	}
}

func TestValidateRejectsInvalidSettings(t *testing.T) {
	tests := []struct {
		name   string
		change func(*Config)
		want   string
	}{
		{
			name: "invalid Forgejo URL",
			change: func(c *Config) {
				c.Forgejo.Instance = "forgejo.example"
			},
			want: "forgejo.instance",
		},
		{
			name: "empty label",
			change: func(c *Config) {
				c.Forgejo.Labels = []string{" "}
			},
			want: "forgejo.labels[0]",
		},
		{
			name:   "unknown scope",
			change: func(c *Config) { c.Forgejo.Scope = "global" },
			want:   "forgejo.scope",
		},
		{
			name:   "repo scope needs a repo",
			change: func(c *Config) { c.Forgejo.Scope, c.Forgejo.Owner = ScopeRepo, "acme" },
			want:   "forgejo.repo",
		},
		{
			name:   "org scope needs an owner",
			change: func(c *Config) { c.Forgejo.Scope = ScopeOrg },
			want:   "forgejo.owner",
		},
		{
			name:   "org scope rejects a repo",
			change: func(c *Config) { c.Forgejo.Scope, c.Forgejo.Owner, c.Forgejo.Repo = ScopeOrg, "acme", "w" },
			want:   "forgejo.repo",
		},
		{
			name:   "instance scope rejects an owner",
			change: func(c *Config) { c.Forgejo.Scope, c.Forgejo.Owner = ScopeInstance, "acme" },
			want:   "forgejo.owner",
		},
		{
			name:   "owner without scope",
			change: func(c *Config) { c.Forgejo.Owner = "acme" },
			want:   "forgejo.scope",
		},
		{
			name:   "no tool profiles",
			change: func(c *Config) { c.Tools.Profiles = nil },
			want:   "tools.profiles",
		},
		{
			name: "unsupported network",
			change: func(c *Config) {
				c.Sandbox.Network = "host"
			},
			want: "sandbox.network",
		},
		{
			name:   "allow host cannot be a URL",
			change: func(c *Config) { c.Sandbox.AllowHosts = []string{"https://packages.example"} },
			want:   "sandbox.allow_hosts[0]",
		},
		{
			name:   "allow host cannot carry a port",
			change: func(c *Config) { c.Sandbox.AllowHosts = []string{"ok.example", "packages.example:8080"} },
			want:   "sandbox.allow_hosts[1]",
		},
		{
			name:   "allow host cannot be a wildcard",
			change: func(c *Config) { c.Sandbox.AllowHosts = []string{"*.example.com"} },
			want:   "sandbox.allow_hosts[0]",
		},
		{
			name:   "allow host cannot be a list in one entry",
			change: func(c *Config) { c.Sandbox.AllowHosts = []string{"a.example,b.example"} },
			want:   "sandbox.allow_hosts[0]",
		},
		{
			name:   "allow host cannot be empty",
			change: func(c *Config) { c.Sandbox.AllowHosts = []string{""} },
			want:   "sandbox.allow_hosts[0]",
		},
		{
			name:   "allow host needs a valid CIDR",
			change: func(c *Config) { c.Sandbox.AllowHosts = []string{"10.0.0.0/40"} },
			want:   "sandbox.allow_hosts[0]",
		},
		{
			name:   "log size must be positive",
			change: func(c *Config) { c.Log.MaxSizeMB = 0 },
			want:   "log.max_size_mb",
		},
		{
			name:   "log files must be positive",
			change: func(c *Config) { c.Log.MaxFiles = 0 },
			want:   "log.max_files",
		},
		{
			name:   "health listen needs a port",
			change: func(c *Config) { c.Health.Listen = "127.0.0.1" },
			want:   "health.listen",
		},
		{
			name:   "health listen port out of range",
			change: func(c *Config) { c.Health.Listen = "127.0.0.1:70000" },
			want:   "health.listen",
		},
		{
			name:   "health listen refuses a public address",
			change: func(c *Config) { c.Health.Listen = "0.0.0.0:8099" },
			want:   "loopback",
		},
		{
			name:   "health listen refuses a host name",
			change: func(c *Config) { c.Health.Listen = "example.com:8099" },
			want:   "loopback",
		},
		{
			name:   "metrics listen refuses a public address",
			change: func(c *Config) { c.Metrics.Listen = "0.0.0.0:9099" },
			want:   "metrics.listen",
		},
		{
			name:   "metrics and health cannot share an address",
			change: func(c *Config) { c.Metrics.Listen, c.Health.Listen = "127.0.0.1:8099", "127.0.0.1:8099" },
			want:   "different addresses",
		},
		{
			name: "non-positive boot timeout",
			change: func(c *Config) {
				c.Timeouts.Boot = 0
			},
			want: "timeouts.boot",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Defaults()
			tt.change(&cfg)
			if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Validate() error = %v, want substring %q", err, tt.want)
			}
		})
	}
}

func TestValidateAcceptsAllowHostForms(t *testing.T) {
	cfg := Defaults()
	cfg.Sandbox.Network = "restricted"
	cfg.Sandbox.AllowHosts = []string{
		"packages.internal.example", "Cache-1.example.com.", "localhost", "10.20.30.40", "10.20.0.0/24", "fd00::1", "fd00::/8",
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() = %v, want nil", err)
	}
}

func TestValidateForRunRequiresForgejoInstance(t *testing.T) {
	if err := Defaults().ValidateForRun(); err == nil || !strings.Contains(err.Error(), "forgejo.instance") {
		t.Fatalf("ValidateForRun() error = %v, want missing instance error", err)
	}
}

func TestValidateForRunRequiresScope(t *testing.T) {
	cfg := Defaults()
	cfg.Forgejo.Instance = "https://forgejo.example/"
	if cfg.Forgejo.Scope != ScopeInstance {
		t.Fatalf("default scope = %q, want %q", cfg.Forgejo.Scope, ScopeInstance)
	}
	cfg.Forgejo.Scope = ""
	if err := cfg.ValidateForRun(); err == nil || !strings.Contains(err.Error(), "forgejo.scope") {
		t.Fatalf("ValidateForRun() error = %v, want missing scope error", err)
	}
	cfg.Forgejo.Scope = ScopeInstance
	if err := cfg.ValidateForRun(); err != nil {
		t.Fatalf("ValidateForRun() = %v", err)
	}
}

func TestDerivedPaths(t *testing.T) {
	cfg := Config{DataDir: `D:\data`}
	for got, want := range map[string]string{
		cfg.RunsDir():           `D:\data\runs`,
		cfg.ToolCacheDir():      `D:\data\toolcache`,
		cfg.CredentialDir():     `D:\data\credentials`,
		cfg.ToolsManifestPath(): `D:\data\tools.yml`,
	} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	cfg.Tools.Manifest = `E:\x\tools.yml`
	if cfg.ToolsManifestPath() != `E:\x\tools.yml` {
		t.Errorf("manifest override ignored: %q", cfg.ToolsManifestPath())
	}
}

func TestValidateAcceptsLoopbackHealthListen(t *testing.T) {
	for _, addr := range []string{"", "127.0.0.1:8099", "localhost:8099", "[::1]:8099"} {
		cfg := Defaults()
		cfg.Health.Listen = addr
		if err := cfg.Validate(); err != nil {
			t.Errorf("health.listen %q: %v", addr, err)
		}
	}
}

func TestValidateAcceptsLoopbackMetricsListen(t *testing.T) {
	for _, addr := range []string{"", "127.0.0.1:9099", "localhost:9099", "[::1]:9099"} {
		cfg := Defaults()
		cfg.Metrics.Listen = addr
		if err := cfg.Validate(); err != nil {
			t.Errorf("metrics.listen %q: %v", addr, err)
		}
	}
}

func TestLogAndHealthPaths(t *testing.T) {
	cfg := Defaults()
	cfg.DataDir = filepath.Join("D:", "data")
	if got, want := cfg.DefaultLogFile(), filepath.Join(cfg.DataDir, "logs", "sbx-runner.log"); got != want {
		t.Errorf("DefaultLogFile = %q, want %q", got, want)
	}
	if got, want := cfg.HealthFile(), filepath.Join(cfg.DataDir, "health.json"); got != want {
		t.Errorf("HealthFile = %q, want %q", got, want)
	}
}
