//go:build windows

package instance

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"
)

func testName(t *testing.T) string {
	t.Helper()
	return fmt.Sprintf(`Local\sbx-runner-test-%d-%d`, os.Getpid(), time.Now().UnixNano())
}

func TestAcquireExcludesAndReleases(t *testing.T) {
	name := testName(t)
	release, acquired, err := Acquire(name)
	if err != nil || !acquired {
		t.Fatalf("first acquire: acquired=%v err=%v", acquired, err)
	}
	defer release()
	if _, acquired, err := Acquire(name); err != nil || acquired {
		t.Fatalf("second acquire: acquired=%v err=%v", acquired, err)
	}
	release()
	release()
	releaseAgain, acquired, err := Acquire(name)
	if err != nil || !acquired {
		t.Fatalf("acquire after release: acquired=%v err=%v", acquired, err)
	}
	releaseAgain()
}

func TestWatchStopAndSignal(t *testing.T) {
	name := testName(t)
	if err := SignalStop(name); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("signal absent runner: %v", err)
	}
	ctx, cancel, err := WatchStop(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	if _, _, err := WatchStop(context.Background(), name); err == nil {
		t.Fatal("duplicate watcher succeeded")
	}
	if err := SignalStop(name); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("stop signal did not cancel context")
	}
	cancel()
	if err := SignalStop(name); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("signal after watcher closes: %v", err)
	}
}

func TestWatchStopParentCancellation(t *testing.T) {
	name := testName(t)
	parent, cancelParent := context.WithCancel(context.Background())
	ctx, cancel, err := WatchStop(parent, name)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	cancelParent()
	<-ctx.Done()
	cancel()
	if err := SignalStop(name); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("event not closed after cancellation: %v", err)
	}
}

func TestSynchronizationAcrossProcesses(t *testing.T) {
	if name := os.Getenv("SBX_INSTANCE_TEST_NAME"); name != "" {
		if _, acquired, err := Acquire(name); err != nil || acquired {
			t.Fatalf("child acquire: acquired=%v err=%v", acquired, err)
		}
		if err := SignalStop(name + "-stop"); err != nil {
			t.Fatal(err)
		}
		return
	}

	name := testName(t)
	release, acquired, err := Acquire(name)
	if err != nil || !acquired {
		t.Fatalf("parent acquire: acquired=%v err=%v", acquired, err)
	}
	defer release()
	ctx, cancel, err := WatchStop(context.Background(), name+"-stop")
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()

	cmd := exec.Command(os.Args[0], "-test.run=^TestSynchronizationAcrossProcesses$")
	cmd.Env = append(os.Environ(), "SBX_INSTANCE_TEST_NAME="+name)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("child process: %v\n%s", err, output)
	}
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("child did not signal stop event")
	}
}
