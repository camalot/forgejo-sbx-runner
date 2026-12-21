package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/camalot/forgejo-sbx-runner/internal/doctor"
	"github.com/camalot/forgejo-sbx-runner/internal/launcher"
	"github.com/camalot/forgejo-sbx-runner/internal/winacl"
)

var errNotElevated = errors.New("this needs an elevated prompt: run it from a terminal started with \"Run as administrator\"")

// stopTimeout is how long `stop` waits for the teardown: the supervisor's own
// teardown bound is 2 minutes, plus time for the exec to return.
const stopTimeout = 4 * time.Minute

// launcherKind describes one of the two launchers for the shared commands.
type launcherKind struct {
	use   string // the command name: schedule or service
	short string
	long  string
	// pick returns this launcher and the other one.
	pick func(a *app) (self, other launcher.Launcher)
	// task is true for the Scheduled Task, which has the privilege-level option.
	task bool
	// after is printed once the launcher is registered.
	after string
}

func newScheduleCommand(a *app) *cobra.Command {
	return newLauncherCommand(a, launcherKind{
		use:   "schedule",
		short: "Run sbx-runner as a Scheduled Task (the default unattended launcher)",
		long: "Register `" + appName + " run` as a Scheduled Task that runs as a dedicated local user whether or not that user\n" +
			"is logged on. It starts at system startup (after 30 seconds) and at that user's logon, runs with no time\n" +
			"limit, restarts 3 times a minute apart if it fails, and never starts a second instance. Every verb except\n" +
			"status needs an elevated prompt.\n\n" +
			"Not yet verified on a real host: whether `wsb` works headless from a task (DESIGN.md spike 1).",
		pick: func(a *app) (launcher.Launcher, launcher.Launcher) {
			task, service := a.taskAndService()
			return task, service
		},
		task:  true,
		after: "The task stores the account's password; changing the password means running `" + appName + " schedule unregister` and `register` again.",
	})
}

func newServiceCommand(a *app) *cobra.Command {
	return newLauncherCommand(a, launcherKind{
		use:   "service",
		short: "Run sbx-runner as a Windows service (the alternative launcher)",
		long: "Register `" + appName + " run` as an automatic (delayed start) Windows service that logs on as a dedicated local\n" +
			"user. It is restarted 3 times a minute apart if it fails, including when `run` exits with an error. A stop\n" +
			"request finishes the current teardown first. Every verb except status needs an elevated prompt.\n\n" +
			"The account needs the \"Log on as a service\" right (secpol.msc, Local Policies, User Rights Assignment);\n" +
			appName + " does not grant it, and `service start` reports a logon failure if it is missing.\n\n" +
			"Not yet verified on a real host: whether `wsb` works headless from a service (DESIGN.md spike 1). A\n" +
			"LocalSystem service is reported to fail with `wsb start`, so use a user account.",
		pick: func(a *app) (launcher.Launcher, launcher.Launcher) {
			task, service := a.taskAndService()
			return service, task
		},
		after: "The service needs the \"Log on as a service\" right for the account; `" + appName + " service start` reports a logon failure if it is missing.",
	})
}

func newLauncherCommand(a *app, k launcherKind) *cobra.Command {
	cmd := &cobra.Command{Use: k.use, Short: k.short, Long: k.long, Args: cobra.NoArgs}
	cmd.AddCommand(k.registerCommand(a), k.unregisterCommand(a), k.startCommand(a), k.stopCommand(a), k.statusCommand(a))
	return cmd
}

func (k launcherKind) registerCommand(a *app) *cobra.Command {
	var (
		user          string
		passwordStdin bool
		highest       bool
	)
	cmd := &cobra.Command{
		Use:   "register",
		Short: "Register `run` to start unattended",
		Long: "Check that the host and the account are ready, then register `" + appName + " run --config <this config>`\n" +
			"to run as --user. If a check fails nothing is registered, and every failed check is listed.\n\n" +
			"The password is read without echo, or from standard input with --password-stdin. It goes to Windows,\n" +
			"which stores it; " + appName + " does not keep it, log it or put it on a command line.\n\n" +
			"Only one launcher may be registered: it refuses while the other one is. `" + appName + " run` also takes a\n" +
			"host-wide lock, so a second copy started by hand exits instead of killing the first one's sandbox.\n\n" +
			"The API token, tool cache and Forgejo access belong to the account that ran `" + appName + " register`, so\n" +
			"they are checked here only when you run this command as that account; otherwise run `" + appName + " doctor`\n" +
			"as --user.",
		Example: "  " + appName + " --config C:\\ProgramData\\sbx-runner\\sbx-runner.yml " + k.use + " register --user .\\sbx-runner",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := a.requireElevation(); err != nil {
				return err
			}
			if err := a.cfg.ValidateForRun(); err != nil {
				return err
			}
			self, other := k.pick(a)
			ctx, out := cmd.Context(), cmd.OutOrStdout()

			if st, err := other.Status(ctx); err != nil {
				return err
			} else if st.Registered {
				return fmt.Errorf("the %s is already registered, and only one launcher may be: unregister it first (`%s %s unregister`)",
					other.Kind(), appName, otherUse(k.use))
			}
			if st, err := self.Status(ctx); err != nil {
				return err
			} else if st.Registered {
				return fmt.Errorf("the %s is already registered: `%s %s unregister` it first to change it", self.Kind(), appName, k.use)
			}

			spec, err := a.launchSpec(user, highest && k.task)
			if err != nil {
				return err
			}
			if err := a.readiness(ctx, out, user, "registered", k.logonRight()); err != nil {
				return err
			}
			if spec.Password, err = a.readPassword(cmd, passwordStdin, user); err != nil {
				return err
			}
			if err := self.Register(ctx, spec); err != nil {
				return err
			}

			_, _ = fmt.Fprintf(out, "Registered the %s %q to run as %s.\n  Runs:     %s %s\n  Log file: %s\n", self.Kind(), launcher.ServiceName, user,
				spec.Exe, launcher.CommandLine(spec.Args), a.logFilePath())
			_, _ = fmt.Fprintf(out, "%s\nStart it with `%s %s start`, then check it with `%s health`.\n", k.after, appName, k.use, appName)
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&user, "user", "", "the dedicated local account to run as, as .\\name or DOMAIN\\name (required)")
	f.BoolVar(&passwordStdin, "password-stdin", false, "read the password from standard input instead of prompting")
	if k.task {
		f.BoolVar(&highest, "highest-privileges", false, "run the task with the account's highest privileges (only if `wsb` needs it; not yet verified)")
	}
	_ = cmd.MarkFlagRequired("user")
	return cmd
}

// logonRight is the logon right the launcher's account needs.
func (k launcherKind) logonRight() doctor.LogonRight {
	if k.task {
		return doctor.BatchLogon
	}
	return doctor.ServiceLogon
}

func (k launcherKind) startCommand(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "start",
		Short: "Start it now",
		Long: "Run the same readiness checks as `register`, then start it. A service waits to reach the Running state,\n" +
			"so a wrong password or a failing preflight is reported here.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := a.requireElevation(); err != nil {
				return err
			}
			self, _ := k.pick(a)
			ctx, out := cmd.Context(), cmd.OutOrStdout()
			st, err := self.Status(ctx)
			if err != nil {
				return err
			}
			if !st.Registered {
				return fmt.Errorf("the %s is not registered: run `%s %s register --user ...` first", self.Kind(), appName, k.use)
			}
			if st.Running {
				_, _ = fmt.Fprintf(out, "The %s is already running.\n", self.Kind())
				return nil
			}
			if err := a.readiness(ctx, out, st.User, "started", k.logonRight()); err != nil {
				return err
			}
			if err := self.Start(ctx); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(out, "Started the %s. Check it with `%s health`; the log is %s.\n", self.Kind(), appName, a.logFilePath())
			return nil
		},
	}
}

func (k launcherKind) stopCommand(a *app) *cobra.Command {
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "stop",
		Short: "Stop it, after the current teardown",
		Long: "Ask `run` to stop the way Ctrl+C does: it finishes tearing down the current sandbox and deletes its Forgejo\n" +
			"runner first. Waits up to --timeout; a Scheduled Task still running after that is terminated (which can leave a\n" +
			"sandbox behind; `" + appName + " cleanup` removes it), and a service is reported as still stopping.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := a.requireElevation(); err != nil {
				return err
			}
			self, _ := k.pick(a)
			ctx, out := cmd.Context(), cmd.OutOrStdout()
			st, err := self.Status(ctx)
			if err != nil {
				return err
			}
			switch {
			case !st.Registered:
				return fmt.Errorf("the %s is not registered", self.Kind())
			case !st.Running:
				_, _ = fmt.Fprintf(out, "The %s is not running.\n", self.Kind())
				return nil
			}
			_, _ = fmt.Fprintf(out, "Stopping the %s; waiting up to %s for the teardown...\n", self.Kind(), timeout)
			forced, err := self.Stop(ctx, timeout)
			if err != nil {
				return err
			}
			if forced {
				_, _ = fmt.Fprintf(out, "The runner did not stop in time and was terminated. Run `%s cleanup` if a sandbox is left.\n", appName)
				return nil
			}
			_, _ = fmt.Fprintf(out, "Stopped the %s.\n", self.Kind())
			return nil
		},
	}
	cmd.Flags().DurationVar(&timeout, "timeout", stopTimeout, "how long to wait for the teardown before terminating it")
	return cmd
}

func (k launcherKind) unregisterCommand(a *app) *cobra.Command {
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "unregister",
		Short: "Stop it if it is running, then remove it",
		Long: "Stop it as `stop` does, then delete it. A sandbox left by a terminated run is not removed here: `" + appName + " cleanup`\n" +
			"does that, and has to run as the account that owned the sandbox.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := a.requireElevation(); err != nil {
				return err
			}
			self, _ := k.pick(a)
			ctx, out := cmd.Context(), cmd.OutOrStdout()
			st, err := self.Status(ctx)
			if err != nil {
				return err
			}
			if !st.Registered {
				return fmt.Errorf("the %s is not registered", self.Kind())
			}
			if st.Running {
				_, _ = fmt.Fprintf(out, "Stopping the %s first; waiting up to %s for the teardown...\n", self.Kind(), timeout)
				forced, err := self.Stop(ctx, timeout)
				if err != nil {
					return fmt.Errorf("%w (nothing was unregistered)", err)
				}
				if forced {
					_, _ = fmt.Fprintf(out, "It did not stop in time and was terminated; run `%s cleanup` if a sandbox is left.\n", appName)
				}
			}
			if err := self.Unregister(ctx); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(out, "Unregistered the %s.\n", self.Kind())
			return nil
		},
	}
	cmd.Flags().DurationVar(&timeout, "timeout", stopTimeout, "how long to wait for the teardown before terminating it")
	return cmd
}

func (k launcherKind) statusCommand(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show whether it is registered, running and how it last ended",
		Long: "Show the registration, the state, the account and how the last run ended. It needs no elevation. Not being\n" +
			"registered is reported, not an error. For whether the runner is working, use `" + appName + " health`.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			self, _ := k.pick(a)
			st, err := self.Status(cmd.Context())
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if !st.Registered {
				_, _ = fmt.Fprintf(out, "The %s %q is not registered. Register it with `%s %s register --user ...`.\n", self.Kind(), launcher.ServiceName, appName, k.use)
				return nil
			}
			_, _ = fmt.Fprintf(out, "The %s %q is registered.\n", self.Kind(), launcher.ServiceName)
			_, _ = fmt.Fprintf(out, "%-12s%s\n%-12s%s\n", "State:", st.State, "Account:", st.User)
			if !st.LastRun.IsZero() {
				_, _ = fmt.Fprintf(out, "%-12s%s (%s ago)\n", "Last start:", st.LastRun.Local().Format("2006-01-02 15:04:05"), ago(time.Now(), st.LastRun))
			}
			if st.LastResult != "" {
				_, _ = fmt.Fprintf(out, "%-12s%s\n", "Last result:", st.LastResult)
			}
			return nil
		},
	}
}

func otherUse(use string) string {
	if use == "schedule" {
		return "service"
	}
	return "schedule"
}

// requireElevation fails unless this is an elevated prompt.
func (a *app) requireElevation() error {
	elevated := tokenElevated
	if a.isElevated != nil {
		elevated = a.isElevated
	}
	if !elevated() {
		return errNotElevated
	}
	return nil
}

// logFilePath is the log file the registered `run` writes.
func (a *app) logFilePath() string {
	if a.cfg.Log.File != "" {
		return a.cfg.Log.File
	}
	return a.cfg.DefaultLogFile()
}

// launchSpec builds what to run: this program, with this config file and a log file.
func (a *app) launchSpec(user string, highest bool) (launcher.Spec, error) {
	if strings.TrimSpace(user) == "" {
		return launcher.Spec{}, errors.New("--user is required")
	}
	if a.configFile == "" {
		return launcher.Spec{}, fmt.Errorf("there is no config file to run from, and an unattended run needs one: create it with `%s config init`, then pass --config <path>", appName)
	}
	cfgPath, err := filepath.Abs(a.configFile)
	if err != nil {
		return launcher.Spec{}, fmt.Errorf("resolve the config path: %w", err)
	}
	exe := os.Executable
	if a.executable != nil {
		exe = a.executable
	}
	self, err := exe()
	if err != nil {
		return launcher.Spec{}, fmt.Errorf("find this program: %w", err)
	}
	args := []string{"--config", cfgPath}
	if a.logLevel != "" && a.logLevel != "info" {
		args = append(args, "--log-level", a.logLevel)
	}
	args = append(args, "run", "--log-file", a.logFilePath())
	return launcher.Spec{
		Exe:               self,
		Args:              args,
		WorkDir:           a.cfg.DataDir,
		Description:       launcher.Description,
		User:              user,
		HighestPrivileges: highest,
	}, nil
}

func (a *app) sidOf(account string) (string, error) {
	if a.accountSID != nil {
		return a.accountSID(account)
	}
	return winacl.AccountSID(account)
}

func (a *app) ownSID() (string, error) {
	if a.currentSID != nil {
		return a.currentSID()
	}
	return winacl.CurrentUserSID()
}

// readiness runs the checks that must pass before a launcher is registered or
// started, prints every result, and fails if any check failed. verb is what
// did not happen ("registered" or "started"), for the error message.
func (a *app) readiness(ctx context.Context, out io.Writer, user, verb string, right doctor.LogonRight) error {
	cfg := a.cfg
	env := a.doctorEnv(a.newDriver(cfg))

	// Checks that read the token, the tool cache and xget only make sense as the
	// account that owns them; everything else gives the same answer for anyone.
	target, targetErr := a.sidOf(user)
	me, meErr := a.ownSID()
	ownAccount := targetErr == nil && meErr == nil && strings.EqualFold(target, me)

	var checks []doctor.Check
	if ownAccount {
		checks = doctor.Checks(env)
	} else {
		checks = doctor.HostChecks(env)
	}
	describe := winacl.Describe
	if a.describeACL != nil {
		describe = a.describeACL
	}
	checks = doctor.WithoutWSBRun(env, checks)
	checks = append(checks, doctor.AccountChecks(env, user, a.sidOf, describe)...)
	// These only ever warn: the rights policy and another account's files cannot
	// always be read from here, and a wrong FAIL would block a working setup.
	checks = append(checks, doctor.LogonRightCheck(env, user, a.sidOf, right))
	if !ownAccount {
		checks = append(checks, doctor.OtherAccountChecks(env, user)...)
	}

	results := doctor.RunAll(ctx, checks)
	doctor.Print(out, results)
	if !ownAccount {
		_, _ = fmt.Fprintf(out, "Not checked from this account: the API token's contents, Forgejo access, the tool cache's contents and xget belong to %s.\n"+
			"Run `%s doctor` as %s to check them.\n", user, appName, user)
	}
	_, _ = fmt.Fprintf(out, "Not run here: `wsb` itself. It appears not to work from an elevated prompt, so run `%s doctor --smoke` from a normal prompt as %s.\n", appName, user)
	if doctor.Failed(results) {
		return fmt.Errorf("the host is not ready: fix the FAIL lines above; nothing was %s", verb)
	}
	return nil
}

// readPassword reads the account's password from standard input or a prompt.
func (a *app) readPassword(cmd *cobra.Command, fromStdin bool, user string) (string, error) {
	var pw string
	if fromStdin {
		line, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
		if err != nil && (!errors.Is(err, io.EOF) || line == "") {
			return "", fmt.Errorf("read the password from standard input: %w", err)
		}
		pw = strings.TrimRight(line, "\r\n")
	} else {
		prompt := promptConsolePassword
		if a.promptPassword != nil {
			prompt = a.promptPassword
		}
		var err error
		if pw, err = prompt(cmd.ErrOrStderr(), "Password for "+user+": "); err != nil {
			return "", err
		}
	}
	if pw == "" {
		return "", errors.New("the password is empty")
	}
	return pw, nil
}
