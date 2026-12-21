// Package supervisor runs the per-job sandbox lifecycle state machine, timeouts, backoff and signal handling.
package supervisor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/camalot/forgejo-sbx-runner/internal/config"
	"github.com/camalot/forgejo-sbx-runner/internal/forgejo"
	"github.com/camalot/forgejo-sbx-runner/internal/provision"
	"github.com/camalot/forgejo-sbx-runner/internal/sandbox"
)

// Outcome says how a cycle ended.
type Outcome int

const (
	// OutcomeJob means a job was picked up and the guest process exited.
	// ExitCode carries the guest exit code; a failing job is still OutcomeJob.
	OutcomeJob Outcome = iota
	// OutcomeIdleTimeout means no job arrived within timeouts.max_idle. This is
	// routine: the sandbox is recycled and a fresh runner is registered.
	OutcomeIdleTimeout
	// OutcomeJobTimeout means a picked-up job exceeded timeouts.job and was killed.
	OutcomeJobTimeout
	// OutcomeFailed means the cycle failed before a job was picked up, or an
	// infrastructure step failed. Err says which.
	OutcomeFailed
	// OutcomeCanceled means the supervisor's context ended during the cycle.
	OutcomeCanceled
)

func (o Outcome) String() string {
	switch o {
	case OutcomeJob:
		return "job"
	case OutcomeIdleTimeout:
		return "idle-timeout"
	case OutcomeJobTimeout:
		return "job-timeout"
	case OutcomeFailed:
		return "failed"
	case OutcomeCanceled:
		return "canceled"
	default:
		return fmt.Sprintf("Outcome(%d)", int(o))
	}
}

// State is what the supervisor is doing right now. It is reported to an Observer
// so the health file can say, for example, that a sandbox is waiting for a job.
type State string

// The states, in the order a cycle visits them.
const (
	StateRegistering State = "registering"     // creating the ephemeral runner in Forgejo
	StateBooting     State = "booting"         // preparing the run directory and starting the sandbox
	StateWaiting     State = "waiting-for-job" // sandbox is up; tools are installing, then the runner polls
	StateRunningJob  State = "running-job"     // a job was picked up
	StateTearingDown State = "tearing-down"    // stopping the sandbox and deleting the runner
	StateBackingOff  State = "backing-off"     // waiting after a failed cycle
	StateStopped     State = "stopped"         // Run has returned
)

// Observer is told about the supervisor's progress. Calls come from the
// goroutine running the cycle and must not block for long.
type Observer interface {
	StateChanged(State)
	// CycleFinished is called after teardown, once per cycle.
	CycleFinished(CycleResult)
}

// CycleResult is the result of one REGISTER -> BOOT -> RUN -> TEARDOWN cycle.
type CycleResult struct {
	Outcome     Outcome
	JobPickedUp bool
	ExitCode    int   // guest exit code; meaningful when Outcome is OutcomeJob
	Err         error // why the cycle failed; set for OutcomeFailed
	TeardownErr error // problems cleaning up; the host may be left unclean
	// BootstrapSeconds is how long the guest's bootstrap took, as the guest
	// reported it; nil when it did not.
	BootstrapSeconds *float64
}

// NeedsBackoff reports whether the next cycle should wait. Failures before a
// job was picked up and any teardown problem back off; a cycle that ran a job
// to completion, or recycled an idle sandbox, does not, whatever the job's
// exit code.
func (r CycleResult) NeedsBackoff() bool {
	return r.Outcome == OutcomeFailed || r.TeardownErr != nil
}

// Options tunes a Supervisor. Zero values select the defaults noted.
type Options struct {
	Timeouts        config.TimeoutConfig
	PollInterval    time.Duration // how often to check for job pick-up; default 2s
	BackoffMin      time.Duration // first wait after a failed cycle; default 5s
	BackoffMax      time.Duration // cap on the wait; default 5m
	TeardownTimeout time.Duration // bound on cleanup after a cycle; default 2m
	Heartbeat       time.Duration // how often to say it is still waiting; default 30s
	Logger          *slog.Logger  // default: discard
	Observer        Observer      // default: none
	// Sleep waits for d or until ctx ends, returning ctx's error in that case.
	// Tests replace it; the default uses a real timer.
	Sleep func(ctx context.Context, d time.Duration) error
}

// Supervisor drives sandbox cycles one at a time.
type Supervisor struct {
	drv  sandbox.Driver
	reg  forgejo.Registrar
	prov provision.Provisioner
	opt  Options
	log  *slog.Logger
}

// New returns a Supervisor over the given backends.
func New(drv sandbox.Driver, reg forgejo.Registrar, prov provision.Provisioner, opt Options) *Supervisor {
	if opt.PollInterval <= 0 {
		opt.PollInterval = 2 * time.Second
	}
	if opt.BackoffMin <= 0 {
		opt.BackoffMin = 5 * time.Second
	}
	if opt.BackoffMax < opt.BackoffMin {
		opt.BackoffMax = max(5*time.Minute, opt.BackoffMin)
	}
	if opt.TeardownTimeout <= 0 {
		opt.TeardownTimeout = 2 * time.Minute
	}
	if opt.Heartbeat <= 0 {
		opt.Heartbeat = 30 * time.Second
	}
	if opt.Sleep == nil {
		opt.Sleep = sleep
	}
	log := opt.Logger
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Supervisor{drv: drv, reg: reg, prov: prov, opt: opt, log: log}
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Run runs cycles until ctx ends, backing off after failures. It returns an
// error only if the preflight check fails; cancelling ctx is a clean stop and
// returns nil after the current cycle has been torn down.
func (s *Supervisor) Run(ctx context.Context) error {
	defer s.state(StateStopped)
	if err := s.drv.Preflight(ctx); err != nil {
		return fmt.Errorf("preflight: %w", err)
	}

	b := newBackoff(s.opt.BackoffMin, s.opt.BackoffMax)
	for ctx.Err() == nil {
		res := s.Cycle(ctx)
		if res.Outcome == OutcomeCanceled {
			return nil
		}
		if !res.NeedsBackoff() {
			b.reset()
			continue
		}
		d := b.next()
		s.state(StateBackingOff)
		s.log.Warn("cycle failed; backing off", "wait", d, "outcome", res.Outcome.String(), "error", errors.Join(res.Err, res.TeardownErr))
		if err := s.opt.Sleep(ctx, d); err != nil {
			return nil
		}
	}
	return nil
}

// cycleState records what a cycle created so teardown knows what to undo.
type cycleState struct {
	prepared bool
	run      provision.Run
	handle   sandbox.Handle
	// bootstrapSeconds is read from the guest's report during teardown.
	bootstrapSeconds *float64
}

// Cycle runs one full cycle. Teardown always runs, with a fresh context so it
// still happens when ctx has been cancelled.
func (s *Supervisor) Cycle(ctx context.Context) CycleResult {
	s.state(StateRegistering)
	runner, err := s.reg.Register(ctx)
	if err != nil {
		res := s.fail(ctx, fmt.Errorf("register: %w", err))
		s.finished(res)
		return res
	}
	log := s.log.With("runner", runner.UUID)
	log.Info("registered ephemeral runner", "id", runner.ID)

	var st cycleState
	res := s.execute(ctx, runner, &st)
	s.state(StateTearingDown)
	res.TeardownErr = s.teardown(ctx, runner, &st)
	res.BootstrapSeconds = st.bootstrapSeconds

	attrs := []any{"outcome", res.Outcome.String(), "job_picked_up", res.JobPickedUp, "exit_code", res.ExitCode}
	if res.Err != nil {
		attrs = append(attrs, "error", res.Err)
	}
	if res.TeardownErr != nil {
		attrs = append(attrs, "teardown_error", res.TeardownErr)
	}
	log.Info("cycle finished", attrs...)
	s.finished(res)
	return res
}

// state and finished tell the observer, if there is one.
func (s *Supervisor) state(st State) {
	if s.opt.Observer != nil {
		s.opt.Observer.StateChanged(st)
	}
}

func (s *Supervisor) finished(res CycleResult) {
	if s.opt.Observer != nil {
		s.opt.Observer.CycleFinished(res)
	}
}

// fail builds a failed result, or a canceled one when ctx has ended.
func (s *Supervisor) fail(ctx context.Context, err error) CycleResult {
	if ctx.Err() != nil {
		return CycleResult{Outcome: OutcomeCanceled, Err: err}
	}
	return CycleResult{Outcome: OutcomeFailed, Err: err}
}

// execute runs PREPARE, BOOT and RUN for an already-registered runner.
func (s *Supervisor) execute(ctx context.Context, runner forgejo.Runner, st *cycleState) CycleResult {
	s.state(StateBooting)
	run, err := s.prov.Prepare(ctx, runner)
	if err != nil {
		return s.fail(ctx, fmt.Errorf("prepare: %w", err))
	}
	st.prepared, st.run = true, run
	s.log.Debug("prepared run directory", "runner", runner.UUID, "dir", run.Dir)

	s.log.Info("booting sandbox", "runner", runner.UUID, "boot_timeout", s.opt.Timeouts.Boot)
	started := time.Now()
	bootCtx, cancel := context.WithTimeout(ctx, s.opt.Timeouts.Boot)
	h, err := s.drv.Start(bootCtx, sandbox.Spec{ConfigXML: run.ConfigXML})
	cancel()
	st.handle = h // may be set even when Start fails, so teardown stops it
	if err != nil {
		return s.fail(ctx, fmt.Errorf("boot: %w", err))
	}
	s.log.Info("sandbox ready", "runner", runner.UUID, "sandbox", h.ID, "boot", time.Since(started).Round(100*time.Millisecond))

	return s.wait(ctx, st)
}

type execResult struct {
	code int
	err  error
}

// wait runs the guest command and enforces the two deadlines of §4.3:
// max_idle until a job is picked up, then job once it is.
func (s *Supervisor) wait(ctx context.Context, st *cycleState) CycleResult {
	s.state(StateWaiting)
	execCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	done := make(chan execResult, 1) // buffered so a late Exec never blocks
	go func() {
		code, err := s.drv.Exec(execCtx, st.handle, st.run.Command)
		done <- execResult{code, err}
	}()

	poll := time.NewTicker(s.opt.PollInterval)
	defer poll.Stop()
	beat := time.NewTicker(s.opt.Heartbeat)
	defer beat.Stop()
	began := time.Now()
	progress := newProgress(s.log, s.prov, st.run)
	defer progress.flush(ctx)
	idle := time.NewTimer(s.opt.Timeouts.MaxIdle)
	defer idle.Stop()
	var jobDeadline <-chan time.Time
	pickedUp := false

	// stop kills the host-side exec and waits, bounded, for it to return.
	stop := func(o Outcome) CycleResult {
		cancel()
		s.drain(done)
		return CycleResult{Outcome: o, JobPickedUp: pickedUp}
	}

	for {
		select {
		case d := <-done:
			if !pickedUp {
				// The job may have started and finished between polls.
				pickedUp = s.checkPickedUp(ctx, st.run)
			}
			return s.exitResult(ctx, d, pickedUp)

		case <-poll.C:
			progress.flush(ctx)
			if pickedUp {
				continue
			}
			if s.checkPickedUp(ctx, st.run) {
				pickedUp = true
				s.state(StateRunningJob)
				idle.Stop()
				jobDeadline = time.After(s.opt.Timeouts.Job)
				s.log.Info("job picked up", "sandbox", st.handle.ID, "after", time.Since(began).Round(time.Second), "job_timeout", s.opt.Timeouts.Job)
			}

		case <-beat.C:
			state := "waiting for a job"
			if pickedUp {
				state = "running a job"
			}
			s.log.Info("still "+state, "sandbox", st.handle.ID, "elapsed", time.Since(began).Round(time.Second), "last_guest_line", progress.last)

		case <-idle.C:
			return stop(OutcomeIdleTimeout)

		case <-jobDeadline:
			return stop(OutcomeJobTimeout)

		case <-ctx.Done():
			return stop(OutcomeCanceled)
		}
	}
}

// noTaskMarker is part of the line forgejo-runner logs for each poll that
// returns no job. Upstream's wording is not a stable interface; if it changes
// the lines simply appear at info level again.
const noTaskMarker = "received no task"

// progress copies the guest's logs into the supervisor's log as they grow, so
// the operator can see what the sandbox is doing. It does nothing when the
// provisioner cannot read logs.
type progress struct {
	log     *slog.Logger
	reader  provision.LogReader
	run     provision.Run
	offsets map[string]int64
	last    string // most recent line, for the heartbeat
}

func newProgress(log *slog.Logger, prov provision.Provisioner, run provision.Run) *progress {
	p := &progress{log: log, run: run, offsets: map[string]int64{}}
	p.reader, _ = prov.(provision.LogReader)
	return p
}

func (p *progress) flush(ctx context.Context) {
	if p.reader == nil {
		return
	}
	lines, err := p.reader.ReadGuestLogs(ctx, p.run, p.offsets)
	if err != nil {
		p.log.Debug("read guest logs failed", "error", err)
		return
	}
	for _, l := range lines {
		// The runner polls every two seconds and logs each empty poll. That is
		// not progress, so keep it out of the default log; the heartbeat still
		// shows it as the last line, and --log-level debug shows every one.
		level := slog.LevelInfo
		if strings.Contains(l.Text, noTaskMarker) {
			level = slog.LevelDebug
		}
		p.log.Log(ctx, level, "guest", "source", l.Source, "line", l.Text)
		p.last = l.Text
	}
}

// checkPickedUp polls the provisioner. Errors are logged and read as "not yet":
// a flaky log read must not end the cycle.
func (s *Supervisor) checkPickedUp(ctx context.Context, run provision.Run) bool {
	ok, err := s.prov.JobPickedUp(ctx, run)
	if err != nil {
		s.log.Debug("job pick-up check failed", "error", err)
		return false
	}
	return ok
}

func (s *Supervisor) exitResult(ctx context.Context, d execResult, pickedUp bool) CycleResult {
	switch {
	case d.err != nil:
		res := s.fail(ctx, fmt.Errorf("exec: %w", d.err))
		res.JobPickedUp = pickedUp
		return res
	case pickedUp:
		return CycleResult{Outcome: OutcomeJob, JobPickedUp: true, ExitCode: d.code}
	default:
		return s.fail(ctx, fmt.Errorf("bootstrap exited with code %d before a job was picked up", d.code))
	}
}

// drain waits, bounded by the teardown timeout, for a cancelled Exec to return.
// If the driver ignores cancellation, teardown's Stop still ends the sandbox.
func (s *Supervisor) drain(done <-chan execResult) {
	t := time.NewTimer(s.opt.TeardownTimeout)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
		s.log.Warn("exec did not return after cancellation")
	}
}

// teardown undoes everything the cycle created. Every step runs even if an
// earlier one fails; the errors are joined. The order matters: the sandbox
// must be gone before its run directory is deleted.
func (s *Supervisor) teardown(ctx context.Context, runner forgejo.Runner, st *cycleState) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.opt.TeardownTimeout)
	defer cancel()

	var errs []error
	if st.handle.ID != "" {
		if err := s.drv.Stop(ctx, st.handle); err != nil {
			errs = append(errs, fmt.Errorf("stop sandbox: %w", err))
		}
	}
	if st.prepared {
		report, err := s.prov.Finish(ctx, st.run)
		if err != nil {
			errs = append(errs, fmt.Errorf("finish run: %w", err))
		}
		st.bootstrapSeconds = report.BootstrapSeconds
		if report.Summary != "" {
			s.log.Info("guest report", "runner", runner.UUID, "summary", report.Summary)
		}
	}
	if err := s.reg.Delete(ctx, runner); err != nil {
		errs = append(errs, fmt.Errorf("delete runner: %w", err))
	}
	return errors.Join(errs...)
}

// backoff doubles from min to max, and resets after a good cycle.
type backoff struct {
	lo, hi, cur time.Duration
}

func newBackoff(lo, hi time.Duration) *backoff { return &backoff{lo: lo, hi: hi} }

func (b *backoff) next() time.Duration {
	switch b.cur {
	case 0:
		b.cur = b.lo
	default:
		b.cur = min(b.cur*2, b.hi)
	}
	return b.cur
}

func (b *backoff) reset() { b.cur = 0 }

// Observers fans one stream of events out to several observers, in order. Nil
// entries are skipped.
type Observers []Observer

// StateChanged implements Observer.
func (o Observers) StateChanged(st State) {
	for _, ob := range o {
		if ob != nil {
			ob.StateChanged(st)
		}
	}
}

// CycleFinished implements Observer.
func (o Observers) CycleFinished(res CycleResult) {
	for _, ob := range o {
		if ob != nil {
			ob.CycleFinished(res)
		}
	}
}
