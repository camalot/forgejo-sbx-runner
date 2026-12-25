package sandbox

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

type fakeReaper struct {
	pids      []int
	killed    []int
	killErr   error
	serverErr error
}

func (r *fakeReaper) Servers(context.Context) ([]int, error) { return r.pids, r.serverErr }
func (r *fakeReaper) Kill(_ context.Context, pid int) error {
	r.killed = append(r.killed, pid)
	return r.killErr
}

const accessDenied = 2147942405 // 0x80070005

func reapingDriver(f *fakeWSB, r *fakeReaper) *WSB {
	d := f.driver()
	d.reaper = r
	return d
}

// A leftover server makes `wsb start` fail with E_ACCESSDENIED. Ending it and
// starting again must work, without the caller seeing the first failure.
func TestStartEndsALeftoverServerAndRetries(t *testing.T) {
	starts := 0
	f := &fakeWSB{handlers: map[string]func(context.Context, []string) (RunResult, error){
		"start": func(context.Context, []string) (RunResult, error) {
			if starts++; starts == 1 {
				return fail(accessDenied, "Access is denied. (0x80070005 (E_ACCESSDENIED))")
			}
			return ok(`{"Id": "sbx-1"}`)
		},
		"list": func(context.Context, []string) (RunResult, error) { return ok(listEmpty) },
		"exec": func(context.Context, []string) (RunResult, error) { return ok(`{"ExitCode": 0}`) },
	}}
	r := &fakeReaper{pids: []int{24548}}
	var reported []int

	d := reapingDriver(f, r)
	d.OnReap(func(pids []int) { reported = append(reported, pids...) })
	h, err := d.Start(context.Background(), Spec{})
	if err != nil || h.ID != "sbx-1" {
		t.Fatalf("Start = %+v, %v", h, err)
	}
	if starts != 2 || !reflect.DeepEqual(r.killed, []int{24548}) || !reflect.DeepEqual(reported, []int{24548}) {
		t.Errorf("starts = %d, killed = %v, reported = %v", starts, r.killed, reported)
	}
}

// If the retry fails too, the error is wsb's, and the server the failed attempt
// left behind is ended so it cannot block the next cycle.
func TestStartGivesUpAfterOneRetryAndReapsAgain(t *testing.T) {
	starts := 0
	f := &fakeWSB{handlers: map[string]func(context.Context, []string) (RunResult, error){
		"start": func(context.Context, []string) (RunResult, error) {
			starts++
			return fail(accessDenied, "Access is denied.")
		},
		"list": func(context.Context, []string) (RunResult, error) { return ok(listEmpty) },
	}}
	r := &fakeReaper{pids: []int{7}}

	h, err := reapingDriver(f, r).Start(context.Background(), Spec{})
	if err == nil || h.ID != "" {
		t.Fatalf("Start = %+v, %v", h, err)
	}
	if code, ok := exitCodeOf(err); !ok || code != accessDenied {
		t.Errorf("error = %v, want wsb's own", err)
	}
	if starts != 2 || len(r.killed) != 2 {
		t.Errorf("starts = %d, kill calls = %v", starts, r.killed)
	}
}

func TestStartDoesNotRetryWithoutALeftoverServer(t *testing.T) {
	starts := 0
	f := &fakeWSB{handlers: map[string]func(context.Context, []string) (RunResult, error){
		"start": func(context.Context, []string) (RunResult, error) {
			starts++
			return fail(2, "bad config")
		},
		"list": func(context.Context, []string) (RunResult, error) { return ok(listEmpty) },
	}}
	r := &fakeReaper{}
	if _, err := reapingDriver(f, r).Start(context.Background(), Spec{}); err == nil {
		t.Fatal("expected an error")
	}
	if starts != 1 {
		t.Errorf("starts = %d, want 1", starts)
	}
}

// With a sandbox listed, its server is in use: never end it.
func TestStartNeverEndsServersWhileASandboxIsListed(t *testing.T) {
	f := &fakeWSB{handlers: map[string]func(context.Context, []string) (RunResult, error){
		"start": func(context.Context, []string) (RunResult, error) { return fail(accessDenied, "denied") },
		"list":  func(context.Context, []string) (RunResult, error) { return ok(listWith("other")) },
	}}
	r := &fakeReaper{pids: []int{1}}
	if _, err := reapingDriver(f, r).Start(context.Background(), Spec{}); err == nil {
		t.Fatal("expected an error")
	}
	if len(r.killed) != 0 {
		t.Errorf("killed %v while a sandbox was running", r.killed)
	}
}

func TestStartReapFailureKeepsWsbError(t *testing.T) {
	f := &fakeWSB{handlers: map[string]func(context.Context, []string) (RunResult, error){
		"start": func(context.Context, []string) (RunResult, error) { return fail(accessDenied, "denied") },
		"list":  func(context.Context, []string) (RunResult, error) { return ok(listEmpty) },
	}}
	r := &fakeReaper{pids: []int{1}, killErr: errors.New("nope")}
	_, err := reapingDriver(f, r).Start(context.Background(), Spec{})
	if code, ok := exitCodeOf(err); !ok || code != accessDenied {
		t.Errorf("error = %v", err)
	}
}
