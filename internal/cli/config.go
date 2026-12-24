package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/camalot/forgejo-sbx-runner/internal/config"
	"github.com/spf13/cobra"
)

// defaultConfigFile is the config file name.
const defaultConfigFile = appName + ".yml"

// userConfigDir is the per-user config directory, ~/.config/forgejo. It is
// the literal path on every OS (not %AppData%), where `config init` writes by
// default. It is empty when the home directory is unknown.
func userConfigDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".config", "forgejo")
}

// configSearchDirs are the directories loadConfig searches, in order: the
// current directory, ~/.config/forgejo, then ~/.config/sbx-runner (an earlier
// convention, still read).
func configSearchDirs() []string {
	dirs := []string{"."}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		dirs = append(dirs,
			filepath.Join(home, ".config", "forgejo"),
			filepath.Join(home, ".config", appName))
	}
	return dirs
}

// defaultConfigPath is where `config init` writes when --output is not given:
// ~/.config/forgejo/sbx-runner.yml, or ./sbx-runner.yml if there is no home directory.
func defaultConfigPath() string {
	if dir := userConfigDir(); dir != "" {
		return filepath.Join(dir, defaultConfigFile)
	}
	return defaultConfigFile
}

func newConfigCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Manage the sbx-runner configuration file",
		Args:  cobra.NoArgs,
	}
	cmd.AddCommand(newConfigInitCommand())
	return cmd
}

func newConfigInitCommand() *cobra.Command {
	cfg := config.Defaults()
	var (
		output string
		force  bool
	)

	cmd := &cobra.Command{
		Use:   "init",
		Short: "Generate a " + defaultConfigFile + " file",
		Long: "Generate a " + defaultConfigFile + " file from the defaults plus any values given as flags.\n\n" +
			"The command never prompts. forgejo.instance may be omitted and set later by editing the file\n" +
			"or with SBX_RUNNER_FORGEJO_INSTANCE, but it is required by commands that connect to Forgejo.",
		Example: "  " + appName + " config init --forgejo.instance https://forgejo.example\n" +
			"  " + appName + " config init --forgejo.instance https://forgejo.example --sandbox.network restricted --output C:\\ProgramData\\sbx-runner\\" + defaultConfigFile,
		Args: cobra.NoArgs,
		// Init must work before any config exists, and when an existing file is
		// invalid, so it skips the root command's config loading.
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := cfg.Validate(); err != nil {
				return err
			}
			if err := writeConfigFile(output, cfg.Render(), force); err != nil {
				return err
			}

			abs, err := filepath.Abs(output)
			if err != nil {
				abs = output
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Wrote %s\n", abs)
			if cfg.Forgejo.Instance == "" {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "Note: forgejo.instance is not set; set it in the file (or pass --forgejo.instance) before running.")
			}
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVarP(&output, "output", "o", defaultConfigPath(), "path of the file to write")
	f.BoolVar(&force, "force", false, "overwrite the output file if it already exists")

	// One flag per config key, named after its YAML path (underscores become hyphens).
	f.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "host directory for runner state (data_dir)")
	f.StringVar(&cfg.Forgejo.Instance, "forgejo.instance", cfg.Forgejo.Instance, "Forgejo instance URL (forgejo.instance)")
	f.StringVar(&cfg.Forgejo.Name, "forgejo.name", cfg.Forgejo.Name, "runner name (forgejo.name)")
	f.StringSliceVar(&cfg.Forgejo.Labels, "forgejo.labels", cfg.Forgejo.Labels, "runner labels, comma-separated or repeated (forgejo.labels)")
	f.StringVar(&cfg.Forgejo.Scope, "forgejo.scope", cfg.Forgejo.Scope, "where runners are created: instance, org or repo (forgejo.scope)")
	f.StringVar(&cfg.Forgejo.Owner, "forgejo.owner", cfg.Forgejo.Owner, "organization, or repository owner (forgejo.owner)")
	f.StringVar(&cfg.Forgejo.Repo, "forgejo.repo", cfg.Forgejo.Repo, "repository name for scope repo (forgejo.repo)")
	f.StringVar(&cfg.Tools.Manifest, "tools.manifest", cfg.Tools.Manifest, "tools.yml path; default <data_dir>\\tools.yml (tools.manifest)")
	f.StringSliceVar(&cfg.Tools.Profiles, "tools.profiles", cfg.Tools.Profiles, "manifest profiles to install in each sandbox (tools.profiles)")
	f.IntVar(&cfg.Sandbox.MemoryInMB, "sandbox.memory-in-mb", cfg.Sandbox.MemoryInMB, "sandbox memory in MB; 0 uses the platform default (sandbox.memory_in_mb)")
	f.StringVar(&cfg.Sandbox.Network, "sandbox.network", cfg.Sandbox.Network, "sandbox networking: nat or restricted (sandbox.network)")
	f.StringSliceVar(&cfg.Sandbox.AllowHosts, "sandbox.allow-hosts", cfg.Sandbox.AllowHosts, "extra hosts, IPs or CIDRs a restricted sandbox may reach; Forgejo is always allowed (sandbox.allow_hosts)")
	f.StringVar(&cfg.Log.File, "log.file", cfg.Log.File, "also write the log to this rotated file (log.file)")
	f.IntVar(&cfg.Log.MaxSizeMB, "log.max-size-mb", cfg.Log.MaxSizeMB, "log file size in MB that triggers rotation (log.max_size_mb)")
	f.IntVar(&cfg.Log.MaxFiles, "log.max-files", cfg.Log.MaxFiles, "rotated log files to keep (log.max_files)")
	f.StringVar(&cfg.Health.Listen, "health.listen", cfg.Health.Listen, "loopback host:port that serves /healthz; empty disables it (health.listen)")
	f.StringVar(&cfg.Metrics.Listen, "metrics.listen", cfg.Metrics.Listen, "loopback host:port that serves Prometheus /metrics; empty disables it (metrics.listen)")
	f.DurationVar(&cfg.Timeouts.Boot, "timeouts.boot", cfg.Timeouts.Boot, "sandbox boot timeout (timeouts.boot)")
	f.DurationVar(&cfg.Timeouts.MaxIdle, "timeouts.max-idle", cfg.Timeouts.MaxIdle, "idle limit before a sandbox is stopped (timeouts.max_idle)")
	f.DurationVar(&cfg.Timeouts.Job, "timeouts.job", cfg.Timeouts.Job, "maximum job duration (timeouts.job)")

	return cmd
}

// writeConfigFile writes data to path, creating parent directories. Without
// force it fails rather than replace an existing file.
func writeConfigFile(path string, data []byte, force bool) (err error) {
	if dir := filepath.Dir(path); dir != "." {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return fmt.Errorf("create config directory: %w", err)
		}
	}

	mode := os.O_WRONLY | os.O_CREATE | os.O_EXCL
	if force {
		mode = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	}
	f, err := os.OpenFile(path, mode, 0o644) //nolint:gosec // G304: the operator chooses the output path with --output
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("%s already exists; use --force to overwrite it", path)
		}
		return fmt.Errorf("write config: %w", err)
	}
	defer func() {
		if cerr := f.Close(); err == nil && cerr != nil {
			err = fmt.Errorf("write config: %w", cerr)
		}
	}()
	if _, err := f.Write(data); err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	return nil
}
