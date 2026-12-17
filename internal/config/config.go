// Package config loads and validates sbx-runner.yml, applying defaults.
package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-viper/mapstructure/v2"
	"github.com/spf13/viper"
)

// Config contains host supervisor settings.
type Config struct {
	DataDir  string        `mapstructure:"data_dir"`
	Forgejo  ForgejoConfig `mapstructure:"forgejo"`
	Sandbox  SandboxConfig `mapstructure:"sandbox"`
	Timeouts TimeoutConfig `mapstructure:"timeouts"`
	Tools    ToolsConfig   `mapstructure:"tools"`
	Log      LogConfig     `mapstructure:"log"`
	Health   HealthConfig  `mapstructure:"health"`
}

// Runner scopes: where on the Forgejo instance ephemeral runners are created.
const (
	ScopeInstance = "instance" // global runners; needs an admin token
	ScopeOrg      = "org"      // organization runners; needs owner
	ScopeRepo     = "repo"     // repository runners; needs owner and repo
)

// ForgejoConfig identifies the Forgejo instance, where runners are registered,
// and runner labels. The API token is a secret and lives in the credential
// store, never in this file.
type ForgejoConfig struct {
	Instance string   `mapstructure:"instance"`
	Name     string   `mapstructure:"name"`
	Labels   []string `mapstructure:"labels"`
	Scope    string   `mapstructure:"scope"` // instance, org or repo
	Owner    string   `mapstructure:"owner"` // organization, or repository owner
	Repo     string   `mapstructure:"repo"`  // repository name (scope repo)
}

// ToolsConfig selects what the guest gets from the host toolchain cache.
type ToolsConfig struct {
	// Manifest is the tools.yml path. Empty means <data_dir>\tools.yml.
	Manifest string `mapstructure:"manifest"`
	// Profiles are the manifest profiles installed into every sandbox.
	Profiles []string `mapstructure:"profiles"`
}

// LogConfig says where `run` writes its log besides standard error. A Scheduled
// Task or service has no console, so it always sets File.
type LogConfig struct {
	// File is the log file. Empty means standard error only.
	File string `mapstructure:"file"`
	// MaxSizeMB is the size at which the file is rotated.
	MaxSizeMB int `mapstructure:"max_size_mb"`
	// MaxFiles is how many rotated files are kept besides the current one.
	MaxFiles int `mapstructure:"max_files"`
}

// HealthConfig controls the optional health endpoint. The health file is always
// written while `run` is active.
type HealthConfig struct {
	// Listen is a loopback host:port that serves GET /healthz. Empty disables it.
	Listen string `mapstructure:"listen"`
}

// SandboxConfig controls the Windows Sandbox environment.
type SandboxConfig struct {
	MemoryInMB int    `mapstructure:"memory_in_mb"`
	Network    string `mapstructure:"network"`
}

// TimeoutConfig bounds sandbox and job lifetimes.
type TimeoutConfig struct {
	Boot    time.Duration `mapstructure:"boot"`
	MaxIdle time.Duration `mapstructure:"max_idle"`
	Job     time.Duration `mapstructure:"job"`
}

// Defaults returns the documented defaults for a host installation.
func Defaults() Config {
	dataDir := os.Getenv("ProgramData")
	if dataDir == "" {
		dataDir = `C:\ProgramData`
	}

	return Config{
		DataDir: filepath.Join(dataDir, "sbx-runner"),
		Forgejo: ForgejoConfig{
			Name:   "windows-sbx",
			Scope:  "instance",
			Labels: []string{"windows-latest"},
		},
		Sandbox: SandboxConfig{Network: "nat"},
		Tools:   ToolsConfig{Profiles: []string{"base"}},
		Log:     LogConfig{MaxSizeMB: 10, MaxFiles: 5},
		Timeouts: TimeoutConfig{
			Boot:    120 * time.Second,
			MaxIdle: 30 * time.Minute,
			Job:     3 * time.Hour,
		},
	}
}

// Decode applies viper values over Defaults and validates the result.
func Decode(v *viper.Viper) (Config, error) {
	defaults := Defaults()
	v.SetDefault("data_dir", defaults.DataDir)
	v.SetDefault("forgejo.instance", defaults.Forgejo.Instance)
	v.SetDefault("forgejo.name", defaults.Forgejo.Name)
	v.SetDefault("forgejo.labels", defaults.Forgejo.Labels)
	v.SetDefault("forgejo.scope", defaults.Forgejo.Scope)
	v.SetDefault("forgejo.owner", defaults.Forgejo.Owner)
	v.SetDefault("forgejo.repo", defaults.Forgejo.Repo)
	v.SetDefault("tools.manifest", defaults.Tools.Manifest)
	v.SetDefault("tools.profiles", defaults.Tools.Profiles)
	v.SetDefault("sandbox.memory_in_mb", defaults.Sandbox.MemoryInMB)
	v.SetDefault("sandbox.network", defaults.Sandbox.Network)
	v.SetDefault("log.file", defaults.Log.File)
	v.SetDefault("log.max_size_mb", defaults.Log.MaxSizeMB)
	v.SetDefault("log.max_files", defaults.Log.MaxFiles)
	v.SetDefault("health.listen", defaults.Health.Listen)
	v.SetDefault("timeouts.boot", defaults.Timeouts.Boot)
	v.SetDefault("timeouts.max_idle", defaults.Timeouts.MaxIdle)
	v.SetDefault("timeouts.job", defaults.Timeouts.Job)

	cfg := defaults
	if err := v.Unmarshal(&cfg, viper.DecodeHook(mapstructure.StringToTimeDurationHookFunc())); err != nil {
		return Config{}, fmt.Errorf("decode config: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate checks configured values without requiring a Forgejo instance.
func (c Config) Validate() error {
	if strings.TrimSpace(c.DataDir) == "" {
		return fmt.Errorf("data_dir must not be empty")
	}
	if c.Forgejo.Instance != "" {
		u, err := url.ParseRequestURI(c.Forgejo.Instance)
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			return fmt.Errorf("forgejo.instance must be an absolute http or https URL")
		}
	}
	if strings.TrimSpace(c.Forgejo.Name) == "" {
		return fmt.Errorf("forgejo.name must not be empty")
	}
	if len(c.Forgejo.Labels) == 0 {
		return fmt.Errorf("forgejo.labels must contain at least one label")
	}
	for i, label := range c.Forgejo.Labels {
		if strings.TrimSpace(label) == "" {
			return fmt.Errorf("forgejo.labels[%d] must not be empty", i)
		}
	}
	if err := c.validateScope(); err != nil {
		return err
	}
	if len(c.Tools.Profiles) == 0 {
		return fmt.Errorf("tools.profiles must contain at least one profile")
	}
	for i, p := range c.Tools.Profiles {
		if strings.TrimSpace(p) == "" {
			return fmt.Errorf("tools.profiles[%d] must not be empty", i)
		}
	}
	if c.Sandbox.MemoryInMB < 0 {
		return fmt.Errorf("sandbox.memory_in_mb must not be negative")
	}
	if c.Sandbox.Network != "nat" && c.Sandbox.Network != "restricted" {
		return fmt.Errorf("sandbox.network must be nat or restricted")
	}
	if c.Log.MaxSizeMB <= 0 {
		return fmt.Errorf("log.max_size_mb must be positive")
	}
	if c.Log.MaxFiles <= 0 {
		return fmt.Errorf("log.max_files must be positive")
	}
	if err := validateListen(c.Health.Listen); err != nil {
		return err
	}
	if c.Timeouts.Boot <= 0 {
		return fmt.Errorf("timeouts.boot must be positive")
	}
	if c.Timeouts.MaxIdle <= 0 {
		return fmt.Errorf("timeouts.max_idle must be positive")
	}
	if c.Timeouts.Job <= 0 {
		return fmt.Errorf("timeouts.job must be positive")
	}
	return nil
}

// validateListen checks health.listen. The endpoint has no authentication, so
// it is only allowed on a loopback address.
func validateListen(addr string) error {
	if addr == "" {
		return nil
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("health.listen must be host:port, for example 127.0.0.1:8099: %w", err)
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("health.listen port %q must be a number from 1 to 65535", port)
	}
	if host == "localhost" {
		return nil
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("health.listen host %q must be localhost or a loopback address: the endpoint has no authentication", host)
	}
	return nil
}

// validateScope checks that scope, owner and repo agree. An unset scope is
// allowed here and rejected by ValidateForRun.
func (c Config) validateScope() error {
	f := c.Forgejo
	switch f.Scope {
	case "":
		if f.Owner != "" || f.Repo != "" {
			return fmt.Errorf("forgejo.owner and forgejo.repo need forgejo.scope")
		}
	case ScopeInstance:
		if f.Owner != "" || f.Repo != "" {
			return fmt.Errorf("forgejo.owner and forgejo.repo must be empty when forgejo.scope is %s", ScopeInstance)
		}
	case ScopeOrg:
		if strings.TrimSpace(f.Owner) == "" {
			return fmt.Errorf("forgejo.owner is required when forgejo.scope is %s", ScopeOrg)
		}
		if f.Repo != "" {
			return fmt.Errorf("forgejo.repo must be empty when forgejo.scope is %s", ScopeOrg)
		}
	case ScopeRepo:
		if strings.TrimSpace(f.Owner) == "" || strings.TrimSpace(f.Repo) == "" {
			return fmt.Errorf("forgejo.owner and forgejo.repo are required when forgejo.scope is %s", ScopeRepo)
		}
	default:
		return fmt.Errorf("forgejo.scope must be %s, %s or %s", ScopeInstance, ScopeOrg, ScopeRepo)
	}
	return nil
}

// RunsDir holds one directory per sandbox cycle.
func (c Config) RunsDir() string { return filepath.Join(c.DataDir, "runs") }

// BinDir holds host-side helper programs that sbx-runner downloads and pins,
// such as xget. Nothing here is shared with a sandbox.
func (c Config) BinDir() string { return filepath.Join(c.DataDir, "bin") }

// ToolCacheDir holds verified tool downloads, shared read-only with the guest.
func (c Config) ToolCacheDir() string { return filepath.Join(c.DataDir, "toolcache") }

// CredentialDir holds DPAPI-protected secrets.
func (c Config) CredentialDir() string { return filepath.Join(c.DataDir, "credentials") }

// LogsDir is the default home of the log file written for unattended runs.
func (c Config) LogsDir() string { return filepath.Join(c.DataDir, "logs") }

// DefaultLogFile is the log file `schedule` and `service` configure.
func (c Config) DefaultLogFile() string { return filepath.Join(c.LogsDir(), appLogName) }

// HealthFile is where `run` records its state for `health`.
func (c Config) HealthFile() string { return filepath.Join(c.DataDir, "health.json") }

const appLogName = "sbx-runner.log"

// ToolsManifestPath returns the tools.yml location.
func (c Config) ToolsManifestPath() string {
	if c.Tools.Manifest != "" {
		return c.Tools.Manifest
	}
	return filepath.Join(c.DataDir, "tools.yml")
}

// ValidateForRun ensures the settings required to connect to Forgejo exist.
func (c Config) ValidateForRun() error {
	if err := c.Validate(); err != nil {
		return err
	}
	if c.Forgejo.Instance == "" {
		return fmt.Errorf("forgejo.instance is required")
	}
	if c.Forgejo.Scope == "" {
		return fmt.Errorf("forgejo.scope is required (%s, %s or %s)", ScopeInstance, ScopeOrg, ScopeRepo)
	}
	return nil
}
