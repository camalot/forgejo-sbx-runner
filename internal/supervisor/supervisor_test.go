package supervisor

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/camalot/forgejo-sbx-runner/internal/config"
	"github.com/camalot/forgejo-sbx-runner/internal/forgejo"
	"github.com/camalot/forgejo-sbx-runner/internal/provision"
	"github.com/camalot/forgejo-sbx-runner/internal/sandbox"
)

// fakes implements all three backends and records the order of calls. Each
// hook may be nil, in which case the call succeeds immediately.
type fakes struct {
	mu    sync.Mutex
	calls []string

	preflight   func() error
	register    func() (forgejo.Runner, error)
	delete      func() error
	prepare     func() (provision.Run, error)
	pickedUp    func() (bool, error)
	finish      func() (provision.Report, error)
	start       func(ctx context.Context) (sandbox.Handle, error)
	exec        func(ctx context.Context) (int, error)
	stop        func() error
	stopCtxErrs []error // ctx.Err() observed by each Stop
}

func (f *fakes) record(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, name)
}

func (f *fakes) got() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakes) Preflight(context.Context) error {
	f.record("preflight")
	if f.preflight != nil {
		return f.preflight()
	}
	return nil
}

func (f *fakes) Start(ctx context.Context, spec sandbox.Spec) (sandbox.Handle, error) {
	f.record("start")
	if f.start != nil {
		return f.start(ctx)
	}
	return sandbox.Handle{ID: "sbx-1"}, nil
}

func (f *fakes) Exec(ctx context.Context, _ sandbox.Handle, _ sandbox.Command) (int, error) {
	f.record("exec")
	if f.exec != nil {
		return f.exec(ctx)
	}
	return 0, nil
}

func (f *fakes) Stop(ctx context.Context, _ sandbox.Handle) error {
	f.record("stop")
	f.mu.Lock()
	f.stopCtxErrs = append(f.stopCtxErrs, ctx.Err())
	f.mu.Unlock()
	if f.stop != nil {
		return f.stop()
	}
	return nil
}

func (f *fakes) Register(context.Context) (forgejo.Runner, error) {
	f.record("register")
	if f.register != nil {
		return f.register()
	}
	return forgejo.Runner{UUID: "runner-1", Token: "secret"}, nil
}

func (f *fakes) Delete(context.Context, forgejo.Runner) error {
	f.record("delete")
	if f.delete != nil {
		return f.delete()
	}
	return nil
}

func (f *fakes) Prepare(context.Context, forgejo.Runner) (provision.Run, error) {
	f.record("prepare")
	if f.prepare != nil {
		return f.prepare()
	}
	return provision.Run{ID: "run-1", Dir: `C:\run-1`, ConfigXML: "<Configuration/>"}, nil
}

func (f *fakes) JobPickedUp(context.Context, provision.Run) (bool, error) {
	if f.pickedUp != nil {
		return f.pickedUp()
	}
	return true, nil
}

func (f *fakes) Finish(context.Context, provision.Run) (provision.Report, error) {
	f.record("finish")
	if f.finish != nil {
		return f.finish()
	}
	return provision.Report{}, nil
}

func newTestSupervisor(f *fakes, mutate ...func(*Options)) *Supervisor {
	opt := Options{
		Timeouts:        config.TimeoutConfig{Boot: time.Second, MaxIdle: time.Minute, Job: time.Minute},
		PollInterval:    time.Millisecond,
		BackoffMin:      time.Second,
		BackoffMax:      4 * time.Second,
		TeardownTimeout: time.Second,
		Sleep:           func(context.Context, time.Duration) error { return nil },
	}
	for _, m := range mutate {
		m(&opt)
	}
	return New(f, f, f, opt)
}

// blockUntilDone makes Exec behave like a real wsb exec that never exits on its own.
func blockUntilDone(ctx context.Context) (int, error) {
	<-ctx.Done()
	return 0, ctx.Err()
}

func wantCalls(t *testing.T, f *fakes, want ...string) {
	t.Helper()
	if got := f.got(); !reflect.DeepEqual(got, want) {
		t.Fatalf("calls = %v\nwant    %v", got, want)
	}
}

func TestCycleRunsJobAndTearsDownInOrder(t *testing.T) {
	f := &fakes{exec: func(context.Context) (int, error) { return 0, nil }}
	res := newTestSupervisor(f).Cycle(context.Background())

	if res.Outcome != OutcomeJob || !res.JobPickedUp || res.ExitCode != 0 || res.Err != nil || res.TeardownErr != nil {
		t.Fatalf("result = %+v", res)
	}
	if res.NeedsBackoff() {
		t.Error("a completed job must not back off")
	}
	wantCalls(t, f, "register", "prepare", "start", "exec", "stop", "finish", "delete")
}

func TestCycleFailingJobIsNotAnInfrastructureFailure(t *testing.T) {
	f := &fakes{exec: func(context.Context) (int, error) { return 7, nil }}
	res := newTestSupervisor(f).Cycle(context.Background())

	if res.Outcome != OutcomeJob || res.ExitCode != 7 || res.NeedsBackoff() {
		t.Fatalf("result = %+v, want OutcomeJob with exit code 7 and no backoff", res)
	}
}

func TestCycleDetectsJobThatFinishedBetweenPolls(t *testing.T) {
	// Exec returns immediately and the poll interval is huge, so the pick-up is
	// only visible on the final check after Exec returns.
	f := &fakes{}
	res := newTestSupervisor(f, func(o *Options) { o.PollInterval = time.Hour }).Cycle(context.Background())

	if res.Outcome != OutcomeJob || !res.JobPickedUp {
		t.Fatalf("result = %+v, want a picked-up job", res)
	}
}

func TestCycleIdleTimeoutRecyclesWithoutBackoff(t *testing.T) {
	f := &fakes{
		exec:     blockUntilDone,
		pickedUp: func() (bool, error) { return false, nil },
	}
	s := newTestSupervisor(f, func(o *Options) { o.Timeouts.MaxIdle = 30 * time.Millisecond })
	res := s.Cycle(context.Background())

	if res.Outcome != OutcomeIdleTimeout || res.JobPickedUp || res.NeedsBackoff() {
		t.Fatalf("result = %+v, want idle timeout without backoff", res)
	}
	wantCalls(t, f, "register", "prepare", "start", "exec", "stop", "finish", "delete")
}

func TestCycleJobTimeoutKillsExecAndTearsDown(t *testing.T) {
	f := &fakes{exec: blockUntilDone} // pickedUp defaults to true
	s := newTestSupervisor(f, func(o *Options) {
		o.Timeouts.MaxIdle = time.Hour // must not fire once a job is picked up
		o.Timeouts.Job = 30 * time.Millisecond
	})
	res := s.Cycle(context.Background())

	if res.Outcome != OutcomeJobTimeout || !res.JobPickedUp {
		t.Fatalf("result = %+v, want job timeout", res)
	}
	wantCalls(t, f, "register", "prepare", "start", "exec", "stop", "finish", "delete")
}

func TestCycleIdleDeadlineStopsOnceJobPickedUp(t *testing.T) {
	f := &fakes{exec: func(ctx context.Context) (int, error) {
		select {
		case <-time.After(80 * time.Millisecond):
			return 0, nil
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}}
	s := newTestSupervisor(f, func(o *Options) { o.Timeouts.MaxIdle = 20 * time.Millisecond })
	res := s.Cycle(context.Background())

	if res.Outcome != OutcomeJob {
		t.Fatalf("result = %+v; max_idle must not apply after pick-up", res)
	}
}

func TestCycleRegisterFailureTouchesNothingElse(t *testing.T) {
	f := &fakes{register: func() (forgejo.Runner, error) { return forgejo.Runner{}, errors.New("forgejo down") }}
	res := newTestSupervisor(f).Cycle(context.Background())

	if res.Outcome != OutcomeFailed || !res.NeedsBackoff() {
		t.Fatalf("result = %+v", res)
	}
	wantCalls(t, f, "register")
}

func TestCyclePrepareFailureDeletesRunnerOnly(t *testing.T) {
	f := &fakes{prepare: func() (provision.Run, error) { return provision.Run{}, errors.New("disk full") }}
	res := newTestSupervisor(f).Cycle(context.Background())

	if res.Outcome != OutcomeFailed {
		t.Fatalf("result = %+v", res)
	}
	// Prepare cleans up after itself, so there is no Finish and no sandbox to stop.
	wantCalls(t, f, "register", "prepare", "delete")
}

func TestCycleBootFailureStopsPartiallyStartedSandbox(t *testing.T) {
	f := &fakes{start: func(context.Context) (sandbox.Handle, error) {
		return sandbox.Handle{ID: "half-up"}, errors.New("not ready")
	}}
	res := newTestSupervisor(f).Cycle(context.Background())

	if res.Outcome != OutcomeFailed || !res.NeedsBackoff() {
		t.Fatalf("result = %+v", res)
	}
	wantCalls(t, f, "register", "prepare", "start", "stop", "finish", "delete")
}

func TestCycleBootFailureWithoutHandleSkipsStop(t *testing.T) {
	f := &fakes{start: func(context.Context) (sandbox.Handle, error) { return sandbox.Handle{}, errors.New("wsb start failed") }}
	newTestSupervisor(f).Cycle(context.Background())

	wantCalls(t, f, "register", "prepare", "start", "finish", "delete")
}

func TestCycleBootTimeoutIsEnforced(t *testing.T) {
	f := &fakes{start: func(ctx context.Context) (sandbox.Handle, error) {
		<-ctx.Done()
		return sandbox.Handle{ID: "slow"}, ctx.Err()
	}}
	s := newTestSupervisor(f, func(o *Options) { o.Timeouts.Boot = 20 * time.Millisecond })
	res := s.Cycle(context.Background())

	if res.Outcome != OutcomeFailed || !errors.Is(res.Err, context.DeadlineExceeded) {
		t.Fatalf("result = %+v, want a failed boot caused by the deadline", res)
	}
}

func TestCycleExitBeforePickUpFails(t *testing.T) {
	for _, code := range []int{0, 1} {
		f := &fakes{
			exec:     func(context.Context) (int, error) { return code, nil },
			pickedUp: func() (bool, error) { return false, nil },
		}
		res := newTestSupervisor(f).Cycle(context.Background())
		if res.Outcome != OutcomeFailed || !res.NeedsBackoff() {
			t.Errorf("exit %d: result = %+v, want failed", code, res)
		}
	}
}

func TestCycleExecErrorFails(t *testing.T) {
	f := &fakes{exec: func(context.Context) (int, error) { return 0, errors.New("wsb exec crashed") }}
	res := newTestSupervisor(f).Cycle(context.Background())

	if res.Outcome != OutcomeFailed || res.Err == nil {
		t.Fatalf("result = %+v", res)
	}
}

func TestCyclePickUpCheckErrorsAreTolerated(t *testing.T) {
	var n int
	f := &fakes{
		exec: func(ctx context.Context) (int, error) {
			select {
			case <-time.After(50 * time.Millisecond):
				return 0, nil
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		},
		pickedUp: func() (bool, error) {
			n++
			if n < 3 {
				return false, errors.New("log not readable yet")
			}
			return true, nil
		},
	}
	res := newTestSupervisor(f).Cycle(context.Background())

	if res.Outcome != OutcomeJob {
		t.Fatalf("result = %+v", res)
	}
}

func TestCycleCancellationStillTearsDownWithLiveContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	f := &fakes{exec: func(ctx context.Context) (int, error) {
		cancel() // shutdown signal arrives mid-job
		return blockUntilDone(ctx)
	}}
	res := newTestSupervisor(f).Cycle(ctx)

	if res.Outcome != OutcomeCanceled {
		t.Fatalf("result = %+v, want canceled", res)
	}
	wantCalls(t, f, "register", "prepare", "start", "exec", "stop", "finish", "delete")
	if len(f.stopCtxErrs) != 1 || f.stopCtxErrs[0] != nil {
		t.Errorf("Stop saw ctx errors %v; teardown must not inherit cancellation", f.stopCtxErrs)
	}
}

func TestCycleTeardownRunsEveryStepAndReportsErrors(t *testing.T) {
	f := &fakes{
		stop:   func() error { return errors.New("stop failed") },
		finish: func() (provision.Report, error) { return provision.Report{}, errors.New("finish failed") },
		delete: func() error { return errors.New("delete failed") },
	}
	res := newTestSupervisor(f).Cycle(context.Background())

	wantCalls(t, f, "register", "prepare", "start", "exec", "stop", "finish", "delete")
	if res.Outcome != OutcomeJob || !res.NeedsBackoff() {
		t.Fatalf("result = %+v, want a job outcome that still backs off", res)
	}
	for _, want := range []string{"stop failed", "finish failed", "delete failed"} {
		if res.TeardownErr == nil || !strings.Contains(res.TeardownErr.Error(), want) {
			t.Errorf("TeardownErr = %v, missing %q", res.TeardownErr, want)
		}
	}
}

func TestRunPreflightFailureReturnsError(t *testing.T) {
	f := &fakes{preflight: func() error { return errors.New("no virtualization") }}
	if err := newTestSupervisor(f).Run(context.Background()); err == nil {
		t.Fatal("expected preflight error")
	}
	wantCalls(t, f, "preflight")
}

func TestRunBacksOffExponentiallyAndResetsAfterSuccess(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Register fails 4 times, succeeds once, fails twice, then stops the loop.
	script := []bool{false, false, false, false, true, false, false}
	var n int
	f := &fakes{}
	f.register = func() (forgejo.Runner, error) {
		i := n
		n++
		if i >= len(script) {
			cancel()
			return forgejo.Runner{}, context.Canceled
		}
		if script[i] {
			return forgejo.Runner{UUID: "ok"}, nil
		}
		return forgejo.Runner{}, errors.New("forgejo down")
	}

	var waits []time.Duration
	s := newTestSupervisor(f, func(o *Options) {
		o.Sleep = func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }
	})
	if err := s.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}

	want := []time.Duration{
		1 * time.Second, 2 * time.Second, 4 * time.Second, 4 * time.Second, // grows, then capped
		1 * time.Second, 2 * time.Second, // reset by the successful cycle
	}
	if !reflect.DeepEqual(waits, want) {
		t.Fatalf("waits = %v, want %v", waits, want)
	}
}

func TestRunDoesNotBackOffAfterIdleTimeouts(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cycles := 0
	f := &fakes{
		exec:     blockUntilDone,
		pickedUp: func() (bool, error) { return false, nil },
		stop: func() error {
			if cycles++; cycles == 3 {
				cancel()
			}
			return nil
		},
	}
	slept := false
	s := newTestSupervisor(f, func(o *Options) {
		o.Timeouts.MaxIdle = 10 * time.Millisecond
		o.Sleep = func(context.Context, time.Duration) error { slept = true; return nil }
	})
	if err := s.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if slept || cycles != 3 {
		t.Fatalf("slept = %v, cycles = %d; idle recycling must loop immediately", slept, cycles)
	}
}

func TestRunStopsCleanlyWhenCancelledDuringBackoff(t *testing.T) {
	f := &fakes{register: func() (forgejo.Runner, error) { return forgejo.Runner{}, errors.New("down") }}
	s := newTestSupervisor(f, func(o *Options) {
		o.Sleep = func(context.Context, time.Duration) error { return context.Canceled }
	})
	if err := s.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func TestBackoff(t *testing.T) {
	b := newBackoff(5*time.Second, 30*time.Second)
	var got []time.Duration
	for range 5 {
		got = append(got, b.next())
	}
	want := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 30 * time.Second, 30 * time.Second}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	b.reset()
	if d := b.next(); d != 5*time.Second {
		t.Fatalf("after reset = %v, want 5s", d)
	}
}

// recorder is an Observer that keeps what it was told.
type recorder struct {
	mu      sync.Mutex
	states  []State
	results []CycleResult
}

func (r *recorder) StateChanged(s State) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.states = append(r.states, s)
}

func (r *recorder) CycleFinished(res CycleResult) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.results = append(r.results, res)
}

func TestObserverSeesEachStageOfAJobCycle(t *testing.T) {
	rec := &recorder{}
	// The job is picked up while Exec is still running, then hits its deadline.
	f := &fakes{exec: blockUntilDone}
	newTestSupervisor(f, func(o *Options) {
		o.Observer = rec
		o.Timeouts.Job = 20 * time.Millisecond
	}).Cycle(context.Background())

	want := []State{StateRegistering, StateBooting, StateWaiting, StateRunningJob, StateTearingDown}
	if !reflect.DeepEqual(rec.states, want) {
		t.Errorf("states = %v, want %v", rec.states, want)
	}
	if len(rec.results) != 1 || rec.results[0].Outcome != OutcomeJobTimeout {
		t.Errorf("results = %+v", rec.results)
	}
}

func TestObserverSeesARegisterFailureAsAFinishedCycle(t *testing.T) {
	rec := &recorder{}
	f := &fakes{register: func() (forgejo.Runner, error) { return forgejo.Runner{}, errors.New("down") }}
	newTestSupervisor(f, func(o *Options) { o.Observer = rec }).Cycle(context.Background())

	if len(rec.results) != 1 || rec.results[0].Outcome != OutcomeFailed || rec.results[0].Err == nil {
		t.Fatalf("results = %+v, want one failed cycle", rec.results)
	}
}

func TestObserverSeesBackoffAndStop(t *testing.T) {
	rec := &recorder{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &fakes{register: func() (forgejo.Runner, error) { return forgejo.Runner{}, errors.New("down") }}
	s := newTestSupervisor(f, func(o *Options) {
		o.Observer = rec
		o.Sleep = func(context.Context, time.Duration) error { cancel(); return context.Canceled }
	})
	if err := s.Run(ctx); err != nil {
		t.Fatal(err)
	}
	want := []State{StateRegistering, StateBackingOff, StateStopped}
	if !reflect.DeepEqual(rec.states, want) {
		t.Errorf("states = %v, want %v", rec.states, want)
	}
}

func TestObserverSeesStoppedAfterAPreflightFailure(t *testing.T) {
	rec := &recorder{}
	f := &fakes{preflight: func() error { return errors.New("no virtualization") }}
	_ = newTestSupervisor(f, func(o *Options) { o.Observer = rec }).Run(context.Background())
	if !reflect.DeepEqual(rec.states, []State{StateStopped}) {
		t.Errorf("states = %v", rec.states)
	}
}

func TestCycleResultCarriesTheGuestsBootstrapSeconds(t *testing.T) {
	secs := 28.4
	f := &fakes{finish: func() (provision.Report, error) { return provision.Report{BootstrapSeconds: &secs}, nil }}
	res := newTestSupervisor(f).Cycle(context.Background())
	if res.BootstrapSeconds == nil || *res.BootstrapSeconds != secs {
		t.Errorf("BootstrapSeconds = %v, want %v", res.BootstrapSeconds, secs)
	}

	res = newTestSupervisor(&fakes{}).Cycle(context.Background())
	if res.BootstrapSeconds != nil {
		t.Errorf("BootstrapSeconds = %v, want nil when the guest reported none", *res.BootstrapSeconds)
	}
}
