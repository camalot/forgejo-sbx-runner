// Package cli wires the cobra command tree and viper configuration. Keep it thin:
// commands parse flags and delegate to the internal packages.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/camalot/forgejo-sbx-runner/internal/config"
	"github.com/camalot/forgejo-sbx-runner/internal/instance"
	"github.com/camalot/forgejo-sbx-runner/internal/launcher"
	"github.com/camalot/forgejo-sbx-runner/internal/provision"
	"github.com/camalot/forgejo-sbx-runner/internal/sandbox"
	"github.com/camalot/forgejo-sbx-runner/internal/winacl"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

const (
	appName   = "sbx-runner"
	envPrefix = "SBX_RUNNER"
)

// Set at build time via -ldflags (see .goreleaser.yaml).
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

// Execute runs the root command.
func Execute() error {
	return newRootCommand().Execute()
}

// app carries state shared between the root command and its subcommands.
type app struct {
	// cfg is the decoded configuration. It is set by the root command's
	// PersistentPreRunE, so subcommands can read it from RunE.
	cfg config.Config
	// configFile is the config file that was read, or "" when none was found.
	configFile string
	// logLevel is the --log-level value, set alongside cfg.
	logLevel string

	// Backends. Production code uses the defaults from newApp; tests replace
	// them to run commands without Windows Sandbox.
	newDriver      func(cfg config.Config) sandboxDriver
	newProvisioner func(cfg config.Config) (provision.Provisioner, error)
	// powerShell overrides how doctor runs PowerShell; nil uses the real one.
	powerShell func(ctx context.Context, script string) (string, error)
	// newSource finds and fetches tools; nil uses winget, xget and HTTP.
	newSource func() provision.Updater
	// editor opens a file for `tools edit`; nil starts the user's editor.
	editor func(ctx context.Context, path string) error

	// lockRun takes the host-wide "one run" lock; nil uses the real kernel object.
	lockRun func() (release func(), acquired bool, err error)
	// watchStop returns a context that also ends when `schedule stop` signals;
	// nil uses the real stop event.
	watchStop func(ctx context.Context) (context.Context, context.CancelFunc, error)
	// inService reports whether this process was started by the Service Control
	// Manager, and runService runs `run` under it; nil use the real ones.
	inService  func() bool
	runService func(name string, run func(ctx context.Context) error) error

	// launchers returns the Scheduled Task and the service; nil uses the real ones.
	launchers func() (task, service launcher.Launcher)
	// isElevated reports whether this is an elevated prompt; nil checks the token.
	isElevated func() bool
	// promptPassword reads a password without echo; nil prompts on the console.
	promptPassword func(out io.Writer, prompt string) (string, error)
	// accountSID resolves an account name, and currentSID is the running account's SID.
	accountSID func(account string) (string, error)
	currentSID func() (string, error)
	// executable is the path of this program; nil uses os.Executable.
	executable func() (string, error)
	// lookPath finds programs for doctor; nil searches PATH.
	lookPath func(name string) (string, error)
	// serviceGrants gives the account sbx-runner runs as (--user) access to what this
	// command creates, when that is not the current account.
	serviceGrants []winacl.Grant
	// describeACL prints a path's ACL for the readiness checks; nil uses icacls.
	describeACL func(path string) (string, error)
}

func (a *app) acquireRunLock() (func(), bool, error) {
	if a.lockRun != nil {
		return a.lockRun()
	}
	return instance.Acquire(instance.RunLockName)
}

func (a *app) watchStopSignal(ctx context.Context) (context.Context, context.CancelFunc, error) {
	if a.watchStop != nil {
		return a.watchStop(ctx)
	}
	return instance.WatchStop(ctx, instance.StopEventName)
}

func (a *app) underServiceManager() bool {
	if a.inService != nil {
		return a.inService()
	}
	return launcher.IsService()
}

func (a *app) serviceRunner() func(string, func(context.Context) error) error {
	if a.runService != nil {
		return a.runService
	}
	return launcher.RunService
}

func (a *app) taskAndService() (launcher.Launcher, launcher.Launcher) {
	if a.launchers != nil {
		return a.launchers()
	}
	return launcher.NewTask(launcher.ServiceName), launcher.NewService(launcher.ServiceName)
}

// source returns the tool source, which is the real one unless a test replaced it.
func (a *app) source() provision.Updater {
	if a.newSource != nil {
		return a.newSource()
	}
	return &provision.Acquirer{XGetPath: a.xget().Path}
}

// xget returns the provider of the pinned xget for this host's data directory.
func (a *app) xget() *provision.XGetProvider {
	p := provision.NewXGetProvider(a.cfg.BinDir())
	p.Extra = a.serviceGrants
	return p
}

// grantServiceUser resolves --user (the account sbx-runner runs as) so that
// what this command writes is also readable by it. An empty user, or the
// current account, adds nothing.
func (a *app) grantServiceUser(user string) error {
	if strings.TrimSpace(user) == "" {
		return nil
	}
	sid, err := a.sidOf(user)
	if err != nil {
		return err
	}
	if me, err := a.ownSID(); err == nil && strings.EqualFold(me, sid) {
		return nil
	}
	a.serviceGrants = []winacl.Grant{{SID: sid, Rights: winacl.Full}}
	return nil
}

// sandboxDriver is a sandbox backend that can also be listed, as cleanup and
// doctor need.
type sandboxDriver interface {
	sandbox.Driver
	sandbox.Lister
}

func newApp() *app {
	return &app{
		newDriver: func(config.Config) sandboxDriver { return sandbox.NewWSB(sandbox.WSBOptions{}) },
		newProvisioner: func(cfg config.Config) (provision.Provisioner, error) {
			return provision.NewManager(cfg)
		},
	}
}

func newRootCommand() *cobra.Command { return newRootCommandFor(newApp()) }

func newRootCommandFor(a *app) *cobra.Command {
	v := viper.New()
	var cfgFile string

	cmd := &cobra.Command{
		Use:           appName,
		Short:         "Run Forgejo Actions jobs inside disposable Windows Sandboxes",
		Long:          rootLong,
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			if err := loadConfig(v, cfgFile); err != nil {
				return err
			}
			cfg, err := config.Decode(v)
			if err != nil {
				return err
			}
			a.cfg = cfg
			a.configFile = v.ConfigFileUsed()
			a.logLevel = v.GetString("log-level")
			return nil
		},
	}

	cmd.PersistentFlags().StringVar(&cfgFile, "config", "", "path to the config file (default: ./sbx-runner.yml ~/.config/forgejo/sbx-runner.yml or ~/.config/sbx-runner/sbx-runner.yml)")
	cmd.PersistentFlags().String("log-level", "info", "log level: debug, info, warn, error")
	cobra.CheckErr(v.BindPFlag("log-level", cmd.PersistentFlags().Lookup("log-level")))

	cmd.AddCommand(newConfigCommand())
	cmd.AddCommand(newRegisterCommand(a))
	cmd.AddCommand(newRunCommand(a))
	cmd.AddCommand(newCleanupCommand(a))
	cmd.AddCommand(newDoctorCommand(a))
	cmd.AddCommand(newHealthCommand(a))
	cmd.AddCommand(newScheduleCommand(a))
	cmd.AddCommand(newServiceCommand(a))
	cmd.AddCommand(newToolsCommand(a))
	cmd.AddCommand(newProvisionToolsCommand(a))
	cmd.AddCommand(newVersionCommand())
	return cmd
}

// loadConfig reads the config file (if any) and binds SBX_RUNNER_* environment variables.
// Precedence: flag > environment > config file > default.
func loadConfig(v *viper.Viper, cfgFile string) error {
	v.SetEnvPrefix(envPrefix)
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_", "-", "_"))
	v.AutomaticEnv()

	if cfgFile != "" {
		v.SetConfigFile(cfgFile)
	} else {
		v.SetConfigName(appName)
		v.SetConfigType("yaml")
		for _, dir := range configSearchDirs() {
			v.AddConfigPath(dir)
		}
	}

	if err := v.ReadInConfig(); err != nil {
		var notFound viper.ConfigFileNotFoundError
		if cfgFile == "" && errors.As(err, &notFound) {
			return nil // no config file is fine; defaults/env/flags apply
		}
		return fmt.Errorf("read config: %w", err)
	}
	return nil
}

// rootLong is the top of `sbx-runner help`: the steps from a fresh host to `run`.
const rootLong = `Run Forgejo Actions jobs inside disposable Windows Sandboxes.

Setup, in order:

  1. ` + appName + ` doctor
       Check the host: Windows Sandbox enabled, virtualization, wsb.
  2. ` + appName + ` config init --forgejo.instance https://your-forgejo.example
       Write ` + appName + `.yml. Add --forgejo.scope, --forgejo.owner and --forgejo.repo
       if the runners are not instance-wide.
  3. Get-Content token.txt | ` + appName + ` register --token-stdin
       Verify a Forgejo API token that can manage runners, and store it.
  4. ` + appName + ` run
       Run jobs until stopped (Ctrl+C).
  5. ` + appName + ` schedule register --user .\sbx-runner   (or: service register)
       Run it unattended, as a Scheduled Task (or a Windows service), from an elevated prompt.
       ` + appName + ` health shows whether it is running well.

` + appName + ` run prepares the rest itself: it writes the default tools.yml when there is none and
downloads any tool missing from the cache. It stops with the command to run when the config is
missing or the API token is missing or rejected.

Optional: ` + appName + ` tools edit changes the tool list, ` + appName + ` tools update moves it to newer
versions, ` + appName + ` tools sync downloads the tools ahead of time, and ` + appName + ` doctor --smoke boots
a test sandbox.`
