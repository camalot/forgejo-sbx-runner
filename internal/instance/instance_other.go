//go:build !windows

package instance

import (
	"context"
	"errors"
)

var errNotWindows = errors.New("runner synchronization is only available on Windows")

func Acquire(string) (func(), bool, error) { return nil, false, errNotWindows }

func WatchStop(context.Context, string) (context.Context, context.CancelFunc, error) {
	return nil, nil, errNotWindows
}

func SignalStop(string) error { return errNotWindows }
