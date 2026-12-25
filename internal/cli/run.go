package cli

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/camalot/forgejo-sbx-runner/internal/health"
	"github.com/camalot/forgejo-sbx-runner/internal/launcher"
	"github.com/camalot/forgejo-sbx-runner/internal/logfile"
	"github.com/camalot/forgejo-sbx-runner/internal/metrics"
	"github.com/camalot/forgejo-sbx-runner/internal/supervisor"
)

func newRunCommand(a *app) *cobra.Command {
	var (
		noCleanup bool
		logFile   string
	)

	cmd := &cobra.Command{
		Use:   "run",
		Short: "Run jobs in disposable sandboxes until stopped",
		Long: "Run the supervisor loop: for each cycle, create an ephemeral runner in Forgejo, boot a\n" +
			"Windows Sandbox that runs one job, then destroy the sandbox. It runs until interrupted\n" +
			"(Ctrl+C, a termination signal, `" + appName + " schedule stop` or a service stop), finishing the\n" +
			"teardown of the current cycle first.\n\n" +
			"Only one run is allowed per host. If another is already active, this one says so and exits 0\n" +
			"(so a Scheduled Task or service does not restart it).\n\n" +
			"At startup it stops any sandbox left over from a crash and deletes leftover run directories,\n" +
			"because Windows Sandbox allows one instance per host. That includes a sandbox started by hand;\n" +
			"pass --no-cleanup to refuse instead. Run `" + appName + " register` first; it creates the default tools.yml and downloads the tools if they are missing.\n\n" +
			"While it runs it keeps <data_dir>\\health.json current (read it with `" + appName + " health`) and, when\n" +
			"health.listen is set, serves GET /healthz on that loopback address and, when metrics.listen is set, Prometheus metrics on GET /metrics. --log-file (or log.file) also\n" +
			"writes the log to a size-rotated file; a Scheduled Task or service has no console, so\n" +
			"`schedule register` and `service register` set it.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			opts := runOptions{noCleanup: noCleanup, logFile: logFile}

			if a.underServiceManager() {
				// The Service Control Manager has no console: log to the file only, and
				// let a stop request end the run the way Ctrl+C does.
				opts.service = true
				return a.serviceRunner()(launcher.ServiceName, func(svcCtx context.Context) error {
					return runSupervisor(svcCtx, a, io.Discard, opts)
				})
			}
			return runSupervisor(ctx, a, cmd.ErrOrStderr(), opts)
		},
	}
	cmd.Flags().BoolVar(&noCleanup, "no-cleanup", false, "do not stop leftover sandboxes at startup; fail if one is running")
	cmd.Flags().StringVar(&logFile, "log-file", "", "also write the log to this rotated file (default: log.file; the service uses <data_dir>\\logs\\sbx-runner.log)")
	return cmd
}

// runOptions are the per-invocation settings of runSupervisor.
type runOptions struct {
	noCleanup bool
	logFile   string // --log-file; overrides log.file
	service   bool   // started by the Service Control Manager
}

// runSupervisor wires the backends together and runs the supervisor until ctx ends.
func runSupervisor(ctx context.Context, a *app, logOut io.Writer, opts runOptions) (err error) {
	cfg := a.cfg
	path := opts.logFile
	if path == "" {
		path = cfg.Log.File
	}
	if path == "" && opts.service {
		path = cfg.DefaultLogFile()
	}
	log, closeLog, err := newRunLogger(logOut, a.logLevel, path, cfg.Log.MaxSizeMB, cfg.Log.MaxFiles)
	if err != nil {
		return err
	}
	defer closeLog()
	if path != "" {
		// Nobody reads stderr when there is no console, so a failure must reach the file.
		defer func() {
			if err != nil {
				log.Error("run failed", "error", err)
			}
		}()
	}

	// One run per host. Exit 0 so the restart-on-failure settings do not fire.
	release, acquired, err := a.acquireRunLock()
	if err != nil {
		return err
	}
	if !acquired {
		log.Info("another sbx-runner run is already active on this host; exiting")
		return nil
	}
	defer release()

	ctx, cancel, err := a.watchStopSignal(ctx)
	if err != nil {
		return err
	}
	defer cancel()

	rec := health.NewRecorder(cfg.HealthFile(), version, os.Getpid())
	rec.OnWriteError = func(err error) { log.Warn("cannot write the health file", "path", cfg.HealthFile(), "error", err) }
	_ = rec.Flush()
	defer rec.StateChanged(supervisor.StateStopped)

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
	forgejoVersion, err := client.CheckVersion(ctx)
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
	if h, ok := drv.(interface{ OnReap(func([]int)) }); ok {
		h.OnReap(func(pids []int) {
			log.Warn("ended leftover Windows Sandbox server processes after a refused start", "pids", pids)
		})
	}

	// Serve health before the first cycle so a port that is already taken fails now.
	// These keep going through the teardown after a stop request, so they do not end with ctx.
	bg, stopBackground := context.WithCancel(context.WithoutCancel(ctx))
	var wg sync.WaitGroup
	defer func() { stopBackground(); wg.Wait() }()
	wg.Add(1)
	go func() { defer wg.Done(); rec.Run(bg, health.RefreshInterval) }()
	if cfg.Health.Listen != "" {
		ln, err := health.Listen(cfg.Health.Listen)
		if err != nil {
			return err
		}
		log.Info("serving health checks", "url", "http://"+ln.Addr().String()+"/healthz")
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := health.Serve(bg, ln, health.Handler(rec.Snapshot, 0)); err != nil {
				log.Warn("the health endpoint stopped", "error", err)
			}
		}()
	}

	observers := supervisor.Observers{rec}
	if cfg.Metrics.Listen != "" {
		col := metrics.New(version, metrics.Identity{Name: cfg.Forgejo.Name, Labels: cfg.Forgejo.Labels})
		observers = append(observers, col)
		ln, err := net.Listen("tcp", cfg.Metrics.Listen)
		if err != nil {
			return fmt.Errorf("listen for metrics on %s: %w", cfg.Metrics.Listen, err)
		}
		log.Info("serving metrics", "url", "http://"+ln.Addr().String()+"/metrics")
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := health.Serve(bg, ln, col.Handler()); err != nil {
				log.Warn("the metrics endpoint stopped", "error", err)
			}
		}()
	}

	if !opts.noCleanup {
		res, err := supervisor.Cleanup(ctx, drv, cfg.RunsDir(), false)
		if err != nil {
			return fmt.Errorf("startup cleanup: %w", err)
		}
		if !res.Empty() {
			log.Warn("cleaned up after a previous run", "sandboxes", res.Sandboxes, "run_dirs", len(res.RunDirs))
		}
		// This run holds the host-wide lock, so no other supervisor here has a live runner of this name.
		orphans, err := supervisor.CleanupRunners(ctx, client, false)
		for _, r := range orphans {
			log.Warn("deleted an orphaned Forgejo runner from a previous run", "id", r.ID, "uuid", r.UUID, "status", r.Status)
		}
		if err != nil {
			log.Warn("could not remove orphaned Forgejo runners; `"+appName+" cleanup` retries", "error", err)
		}
	}

	log.Info("starting", "forgejo", cfg.Forgejo.Instance, "forgejo_version", forgejoVersion, "scope", describeScope(cfg), "labels", cfg.Forgejo.Labels,
		"boot_timeout", cfg.Timeouts.Boot, "max_idle", cfg.Timeouts.MaxIdle, "job_timeout", cfg.Timeouts.Job)
	log.Info("each cycle: register a runner, boot a sandbox, install the tools, then wait for a job; the runner is online only once the tools are installed")
	sup := supervisor.New(drv, client, prov, supervisor.Options{Timeouts: cfg.Timeouts, Logger: log, Observer: observers})
	if err := sup.Run(ctx); err != nil {
		return err
	}
	log.Info("stopped")
	return nil
}

// newRunLogger builds a text logger at the named level. It writes to w and, when
// path is set, to a size-rotated file too. The returned function closes the file.
func newRunLogger(w io.Writer, level, path string, maxSizeMB, maxFiles int) (*slog.Logger, func(), error) {
	var l slog.Level
	if err := l.UnmarshalText([]byte(strings.ToLower(level))); err != nil {
		return nil, nil, fmt.Errorf("invalid --log-level %q: use debug, info, warn or error", level)
	}
	closeLog := func() {}
	if path != "" {
		f, err := logfile.Open(path, int64(maxSizeMB)<<20, maxFiles)
		if err != nil {
			return nil, nil, err
		}
		// The file goes first: io.MultiWriter stops at the first error, and a
		// service's standard error is not writable.
		w = io.MultiWriter(f, w)
		closeLog = func() { _ = f.Close() }
	}
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: l})), closeLog, nil
}
