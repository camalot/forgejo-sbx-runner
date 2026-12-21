package supervisor

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/camalot/forgejo-sbx-runner/internal/provision"
)

type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// logReaderFakes adds live guest logs to fakes.
type logReaderFakes struct {
	*fakes
	mu      sync.Mutex
	batches [][]provision.GuestLine // returned one per call, then nothing
}

func (l *logReaderFakes) ReadGuestLogs(_ context.Context, _ provision.Run, offsets map[string]int64) ([]provision.GuestLine, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	offsets["calls"]++ // the offsets map must be the same one on every call
	if len(l.batches) == 0 {
		return nil, nil
	}
	b := l.batches[0]
	l.batches = l.batches[1:]
	return b, nil
}

func TestCycleLogsEachStageAndTheGuestsOutput(t *testing.T) {
	var buf syncBuffer
	f := &fakes{exec: func(ctx context.Context) (int, error) {
		time.Sleep(60 * time.Millisecond) // long enough for several polls and a heartbeat
		return 0, nil
	}}
	lr := &logReaderFakes{fakes: f, batches: [][]provision.GuestLine{
		{{Source: "bootstrap", Text: "installing git (exe)"}},
		{{Source: "runner", Text: "runner declared successfully"}},
	}}
	s := New(f, f, lr, Options{
		Timeouts:     newTestSupervisor(f).opt.Timeouts,
		PollInterval: time.Millisecond,
		Heartbeat:    10 * time.Millisecond,
		BackoffMin:   time.Second,
		Sleep:        func(context.Context, time.Duration) error { return nil },
		Logger:       slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})

	res := s.Cycle(context.Background())
	if res.Outcome != OutcomeJob {
		t.Fatalf("result = %+v", res)
	}

	out := buf.String()
	for _, want := range []string{
		"registered ephemeral runner",
		"booting sandbox",
		"sandbox ready",
		`msg=guest source=bootstrap line="installing git (exe)"`,
		`msg=guest source=runner line="runner declared successfully"`,
		"job picked up",
		"still running a job",
		`last_guest_line="runner declared successfully"`,
		"cycle finished",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log is missing %q:\n%s", want, out)
		}
	}
}

func TestHeartbeatSaysWhenItIsWaitingForAJob(t *testing.T) {
	var buf syncBuffer
	f := &fakes{exec: blockUntilDone, pickedUp: func() (bool, error) { return false, nil }}
	s := New(f, f, f, Options{
		Timeouts:     newTestSupervisor(f, func(o *Options) { o.Timeouts.MaxIdle = 60 * time.Millisecond }).opt.Timeouts,
		PollInterval: time.Millisecond,
		Heartbeat:    10 * time.Millisecond,
		Sleep:        func(context.Context, time.Duration) error { return nil },
		Logger:       slog.New(slog.NewTextHandler(&buf, nil)),
	})
	s.opt.Timeouts.MaxIdle = 60 * time.Millisecond

	if res := s.Cycle(context.Background()); res.Outcome != OutcomeIdleTimeout {
		t.Fatalf("result = %+v", res)
	}
	if !strings.Contains(buf.String(), "still waiting for a job") {
		t.Errorf("no heartbeat while idle:\n%s", buf.String())
	}
}

func TestCycleWorksWhenTheProvisionerCannotReadLogs(t *testing.T) {
	f := &fakes{} // fakes does not implement provision.LogReader
	if res := newTestSupervisor(f).Cycle(context.Background()); res.Outcome != OutcomeJob {
		t.Fatalf("result = %+v", res)
	}
}

func TestEmptyPollsAreDebugNotInfo(t *testing.T) {
	poll := provision.GuestLine{Source: "runner", Text: `level=info msg="single task poller received no task from https://x, trying again"`}
	progressLine := provision.GuestLine{Source: "runner", Text: "declared successfully"}

	run := func(level slog.Level) string {
		var buf syncBuffer
		f := &fakes{exec: func(context.Context) (int, error) { time.Sleep(30 * time.Millisecond); return 0, nil }}
		lr := &logReaderFakes{fakes: f, batches: [][]provision.GuestLine{{poll, progressLine}}}
		s := New(f, f, lr, Options{
			Timeouts:     newTestSupervisor(f).opt.Timeouts,
			PollInterval: time.Millisecond,
			Sleep:        func(context.Context, time.Duration) error { return nil },
			Logger:       slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: level})),
		})
		s.Cycle(context.Background())
		return buf.String()
	}

	info := run(slog.LevelInfo)
	if strings.Contains(info, "received no task") || !strings.Contains(info, "declared successfully") {
		t.Errorf("at info level, empty polls must be hidden and real progress shown:\n%s", info)
	}
	if debug := run(slog.LevelDebug); !strings.Contains(debug, "received no task") {
		t.Errorf("at debug level every line must be shown:\n%s", debug)
	}
}

type countingObserver struct{ states, cycles int }

func (c *countingObserver) StateChanged(State)        { c.states++ }
func (c *countingObserver) CycleFinished(CycleResult) { c.cycles++ }

func TestObserversFanOut(t *testing.T) {
	a, b := &countingObserver{}, &countingObserver{}
	o := Observers{a, nil, b}
	o.StateChanged(StateBooting)
	o.CycleFinished(CycleResult{})
	if a.states != 1 || b.states != 1 || a.cycles != 1 || b.cycles != 1 {
		t.Errorf("a=%+v b=%+v", *a, *b)
	}
}
