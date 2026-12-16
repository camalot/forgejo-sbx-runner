package cli

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/camalot/forgejo-sbx-runner/internal/supervisor"
)

func newRunCommand(a *app) *cobra.Command {
	var noCleanup bool

	cmd := &cobra.Command{
		Use:   "run",
		Short: "Run jobs in disposable sandboxes until stopped",
		Long: "Run the supervisor loop: for each cycle, create an ephemeral runner in Forgejo, boot a\n" +
			"Windows Sandbox that runs one job, then destroy the sandbox. It runs until interrupted\n" +
			"(Ctrl+C or a termination signal), finishing the teardown of the current cycle first.\n\n" +
			"At startup it stops any sandbox left over from a crash and deletes leftover run directories,\n" +
			"because Windows Sandbox allows one instance per host. That includes a sandbox started by hand;\n" +
			"pass --no-cleanup to refuse instead. Run `" + appName + " register` first; it creates the default tools.yml and downloads the tools if they are missing.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return runSupervisor(ctx, a, cmd.ErrOrStderr(), noCleanup)
		},
	}
	cmd.Flags().BoolVar(&noCleanup, "no-cleanup", false, "do not stop leftover sandboxes at startup; fail if one is running")
	return cmd
}

// runSupervisor wires the backends together and runs the supervisor until ctx ends.
func runSupervisor(ctx context.Context, a *app, logOut io.Writer, noCleanup bool) error {
	cfg := a.cfg
	log, err := newLogger(logOut, a.logLevel)
	if err != nil {
		return err
	}
	// Preflight: each step either fixes itself or says exactly what to run.
	if err := checkConfigPresent(a); err != nil {
		return err
	}
	if err := cfg.ValidateForRun(); err != nil {
		return err
	}
	token, err := loadToken(cfg)
	if err != nil {
		return err
	}
	if err := ensureToolsManifest(cfg, log); err != nil {
		return err
	}
	client, err := newForgejoClient(cfg, token)
	if err != nil {
		return err
	}
	version, err := client.CheckVersion(ctx)
	if err != nil {
		return fmt.Errorf("check Forgejo at %s: %w", cfg.Forgejo.Instance, err)
	}
	if err := client.VerifyAccess(ctx); err != nil {
		return fmt.Errorf("verify the API token (scope %s): %w", describeScope(cfg), explainTokenError(err))
	}
	if err := ensureToolCache(ctx, a, log); err != nil {
		return err
	}

	prov, err := a.newProvisioner(cfg)
	if err != nil {
		return err
	}
	drv := a.newDriver(cfg)

	if !noCleanup {
		res, err := supervisor.Cleanup(ctx, drv, cfg.RunsDir(), false)
		if err != nil {
			return fmt.Errorf("startup cleanup: %w", err)
		}
		if !res.Empty() {
			log.Warn("cleaned up after a previous run", "sandboxes", res.Sandboxes, "run_dirs", len(res.RunDirs))
		}
	}

	log.Info("starting", "forgejo", cfg.Forgejo.Instance, "forgejo_version", version, "scope", describeScope(cfg), "labels", cfg.Forgejo.Labels,
		"boot_timeout", cfg.Timeouts.Boot, "max_idle", cfg.Timeouts.MaxIdle, "job_timeout", cfg.Timeouts.Job)
	log.Info("each cycle: register a runner, boot a sandbox, install the tools, then wait for a job; the runner is online only once the tools are installed")
	sup := supervisor.New(drv, client, prov, supervisor.Options{Timeouts: cfg.Timeouts, Logger: log})
	if err := sup.Run(ctx); err != nil {
		return err
	}
	log.Info("stopped")
	return nil
}

// newLogger builds a text logger on w at the named level.
func newLogger(w io.Writer, level string) (*slog.Logger, error) {
	var l slog.Level
	if err := l.UnmarshalText([]byte(strings.ToLower(level))); err != nil {
		return nil, fmt.Errorf("invalid --log-level %q: use debug, info, warn or error", level)
	}
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: l})), nil
}
