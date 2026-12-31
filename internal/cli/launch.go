package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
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

func newScheduleCommand(a *app) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "schedule",
		Short: "Run sbx-runner unattended as a Scheduled Task",
		Long: "Register `" + appName + " run` as a Scheduled Task that runs in an account's interactive session: it starts when\n" +
			"that account logs on (after 30 seconds) and only runs while the account stays logged on. It runs with no\n" +
			"time limit and limited privileges, restarts 3 times a minute apart if it fails, and never starts a second\n" +
			"instance. Every verb except status needs an elevated prompt.\n\n" +
			"Windows Sandbox does not start without an interactive session, so there is no Windows service and no way\n" +
			"to run with nobody logged on. For a host that must work after a reboot, keep the account logged on, for\n" +
			"example with automatic logon (docs/setup.md).",
		Args: cobra.NoArgs,
	}
	cmd.AddCommand(scheduleRegisterCommand(a), scheduleUnregisterCommand(a), scheduleStartCommand(a), scheduleStopCommand(a), scheduleStatusCommand(a))
	return cmd
}

func scheduleRegisterCommand(a *app) *cobra.Command {
	var account string
	cmd := &cobra.Command{
		Use:   "register",
		Short: "Register `run` to start when an account logs on",
		Long: "Check that the host and the account are ready, then register `" + appName + " run --config <this config>`\n" +
			"to run as --user (default: the account running this command) while that account is logged on. If a check\n" +
			"fails nothing is registered, and every failed check is listed. No password is asked for or stored.\n\n" +
			"`" + appName + " run` takes a host-wide lock, so a second copy started by hand exits instead of killing the\n" +
			"first one's sandbox.\n\n" +
			"The API token, tool cache and Forgejo access belong to the account that ran `" + appName + " register`, so\n" +
			"they are checked here only when you run this command as that account; otherwise run `" + appName + " doctor`\n" +
			"as --user.",
		Example: "  " + appName + " --config C:\\ProgramData\\sbx-runner\\sbx-runner.yml schedule register --user .\\sbx-runner",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := a.requireElevation(); err != nil {
				return err
			}
			if err := a.cfg.ValidateForRun(); err != nil {
				return err
			}
			task := a.task()
			ctx, out := cmd.Context(), cmd.OutOrStdout()

			if st, err := task.Status(ctx); err != nil {
				return err
			} else if st.Registered {
				return fmt.Errorf("the %s is already registered: `%s schedule unregister` it first to change it", task.Kind(), appName)
			}

			if strings.TrimSpace(account) == "" {
				current := currentUserName
				if a.currentUser != nil {
					current = a.currentUser
				}
				name, err := current()
				if err != nil {
					return fmt.Errorf("find the current account (or pass --user): %w", err)
				}
				account = name
			}
			spec, err := a.launchSpec(account)
			if err != nil {
				return err
			}
			if err := a.readiness(ctx, out, account, "registered"); err != nil {
				return err
			}
			if err := task.Register(ctx, spec); err != nil {
				return err
			}

			_, _ = fmt.Fprintf(out, "Registered the %s %q to run as %s.\n  Runs:     %s %s\n  Log file: %s\n", task.Kind(), launcher.TaskName, account,
				spec.Exe, launcher.CommandLine(spec.Args), a.logFilePath())
			_, _ = fmt.Fprintf(out, "It runs only while %s is logged on, and starts at that account's next logon.\n"+
				"If the account is logged on now, `%s schedule start` starts it; check it with `%s health`.\n", account, appName, appName)
			return nil
		},
	}
	cmd.Flags().StringVar(&account, "user", "", "the account to run as, as .\\name or DOMAIN\\name (default: the current account)")
	return cmd
}

// checkLogonType refuses a task that cannot start a sandbox, such as one
// registered with a stored password by an earlier version.
func checkLogonType(st launcher.Status) error {
	if st.LogonType == "" || st.LogonType == launcher.LogonInteractive {
		return nil
	}
	return fmt.Errorf("the task has logon type %s and Windows Sandbox cannot start without an interactive session: "+
		"run `%s schedule unregister`, then `%s schedule register` again", st.LogonType, appName, appName)
}

func scheduleStartCommand(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "start",
		Short: "Start it now",
		Long: "Run the same readiness checks as `register`, then start the task and wait to see it running. The task's\n" +
			"account has to be logged on.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := a.requireElevation(); err != nil {
				return err
			}
			task := a.task()
			ctx, out := cmd.Context(), cmd.OutOrStdout()
			st, err := task.Status(ctx)
			if err != nil {
				return err
			}
			if !st.Registered {
				return fmt.Errorf("the %s is not registered: run `%s schedule register` first", task.Kind(), appName)
			}
			if err := checkLogonType(st); err != nil {
				return err
			}
			if st.Running {
				_, _ = fmt.Fprintf(out, "The %s is already running.\n", task.Kind())
				return nil
			}
			if err := a.readiness(ctx, out, st.User, "started"); err != nil {
				return err
			}
			if err := task.Start(ctx); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(out, "Started the %s. Check it with `%s health`; the log is %s.\n", task.Kind(), appName, a.logFilePath())
			return nil
		},
	}
}

func scheduleStopCommand(a *app) *cobra.Command {
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "stop",
		Short: "Stop it, after the current teardown",
		Long: "Ask `run` to stop the way Ctrl+C does: it finishes tearing down the current sandbox and deletes its Forgejo\n" +
			"runner first. Waits up to --timeout; a task still running after that is terminated, which can leave a\n" +
			"sandbox behind (`" + appName + " cleanup` removes it).",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := a.requireElevation(); err != nil {
				return err
			}
			task := a.task()
			ctx, out := cmd.Context(), cmd.OutOrStdout()
			st, err := task.Status(ctx)
			if err != nil {
				return err
			}
			switch {
			case !st.Registered:
				return fmt.Errorf("the %s is not registered", task.Kind())
			case !st.Running:
				_, _ = fmt.Fprintf(out, "The %s is not running.\n", task.Kind())
				return nil
			}
			_, _ = fmt.Fprintf(out, "Stopping the %s; waiting up to %s for the teardown...\n", task.Kind(), timeout)
			forced, err := task.Stop(ctx, timeout)
			if err != nil {
				return err
			}
			if forced {
				_, _ = fmt.Fprintf(out, "The runner did not stop in time and was terminated. Run `%s cleanup` if a sandbox is left.\n", appName)
				return nil
			}
			_, _ = fmt.Fprintf(out, "Stopped the %s.\n", task.Kind())
			return nil
		},
	}
	cmd.Flags().DurationVar(&timeout, "timeout", stopTimeout, "how long to wait for the teardown before terminating it")
	return cmd
}

func scheduleUnregisterCommand(a *app) *cobra.Command {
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
			task := a.task()
			ctx, out := cmd.Context(), cmd.OutOrStdout()
			st, err := task.Status(ctx)
			if err != nil {
				return err
			}
			if !st.Registered {
				return fmt.Errorf("the %s is not registered", task.Kind())
			}
			if st.Running {
				_, _ = fmt.Fprintf(out, "Stopping the %s first; waiting up to %s for the teardown...\n", task.Kind(), timeout)
				forced, err := task.Stop(ctx, timeout)
				if err != nil {
					return fmt.Errorf("%w (nothing was unregistered)", err)
				}
				if forced {
					_, _ = fmt.Fprintf(out, "It did not stop in time and was terminated; run `%s cleanup` if a sandbox is left.\n", appName)
				}
			}
			if err := task.Unregister(ctx); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(out, "Unregistered the %s.\n", task.Kind())
			return nil
		},
	}
	cmd.Flags().DurationVar(&timeout, "timeout", stopTimeout, "how long to wait for the teardown before terminating it")
	return cmd
}

func scheduleStatusCommand(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show whether it is registered, running and how it last ended",
		Long: "Show the registration, the state, the account and how the last run ended. It needs no elevation. Not being\n" +
			"registered is reported, not an error. For whether the runner is working, use `" + appName + " health`.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			task := a.task()
			st, err := task.Status(cmd.Context())
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if !st.Registered {
				_, _ = fmt.Fprintf(out, "The %s %q is not registered. Register it with `%s schedule register`.\n", task.Kind(), launcher.TaskName, appName)
				return nil
			}
			_, _ = fmt.Fprintf(out, "The %s %q is registered.\n", task.Kind(), launcher.TaskName)
			_, _ = fmt.Fprintf(out, "%-12s%s\n%-12s%s\n", "State:", st.State, "Account:", st.User)
			if !st.LastRun.IsZero() {
				_, _ = fmt.Fprintf(out, "%-12s%s (%s ago)\n", "Last start:", st.LastRun.Local().Format("2006-01-02 15:04:05"), ago(time.Now(), st.LastRun))
			}
			if st.LastResult != "" {
				_, _ = fmt.Fprintf(out, "%-12s%s\n", "Last result:", st.LastResult)
			}
			if err := checkLogonType(st); err != nil {
				_, _ = fmt.Fprintf(out, "Warning: %v.\n", err)
			}
			return nil
		},
	}
}

// currentUserName is the running account as DOMAIN\name.
func currentUserName() (string, error) {
	u, err := user.Current()
	if err != nil {
		return "", err
	}
	return u.Username, nil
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
func (a *app) launchSpec(account string) (launcher.Spec, error) {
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
		Exe:         self,
		Args:        args,
		WorkDir:     a.cfg.DataDir,
		Description: launcher.Description,
		User:        account,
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

// readiness runs the checks that must pass before the task is registered or
// started, prints every result, and fails if any check failed. verb is what
// did not happen ("registered" or "started"), for the error message.
func (a *app) readiness(ctx context.Context, out io.Writer, user, verb string) error {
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
	// These only ever warn: another account's files cannot always be read from
	// here, and a wrong FAIL would block a working setup.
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
