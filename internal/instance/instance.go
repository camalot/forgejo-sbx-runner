// Package instance coordinates a single runner and its stop signal.
package instance

import "errors"

const (
	RunLockName   = `Global\sbx-runner-run`
	StopEventName = `Global\sbx-runner-stop`
)

// ErrNotRunning means the runner's stop event does not exist.
var ErrNotRunning = errors.New("runner is not running")
