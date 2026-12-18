//go:build windows

package instance

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"unsafe"

	"github.com/camalot/forgejo-sbx-runner/internal/winacl"
	"golang.org/x/sys/windows"
)

func securityAttributes() (*windows.SecurityAttributes, error) {
	sid, err := winacl.CurrentUserSID()
	if err != nil {
		return nil, fmt.Errorf("get current user SID: %w", err)
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;GA;;;" + sid + ")")
	if err != nil {
		return nil, fmt.Errorf("create synchronization security descriptor: %w", err)
	}
	return &windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: sd,
	}, nil
}

// Acquire keeps a named mutex alive until release. Existing or inaccessible
// mutexes mean another process already holds the run lock.
func Acquire(name string) (release func(), acquired bool, err error) {
	attrs, err := securityAttributes()
	if err != nil {
		return nil, false, err
	}
	n, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, false, fmt.Errorf("invalid lock name: %w", err)
	}
	handle, err := windows.CreateMutex(attrs, false, n)
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		closeHandle(handle)
		return nil, false, nil
	}
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("create run lock: %w", err)
	}
	var once sync.Once
	return func() { once.Do(func() { closeHandle(handle) }) }, true, nil
}

// WatchStop cancels the returned context when the named event is signaled.
func WatchStop(parent context.Context, name string) (context.Context, context.CancelFunc, error) {
	attrs, err := securityAttributes()
	if err != nil {
		return nil, nil, err
	}
	n, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid stop event name: %w", err)
	}
	handle, err := windows.CreateEvent(attrs, 1, 0, n)
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		closeHandle(handle)
		return nil, nil, fmt.Errorf("stop event %q already exists: %w", name, err)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("create stop event: %w", err)
	}

	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer closeHandle(handle)
		defer cancel()
		for {
			if ctx.Err() != nil {
				return
			}
			result, err := windows.WaitForSingleObject(handle, 100)
			if err != nil {
				slog.Error("wait for runner stop event", "error", err)
				return
			}
			if result == windows.WAIT_OBJECT_0 {
				return
			}
			if result != uint32(windows.WAIT_TIMEOUT) {
				slog.Error("unexpected runner stop event wait result", "result", result)
				return
			}
		}
	}()
	return ctx, func() {
		cancel()
		<-done
	}, nil
}

// SignalStop asks a running runner to stop gracefully.
func SignalStop(name string) error {
	n, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return fmt.Errorf("invalid stop event name: %w", err)
	}
	handle, err := windows.OpenEvent(windows.EVENT_MODIFY_STATE, false, n)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return ErrNotRunning
	}
	if err != nil {
		return fmt.Errorf("open stop event: %w", err)
	}
	defer closeHandle(handle)
	if err := windows.SetEvent(handle); err != nil {
		return fmt.Errorf("signal stop event: %w", err)
	}
	return nil
}

func closeHandle(handle windows.Handle) {
	if err := windows.CloseHandle(handle); err != nil {
		slog.Error("close runner synchronization handle", "error", err)
	}
}
