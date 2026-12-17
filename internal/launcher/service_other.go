//go:build !windows

package launcher

import (
	"context"
	"errors"
	"time"
)

var errNotWindows = errors.New("Windows services are only available on Windows")

// Service is the Windows service launcher; it only works on Windows.
type Service struct {
	Name      string
	PollEvery time.Duration
}

// NewService returns a launcher for the service called name.
func NewService(name string) *Service { return &Service{Name: name} }

// Kind implements Launcher.
func (s *Service) Kind() string { return "Windows service" }

// Register implements Launcher.
func (s *Service) Register(context.Context, Spec) error { return errNotWindows }

// Unregister implements Launcher.
func (s *Service) Unregister(context.Context) error { return errNotWindows }

// Start implements Launcher.
func (s *Service) Start(context.Context) error { return errNotWindows }

// Stop implements Launcher.
func (s *Service) Stop(context.Context, time.Duration) (bool, error) { return false, errNotWindows }

// Status implements Launcher.
func (s *Service) Status(context.Context) (Status, error) { return Status{}, errNotWindows }

// IsService is always false off Windows.
func IsService() bool { return false }

// RunService is only available on Windows.
func RunService(string, func(ctx context.Context) error) error { return errNotWindows }
