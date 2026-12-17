//go:build windows

package launcher

import (
	"context"
	"errors"
	"fmt"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

// Service is the Windows service launcher.
type Service struct {
	Name string
	// PollEvery is how often Start and Stop check the service state. Default 1s.
	PollEvery time.Duration
}

// NewService returns a launcher for the service called name.
func NewService(name string) *Service { return &Service{Name: name} }

// Kind implements Launcher.
func (s *Service) Kind() string { return "Windows service" }

func (s *Service) every() time.Duration {
	if s.PollEvery > 0 {
		return s.PollEvery
	}
	return time.Second
}

// open connects to the Service Control Manager and opens the service with full
// access, which needs an elevated prompt. A service that does not exist returns
// (nil, nil, nil).
func (s *Service) open() (*mgr.Mgr, *mgr.Service, error) {
	m, err := mgr.Connect()
	if err != nil {
		return nil, nil, fmt.Errorf("connect to the Service Control Manager (this needs an elevated prompt): %w", err)
	}
	sv, err := m.OpenService(s.Name)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		_ = m.Disconnect()
		return nil, nil, nil
	}
	if err != nil {
		_ = m.Disconnect()
		return nil, nil, fmt.Errorf("open the service: %w", err)
	}
	return m, sv, nil
}

// openReadOnly is open with only the rights to query, which any user has.
func (s *Service) openReadOnly() (*mgr.Mgr, *mgr.Service, error) {
	h, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return nil, nil, fmt.Errorf("connect to the Service Control Manager: %w", err)
	}
	m := &mgr.Mgr{Handle: h}
	name, err := windows.UTF16PtrFromString(s.Name)
	if err != nil {
		_ = m.Disconnect()
		return nil, nil, err
	}
	sh, err := windows.OpenService(h, name, windows.SERVICE_QUERY_STATUS|windows.SERVICE_QUERY_CONFIG)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		_ = m.Disconnect()
		return nil, nil, nil
	}
	if err != nil {
		_ = m.Disconnect()
		return nil, nil, fmt.Errorf("open the service: %w", err)
	}
	return m, &mgr.Service{Name: s.Name, Handle: sh}, nil
}

// Register implements Launcher. The service starts automatically (delayed, so the
// virtualization stack is up), runs as the given account, and is restarted three
// times a minute apart when it fails, including when `run` exits with an error.
func (s *Service) Register(_ context.Context, spec Spec) error {
	if spec.Password == "" {
		return errors.New("a password is required")
	}
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("connect to the Service Control Manager (this needs an elevated prompt): %w", err)
	}
	defer func() { _ = m.Disconnect() }()

	if existing, err := m.OpenService(s.Name); err == nil {
		_ = existing.Close()
		return fmt.Errorf("the %s %q is %w", s.Kind(), s.Name, ErrAlreadyRegistered)
	}

	sv, err := m.CreateService(s.Name, spec.Exe, mgr.Config{
		DisplayName:      "Forgejo Sandbox Runner",
		Description:      spec.Description,
		StartType:        mgr.StartAutomatic,
		DelayedAutoStart: true,
		ServiceStartName: spec.User,
		Password:         spec.Password,
	}, spec.Args...)
	if err != nil {
		return fmt.Errorf("create the service: %w", err)
	}
	defer func() { _ = sv.Close() }()

	restart := mgr.RecoveryAction{Type: mgr.ServiceRestart, Delay: time.Minute}
	if err := sv.SetRecoveryActions([]mgr.RecoveryAction{restart, restart, restart}, 24*60*60); err != nil {
		_ = sv.Delete()
		return fmt.Errorf("set the recovery actions: %w", err)
	}
	// Without this, `run` exiting with an error code is not a "failure" to the SCM.
	if err := sv.SetRecoveryActionsOnNonCrashFailures(true); err != nil {
		_ = sv.Delete()
		return fmt.Errorf("set the recovery actions: %w", err)
	}
	return nil
}

// Unregister implements Launcher.
func (s *Service) Unregister(context.Context) error {
	m, sv, err := s.open()
	if err != nil {
		return err
	}
	if sv == nil {
		return fmt.Errorf("the %s %q is not registered", s.Kind(), s.Name)
	}
	defer func() { _ = m.Disconnect() }()
	defer func() { _ = sv.Close() }()
	if err := sv.Delete(); err != nil {
		return fmt.Errorf("delete the service: %w", err)
	}
	return nil
}

// Start implements Launcher. It waits for the service to report Running, so a
// service that stops straight away (a wrong password, a failed preflight) is an
// error here instead of a surprise later.
func (s *Service) Start(ctx context.Context) error {
	m, sv, err := s.open()
	if err != nil {
		return err
	}
	if sv == nil {
		return fmt.Errorf("the %s %q is not registered", s.Kind(), s.Name)
	}
	defer func() { _ = m.Disconnect() }()
	defer func() { _ = sv.Close() }()

	if err := sv.Start(); err != nil {
		return fmt.Errorf("start the service: %w%s", err, startHint(err))
	}
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		st, err := sv.Query()
		if err != nil {
			return fmt.Errorf("query the service: %w", err)
		}
		switch st.State {
		case svc.Running:
			return nil
		case svc.Stopped:
			return fmt.Errorf("the service stopped right after starting (%s): see the log file", describeExit(st))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(s.every()):
		}
	}
	return errors.New("the service did not reach the Running state within 30 seconds")
}

func startHint(err error) string {
	switch {
	case errors.Is(err, windows.ERROR_SERVICE_LOGON_FAILED):
		return ": the account's password is wrong, or it lacks the \"Log on as a service\" right (secpol.msc, Local Policies, User Rights Assignment)"
	default:
		return ""
	}
}

// Stop implements Launcher. The service handler turns the stop request into the
// same graceful shutdown as Ctrl+C and reports StopPending while it tears down.
func (s *Service) Stop(ctx context.Context, timeout time.Duration) (bool, error) {
	m, sv, err := s.open()
	if err != nil {
		return false, err
	}
	if sv == nil {
		return false, fmt.Errorf("the %s %q is not registered", s.Kind(), s.Name)
	}
	defer func() { _ = m.Disconnect() }()
	defer func() { _ = sv.Close() }()

	st, err := sv.Query()
	if err != nil {
		return false, fmt.Errorf("query the service: %w", err)
	}
	if st.State == svc.Stopped {
		return false, nil
	}
	if _, err := sv.Control(svc.Stop); err != nil && !errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE) {
		return false, fmt.Errorf("stop the service: %w", err)
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		st, err := sv.Query()
		if err != nil {
			return false, fmt.Errorf("query the service: %w", err)
		}
		if st.State == svc.Stopped {
			return false, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(s.every()):
		}
	}
	return false, fmt.Errorf("the service did not stop within %s; it is still tearing down. Check again with `service status`", timeout)
}

// Status implements Launcher.
func (s *Service) Status(context.Context) (Status, error) {
	m, sv, err := s.openReadOnly()
	if err != nil {
		return Status{}, err
	}
	if sv == nil {
		return Status{}, nil
	}
	defer func() { _ = m.Disconnect() }()
	defer func() { _ = sv.Close() }()

	st, err := sv.Query()
	if err != nil {
		return Status{}, fmt.Errorf("query the service: %w", err)
	}
	cfg, err := sv.Config()
	if err != nil {
		return Status{}, fmt.Errorf("read the service configuration: %w", err)
	}
	out := Status{Registered: true, State: stateName(st.State), Running: st.State == svc.Running, User: cfg.ServiceStartName}
	if st.State == svc.Stopped {
		out.LastResult = describeExit(st)
	}
	return out, nil
}

func stateName(s svc.State) string {
	switch s {
	case svc.Stopped:
		return "Stopped"
	case svc.StartPending:
		return "StartPending"
	case svc.StopPending:
		return "StopPending"
	case svc.Running:
		return "Running"
	case svc.ContinuePending:
		return "ContinuePending"
	case svc.PausePending:
		return "PausePending"
	case svc.Paused:
		return "Paused"
	default:
		return fmt.Sprintf("State(%d)", uint32(s))
	}
}

// describeExit says how a stopped service ended.
func describeExit(st svc.Status) string {
	const serviceSpecific = 1066 // ERROR_SERVICE_SPECIFIC_ERROR
	switch st.Win32ExitCode {
	case 0:
		return "exit code 0"
	case serviceSpecific:
		return fmt.Sprintf("`run` failed with exit code %d", st.ServiceSpecificExitCode)
	default:
		return fmt.Sprintf("Windows error %d (%v)", st.Win32ExitCode, windows.Errno(st.Win32ExitCode))
	}
}

// IsService reports whether this process was started by the Service Control Manager.
func IsService() bool {
	ok, err := svc.IsWindowsService()
	return err == nil && ok
}

// stopPendingHint is how long the SCM waits for each StopPending update before it
// considers the service hung. The handler reports progress more often than this.
const (
	stopWaitHint   = 30 * time.Second
	stopCheckEvery = 5 * time.Second
)

// RunService runs `run` under the Service Control Manager. It returns when the
// service has stopped. A stop request cancels the context passed to run, and the
// service reports StopPending until run has finished its teardown.
func RunService(name string, run func(ctx context.Context) error) error {
	return svc.Run(name, &handler{run: run})
}

type handler struct {
	run func(ctx context.Context) error
}

// Execute implements svc.Handler.
func (h *handler) Execute(_ []string, req <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	const accepted = svc.AcceptStop | svc.AcceptShutdown
	status <- svc.Status{State: svc.StartPending}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- h.run(ctx) }()
	status <- svc.Status{State: svc.Running, Accepts: accepted}

	for {
		select {
		case err := <-done:
			if err != nil {
				return true, 1 // a service-specific exit code; recovery restarts it
			}
			return false, 0
		case c := <-req:
			switch c.Cmd {
			case svc.Interrogate:
				status <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				cancel()
				return h.waitForTeardown(done, status)
			}
		}
	}
}

// waitForTeardown reports StopPending, with a rising checkpoint so the SCM does not
// give up, until run returns.
func (h *handler) waitForTeardown(done <-chan error, status chan<- svc.Status) (bool, uint32) {
	check := uint32(1)
	status <- svc.Status{State: svc.StopPending, CheckPoint: check, WaitHint: uint32(stopWaitHint / time.Millisecond)}
	tick := time.NewTicker(stopCheckEvery)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			if err != nil {
				return true, 1
			}
			return false, 0
		case <-tick.C:
			check++
			status <- svc.Status{State: svc.StopPending, CheckPoint: check, WaitHint: uint32(stopWaitHint / time.Millisecond)}
		}
	}
}
