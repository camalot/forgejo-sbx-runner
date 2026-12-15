package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeWSB scripts wsb.exe. handlers are keyed by subcommand; a handler gets
// the full argument list (including --raw) and returns the result.
type fakeWSB struct {
	mu       sync.Mutex
	calls    [][]string
	handlers map[string]func(ctx context.Context, args []string) (RunResult, error)
}

func (f *fakeWSB) run(ctx context.Context, args ...string) (RunResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, append([]string(nil), args...))
	h := f.handlers[args[0]]
	f.mu.Unlock()
	if h == nil {
		return RunResult{}, fmt.Errorf("unexpected wsb %s", args[0])
	}
	return h(ctx, args)
}

func (f *fakeWSB) subcommands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		out = append(out, c[0])
	}
	return out
}

func (f *fakeWSB) driver() *WSB {
	return NewWSB(WSBOptions{Run: f.run, ReadyInterval: time.Millisecond, StopInterval: time.Millisecond})
}

func ok(stdout string) (RunResult, error) { return RunResult{Stdout: stdout}, nil }

func fail(code int, stderr string) (RunResult, error) {
	return RunResult{ExitCode: code, Stderr: stderr}, nil
}

const listEmpty = `{"WindowsSandboxEnvironments": []}`

func listWith(ids ...string) string {
	var items []string
	for _, id := range ids {
		items = append(items, fmt.Sprintf(`{"Id": %q}`, id))
	}
	return `{"WindowsSandboxEnvironments": [` + strings.Join(items, ",") + `]}`
}

func staticList(body string) func(context.Context, []string) (RunResult, error) {
	return func(context.Context, []string) (RunResult, error) { return ok(body) }
}

func TestPreflight(t *testing.T) {
	t.Run("clean host", func(t *testing.T) {
		f := &fakeWSB{handlers: map[string]func(context.Context, []string) (RunResult, error){"list": staticList(listEmpty)}}
		if err := f.driver().Preflight(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got, want := f.calls[0], []string{"list", "--raw"}; !reflect.DeepEqual(got, want) {
			t.Errorf("args = %v, want %v", got, want)
		}
	})
	t.Run("sandbox already running", func(t *testing.T) {
		f := &fakeWSB{handlers: map[string]func(context.Context, []string) (RunResult, error){"list": staticList(listWith("abc"))}}
		err := f.driver().Preflight(context.Background())
		if !errors.Is(err, ErrBusy) || !strings.Contains(err.Error(), "abc") {
			t.Fatalf("err = %v, want ErrBusy naming the sandbox", err)
		}
	})
	t.Run("wsb unusable", func(t *testing.T) {
		f := &fakeWSB{handlers: map[string]func(context.Context, []string) (RunResult, error){
			"list": func(context.Context, []string) (RunResult, error) { return RunResult{}, errors.New("file not found") },
		}}
		if err := f.driver().Preflight(context.Background()); err == nil || !strings.Contains(err.Error(), "not usable") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestStartPassesXMLAndProbesUntilReady(t *testing.T) {
	probes := 0
	f := &fakeWSB{handlers: map[string]func(context.Context, []string) (RunResult, error){
		"start": func(_ context.Context, args []string) (RunResult, error) {
			want := []string{"start", "--raw", "--config", "<Configuration/>"}
			if !reflect.DeepEqual(args, want) {
				t.Errorf("start args = %v, want %v", args, want)
			}
			return ok(`{"Id": "sbx-1"}`)
		},
		"exec": func(_ context.Context, args []string) (RunResult, error) {
			want := []string{"exec", "--raw", "--id", "sbx-1", "-r", "System", "-c", "cmd /c exit 0"}
			if !reflect.DeepEqual(args, want) {
				t.Errorf("probe args = %v, want %v", args, want)
			}
			if probes++; probes < 3 {
				return fail(1, "guest not ready")
			}
			return ok(`{"ExitCode": 0}`)
		},
	}}

	h, err := f.driver().Start(context.Background(), Spec{ConfigXML: "<Configuration/>"})
	if err != nil || h.ID != "sbx-1" {
		t.Fatalf("Start = %+v, %v", h, err)
	}
	if probes != 3 {
		t.Errorf("probes = %d, want 3", probes)
	}
}

func TestStartTreatsNonZeroProbeExitAsNotReady(t *testing.T) {
	probes := 0
	f := &fakeWSB{handlers: map[string]func(context.Context, []string) (RunResult, error){
		"start": func(context.Context, []string) (RunResult, error) { return ok(`{"Id": "sbx-1"}`) },
		"exec": func(context.Context, []string) (RunResult, error) {
			if probes++; probes < 2 {
				return ok(`{"ExitCode": 5}`)
			}
			return ok(`{"ExitCode": 0}`)
		},
	}}
	if _, err := f.driver().Start(context.Background(), Spec{}); err != nil || probes != 2 {
		t.Fatalf("err = %v, probes = %d", err, probes)
	}
}

func TestStartBusyHostReturnsErrBusyAndNoHandle(t *testing.T) {
	f := &fakeWSB{handlers: map[string]func(context.Context, []string) (RunResult, error){
		"start": func(context.Context, []string) (RunResult, error) {
			return fail(246, "Application cannot be run more than once (0x800401F6 (CO_E_APPSINGLEUSE))")
		},
	}}
	h, err := f.driver().Start(context.Background(), Spec{})
	if !errors.Is(err, ErrBusy) || h.ID != "" {
		t.Fatalf("Start = %+v, %v", h, err)
	}
	// Must not "adopt" someone else's sandbox: no list call.
	if got := f.subcommands(); !reflect.DeepEqual(got, []string{"start"}) {
		t.Errorf("calls = %v", got)
	}
}

func TestStartRefusalDoesNotAdopt(t *testing.T) {
	f := &fakeWSB{handlers: map[string]func(context.Context, []string) (RunResult, error){
		"start": func(context.Context, []string) (RunResult, error) { return fail(2, "bad config") },
	}}
	h, err := f.driver().Start(context.Background(), Spec{})
	if err == nil || h.ID != "" || !strings.Contains(err.Error(), "bad config") {
		t.Fatalf("Start = %+v, %v", h, err)
	}
}

func TestStartReadyTimeoutReturnsHandleSoCallerCanStop(t *testing.T) {
	f := &fakeWSB{handlers: map[string]func(context.Context, []string) (RunResult, error){
		"start": func(context.Context, []string) (RunResult, error) { return ok(`{"Id": "sbx-1"}`) },
		"exec":  func(context.Context, []string) (RunResult, error) { return fail(1, "guest not ready") },
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	h, err := f.driver().Start(ctx, Spec{})
	if h.ID != "sbx-1" || !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "guest not ready") {
		t.Fatalf("Start = %+v, %v", h, err)
	}
}

func TestStartKilledMidBootAdoptsTheSandbox(t *testing.T) {
	f := &fakeWSB{handlers: map[string]func(context.Context, []string) (RunResult, error){
		"start": func(ctx context.Context, _ []string) (RunResult, error) {
			<-ctx.Done() // the boot timeout kills wsb start
			return RunResult{}, ctx.Err()
		},
		"list": staticList(listWith("half-up")),
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	h, err := f.driver().Start(ctx, Spec{})
	if err == nil || h.ID != "half-up" {
		t.Fatalf("Start = %+v, %v; want the orphan's handle and an error", h, err)
	}
}

func TestStartUnparseableOutputAdopts(t *testing.T) {
	f := &fakeWSB{handlers: map[string]func(context.Context, []string) (RunResult, error){
		"start": func(context.Context, []string) (RunResult, error) { return ok("not json") },
		"list":  staticList(listWith("sbx-9")),
	}}
	h, err := f.driver().Start(context.Background(), Spec{})
	if err == nil || h.ID != "sbx-9" {
		t.Fatalf("Start = %+v, %v", h, err)
	}
}

func TestExecReturnsGuestExitCodeFromJSON(t *testing.T) {
	f := &fakeWSB{handlers: map[string]func(context.Context, []string) (RunResult, error){
		"exec": func(_ context.Context, args []string) (RunResult, error) {
			want := []string{"exec", "--raw", "--id", "sbx-1", "-r", "System", "-c", `powershell -File C:\sbx\in\bootstrap.ps1`, "-d", `C:\sbx`}
			if !reflect.DeepEqual(args, want) {
				t.Errorf("args = %v\nwant   %v", args, want)
			}
			return ok("{\n  \"ExitCode\": 7\n}\n") // wsb.exe itself exits 0
		},
	}}
	code, err := f.driver().Exec(context.Background(), Handle{ID: "sbx-1"}, Command{Line: `powershell -File C:\sbx\in\bootstrap.ps1`, WorkDir: `C:\sbx`})
	if err != nil || code != 7 {
		t.Fatalf("Exec = %d, %v; want 7, nil", code, err)
	}
}

func TestExecOmitsWorkDirWhenEmpty(t *testing.T) {
	f := &fakeWSB{handlers: map[string]func(context.Context, []string) (RunResult, error){
		"exec": func(_ context.Context, args []string) (RunResult, error) {
			for _, a := range args {
				if a == "-d" {
					t.Errorf("unexpected -d in %v", args)
				}
			}
			return ok(`{"ExitCode": 0}`)
		},
	}}
	if _, err := f.driver().Exec(context.Background(), Handle{ID: "x"}, Command{Line: "cmd"}); err != nil {
		t.Fatal(err)
	}
}

func TestExecLaunchFailureIsAnError(t *testing.T) {
	f := &fakeWSB{handlers: map[string]func(context.Context, []string) (RunResult, error){
		"exec": func(context.Context, []string) (RunResult, error) {
			return fail(2, "Failed to start process in Windows Sandbox environment:\nThe system cannot find the file specified. (0x80070002)")
		},
	}}
	_, err := f.driver().Exec(context.Background(), Handle{ID: "x"}, Command{Line: "nope.exe"})
	if err == nil || !strings.Contains(err.Error(), "0x80070002") {
		t.Fatalf("err = %v", err)
	}
}

func TestExecMissingExitCodeIsAnError(t *testing.T) {
	f := &fakeWSB{handlers: map[string]func(context.Context, []string) (RunResult, error){
		"exec": func(context.Context, []string) (RunResult, error) { return ok(`{}`) },
	}}
	if _, err := f.driver().Exec(context.Background(), Handle{ID: "x"}, Command{Line: "c"}); err == nil {
		t.Fatal("expected an error rather than a silent exit code 0")
	}
}

func TestExecCancellationReturnsContextError(t *testing.T) {
	f := &fakeWSB{handlers: map[string]func(context.Context, []string) (RunResult, error){
		"exec": func(ctx context.Context, _ []string) (RunResult, error) {
			<-ctx.Done()
			return RunResult{}, ctx.Err()
		},
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := f.driver().Exec(ctx, Handle{ID: "x"}, Command{Line: "c"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
}

func TestStopStopsThenConfirmsGone(t *testing.T) {
	lists := 0
	f := &fakeWSB{handlers: map[string]func(context.Context, []string) (RunResult, error){
		"stop": func(_ context.Context, args []string) (RunResult, error) {
			if want := []string{"stop", "--raw", "--id", "sbx-1"}; !reflect.DeepEqual(args, want) {
				t.Errorf("args = %v, want %v", args, want)
			}
			return ok("")
		},
		"list": func(context.Context, []string) (RunResult, error) {
			if lists++; lists < 3 {
				return ok(listWith("sbx-1")) // still shutting down
			}
			return ok(listEmpty)
		},
	}}
	if err := f.driver().Stop(context.Background(), Handle{ID: "sbx-1"}); err != nil {
		t.Fatal(err)
	}
	if lists != 3 {
		t.Errorf("lists = %d, want 3", lists)
	}
}

func TestStopIsIdempotent(t *testing.T) {
	t.Run("zero handle", func(t *testing.T) {
		f := &fakeWSB{}
		if err := f.driver().Stop(context.Background(), Handle{}); err != nil || len(f.calls) != 0 {
			t.Fatalf("err = %v, calls = %v", err, f.calls)
		}
	})
	t.Run("unknown id", func(t *testing.T) {
		f := &fakeWSB{handlers: map[string]func(context.Context, []string) (RunResult, error){
			"stop": func(context.Context, []string) (RunResult, error) {
				return fail(13, "The  Windows Sandbox ID provided was not found.")
			},
			"list": staticList(listEmpty),
		}}
		if err := f.driver().Stop(context.Background(), Handle{ID: "gone"}); err != nil {
			t.Fatalf("err = %v, want nil for a sandbox that no longer exists", err)
		}
	})
}

func TestStopReportsFailures(t *testing.T) {
	t.Run("stop fails", func(t *testing.T) {
		f := &fakeWSB{handlers: map[string]func(context.Context, []string) (RunResult, error){
			"stop": func(context.Context, []string) (RunResult, error) { return fail(1, "access denied") },
		}}
		err := f.driver().Stop(context.Background(), Handle{ID: "x"})
		if err == nil || !strings.Contains(err.Error(), "access denied") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("never leaves the list", func(t *testing.T) {
		f := &fakeWSB{handlers: map[string]func(context.Context, []string) (RunResult, error){
			"stop": func(context.Context, []string) (RunResult, error) { return ok("") },
			"list": staticList(listWith("x")),
		}}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		if err := f.driver().Stop(ctx, Handle{ID: "x"}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v", err)
		}
	})
}

// TestHelperProcess is not a real test: it is the child process for the
// osRunner tests, selected by GO_WANT_HELPER_PROCESS.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "1" {
		return
	}
	args := os.Args
	for i, a := range args {
		if a == "--" {
			args = args[i+1:]
			break
		}
	}
	switch args[0] {
	case "out":
		fmt.Fprint(os.Stdout, `{"ExitCode": 7}`)
		fmt.Fprint(os.Stderr, "warning")
		os.Exit(0)
	case "exit":
		fmt.Fprint(os.Stderr, "boom")
		os.Exit(13)
	case "sleep":
		time.Sleep(time.Minute)
	}
	os.Exit(0)
}

func helperRunner(t *testing.T) func(context.Context, ...string) (RunResult, error) {
	t.Helper()
	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	run := osRunner(exe)
	return func(ctx context.Context, args ...string) (RunResult, error) {
		return run(ctx, append([]string{"-test.run=^TestHelperProcess$", "--"}, args...)...)
	}
}

func TestOSRunnerCapturesOutputAndExitCode(t *testing.T) {
	run := helperRunner(t)

	res, err := run(context.Background(), "out")
	if err != nil || res.Stdout != `{"ExitCode": 7}` || res.Stderr != "warning" || res.ExitCode != 0 {
		t.Fatalf("out: %+v, %v", res, err)
	}

	res, err = run(context.Background(), "exit")
	if err != nil || res.ExitCode != 13 || res.Stderr != "boom" {
		t.Fatalf("exit: a non-zero exit is a result, got %+v, %v", res, err)
	}
}

func TestOSRunnerKillsProcessWhenContextEnds(t *testing.T) {
	run := helperRunner(t)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := run(ctx, "sleep")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want deadline exceeded", err)
	}
	if time.Since(start) > 20*time.Second {
		t.Fatalf("runner took %s to return after cancellation", time.Since(start))
	}
}

func TestOSRunnerMissingExecutableIsAnError(t *testing.T) {
	_, err := osRunner("definitely-not-a-real-wsb-binary")(context.Background(), "list")
	if err == nil {
		t.Fatal("expected an error for a missing executable")
	}
}

func TestListReturnsRunningSandboxes(t *testing.T) {
	f := &fakeWSB{handlers: map[string]func(context.Context, []string) (RunResult, error){"list": staticList(listWith("a", "b"))}}
	got, err := f.driver().List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := []Handle{{ID: "a"}, {ID: "b"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("List = %v, want %v", got, want)
	}

	f = &fakeWSB{handlers: map[string]func(context.Context, []string) (RunResult, error){"list": staticList(listEmpty)}}
	if got, err := f.driver().List(context.Background()); err != nil || len(got) != 0 {
		t.Errorf("List on a clean host = %v, %v", got, err)
	}

	f = &fakeWSB{handlers: map[string]func(context.Context, []string) (RunResult, error){
		"list": func(context.Context, []string) (RunResult, error) { return RunResult{}, errors.New("boom") },
	}}
	if _, err := f.driver().List(context.Background()); err == nil {
		t.Error("List should report wsb failures")
	}
}
