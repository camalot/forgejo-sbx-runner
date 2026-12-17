//go:build windows

package launcher

import (
	"context"
	"errors"
	"testing"
	"time"

	"golang.org/x/sys/windows/svc"
)

// drive runs the handler's Execute with channels standing in for the SCM.
func drive(t *testing.T, run func(ctx context.Context) error) (req chan svc.ChangeRequest, status chan svc.Status, result chan [2]uint32) {
	t.Helper()
	req = make(chan svc.ChangeRequest, 4)
	status = make(chan svc.Status, 16)
	result = make(chan [2]uint32, 1)
	go func() {
		specific, code := (&handler{run: run}).Execute(nil, req, status)
		var s uint32
		if specific {
			s = 1
		}
		result <- [2]uint32{s, code}
	}()
	return req, status, result
}

func next(t *testing.T, status <-chan svc.Status) svc.Status {
	t.Helper()
	select {
	case s := <-status:
		return s
	case <-time.After(5 * time.Second):
		t.Fatal("no status update")
		return svc.Status{}
	}
}

func TestHandlerStopCancelsRunAndWaitsForTeardown(t *testing.T) {
	release := make(chan struct{})
	ran := make(chan struct{})
	req, status, result := drive(t, func(ctx context.Context) error {
		close(ran)
		<-ctx.Done()
		<-release // the teardown takes a while
		return nil
	})

	if s := next(t, status); s.State != svc.StartPending {
		t.Fatalf("first status = %+v", s)
	}
	if s := next(t, status); s.State != svc.Running || s.Accepts&svc.AcceptStop == 0 || s.Accepts&svc.AcceptShutdown == 0 {
		t.Fatalf("second status = %+v", s)
	}
	<-ran

	req <- svc.ChangeRequest{Cmd: svc.Interrogate, CurrentStatus: svc.Status{State: svc.Running}}
	if s := next(t, status); s.State != svc.Running {
		t.Fatalf("interrogate answered %+v", s)
	}

	req <- svc.ChangeRequest{Cmd: svc.Stop}
	if s := next(t, status); s.State != svc.StopPending || s.WaitHint == 0 || s.CheckPoint == 0 {
		t.Fatalf("stop status = %+v", s)
	}
	select {
	case r := <-result:
		t.Fatalf("Execute returned %v before the teardown finished", r)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if r := <-result; r != [2]uint32{0, 0} {
		t.Fatalf("result = %v, want a clean exit", r)
	}
}

func TestHandlerShutdownIsAStop(t *testing.T) {
	req, status, result := drive(t, func(ctx context.Context) error { <-ctx.Done(); return nil })
	next(t, status)
	next(t, status)
	req <- svc.ChangeRequest{Cmd: svc.Shutdown}
	if s := next(t, status); s.State != svc.StopPending {
		t.Fatalf("status = %+v", s)
	}
	if r := <-result; r != [2]uint32{0, 0} {
		t.Fatalf("result = %v", r)
	}
}

func TestHandlerReportsAFailedRunAsAServiceSpecificError(t *testing.T) {
	_, _, result := drive(t, func(context.Context) error { return errors.New("token rejected") })
	if r := <-result; r != [2]uint32{1, 1} {
		t.Fatalf("result = %v, want service-specific exit code 1", r)
	}
}

func TestHandlerExitsCleanlyWhenRunReturnsNil(t *testing.T) {
	// For example `run` found another instance and exited 0.
	_, _, result := drive(t, func(context.Context) error { return nil })
	if r := <-result; r != [2]uint32{0, 0} {
		t.Fatalf("result = %v", r)
	}
}

func TestDescribeExit(t *testing.T) {
	if got := describeExit(svc.Status{Win32ExitCode: 0}); got != "exit code 0" {
		t.Errorf("got %q", got)
	}
	if got := describeExit(svc.Status{Win32ExitCode: 1066, ServiceSpecificExitCode: 1}); got != "`run` failed with exit code 1" {
		t.Errorf("got %q", got)
	}
	if got := describeExit(svc.Status{Win32ExitCode: 1069}); got == "" {
		t.Error("empty")
	}
}

func TestServiceStatusOfAMissingServiceIsNotAnError(t *testing.T) {
	// Status opens the service read-only, so this needs no elevation. A name no
	// one would register must not exist.
	st, err := NewService("sbx-runner-test-does-not-exist").Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if st.Registered {
		t.Fatalf("status = %+v", st)
	}
}

func TestServiceStatusOfARealServiceWithoutElevation(t *testing.T) {
	// The Windows Event Log service exists on every host and is running.
	st, err := NewService("EventLog").Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !st.Registered || !st.Running || st.State != "Running" || st.User == "" {
		t.Fatalf("status = %+v", st)
	}
}
