package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"time"
)

// wsb.exe exit codes observed with version 0.8.114.0. wsb.exe exits 0 for any
// guest exit code (that is in the JSON), so these only describe wsb itself.
const (
	wsbExitNotFound = 13  // sandbox id not found
	wsbExitBusy     = 246 // CO_E_APPSINGLEUSE: a sandbox is already running
)

// ErrBusy means Windows Sandbox refused to start because one is already running.
var ErrBusy = errors.New("another Windows Sandbox is already running")

// readyCommand is the guest command used to probe that the sandbox accepts exec.
const readyCommand = "cmd /c exit 0"

// WSBOptions configures a WSB driver. Zero values select the defaults noted.
type WSBOptions struct {
	Exe           string        // wsb executable; default "wsb.exe" from PATH
	ReadyInterval time.Duration // wait between readiness probes; default 2s
	StopInterval  time.Duration // wait between checks that a stopped sandbox is gone; default 500ms
	// Run executes wsb with args. Tests replace it; the default runs Exe.
	Run func(ctx context.Context, args ...string) (RunResult, error)
	// Reaper finds and ends leftover Windows Sandbox server processes of the
	// current account. Tests replace it; the default uses the process list.
	Reaper ServerReaper
}

// RunResult is the outcome of one wsb.exe invocation that ran to completion.
type RunResult struct {
	Stdout   string
	Stderr   string
	ExitCode int // wsb.exe's own exit code
}

// WSB is a Driver that drives Windows Sandbox through wsb.exe.
type WSB struct {
	run           func(ctx context.Context, args ...string) (RunResult, error)
	readyInterval time.Duration
	stopInterval  time.Duration
	reaper        ServerReaper
	onReap        func(pids []int)
}

var (
	_ Driver       = (*WSB)(nil)
	_ Lister       = (*WSB)(nil)
	_ ServerReaper = (*WSB)(nil)
)

// NewWSB returns a Driver backed by wsb.exe.
func NewWSB(opt WSBOptions) *WSB {
	if opt.Exe == "" {
		opt.Exe = "wsb.exe"
	}
	if opt.ReadyInterval <= 0 {
		opt.ReadyInterval = 2 * time.Second
	}
	if opt.StopInterval <= 0 {
		opt.StopInterval = 500 * time.Millisecond
	}
	if opt.Run == nil {
		opt.Run = osRunner(opt.Exe)
	}
	if opt.Reaper == nil {
		opt.Reaper = newOSReaper()
	}
	return &WSB{run: opt.Run, readyInterval: opt.ReadyInterval, stopInterval: opt.StopInterval, reaper: opt.Reaper}
}

// osRunner runs exe as a child process. A non-zero exit is a result, not an
// error; an error means the process could not run or ctx ended first.
func osRunner(exe string) func(context.Context, ...string) (RunResult, error) {
	return func(ctx context.Context, args ...string) (RunResult, error) {
		cmd := exec.CommandContext(ctx, exe, args...) //nolint:gosec // G204: exe is the operator-configured wsb path; args are passed as argv, not through a shell
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		cmd.WaitDelay = 5 * time.Second // do not hang on pipes held by grandchildren after a kill
		err := cmd.Run()
		if ctx.Err() != nil {
			return RunResult{}, ctx.Err()
		}
		res := RunResult{Stdout: stdout.String(), Stderr: stderr.String()}
		var ee *exec.ExitError
		switch {
		case errors.As(err, &ee):
			res.ExitCode = ee.ExitCode()
		case err != nil:
			return RunResult{}, err
		}
		return res, nil
	}
}

// wsb runs a wsb subcommand with --raw and returns its stdout, turning a
// non-zero wsb exit code into an error that carries wsb's message.
func (d *WSB) wsb(ctx context.Context, args ...string) (RunResult, error) {
	res, err := d.run(ctx, append([]string{args[0], "--raw"}, args[1:]...)...)
	if err != nil {
		return RunResult{}, fmt.Errorf("wsb %s: %w", args[0], err)
	}
	if res.ExitCode != 0 {
		return res, &wsbError{op: args[0], code: res.ExitCode, msg: strings.TrimSpace(res.Stderr)}
	}
	return res, nil
}

type wsbError struct {
	op   string
	code int
	msg  string
}

func (e *wsbError) Error() string {
	if e.msg == "" {
		return fmt.Sprintf("wsb %s failed (exit %d)", e.op, e.code)
	}
	return fmt.Sprintf("wsb %s failed (exit %d): %s", e.op, e.code, e.msg)
}

func exitCodeOf(err error) (int, bool) {
	var we *wsbError
	if errors.As(err, &we) {
		return we.code, true
	}
	return 0, false
}

// list returns the ids of running sandboxes.
func (d *WSB) list(ctx context.Context) ([]string, error) {
	res, err := d.wsb(ctx, "list")
	if err != nil {
		return nil, err
	}
	var out struct {
		Environments []struct{ ID string } `json:"WindowsSandboxEnvironments"`
	}
	if err := json.Unmarshal([]byte(res.Stdout), &out); err != nil {
		return nil, fmt.Errorf("parse wsb list output: %w", err)
	}
	ids := make([]string, 0, len(out.Environments))
	for _, e := range out.Environments {
		ids = append(ids, e.ID)
	}
	return ids, nil
}

// List implements Lister.
func (d *WSB) List(ctx context.Context) ([]Handle, error) {
	ids, err := d.list(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Handle, 0, len(ids))
	for _, id := range ids {
		out = append(out, Handle{ID: id})
	}
	return out, nil
}

// Preflight checks that wsb.exe runs and that no sandbox is already running.
// Windows Sandbox allows one instance, so a leftover sandbox would make every
// Start fail. Edition, build and feature checks belong to `sbx-runner doctor`.
func (d *WSB) Preflight(ctx context.Context) error {
	ids, err := d.list(ctx)
	if err != nil {
		return fmt.Errorf("wsb.exe is not usable: %w", err)
	}
	if len(ids) > 0 {
		return fmt.Errorf("%w (ids: %s); stop it before starting sbx-runner", ErrBusy, strings.Join(ids, ", "))
	}
	return nil
}

// Start implements Driver. It runs `wsb start` with the configuration as an
// XML string, then probes `wsb exec -r System` until the guest answers.
func (d *WSB) Start(ctx context.Context, spec Spec) (Handle, error) {
	res, err := d.wsb(ctx, "start", "--config", spec.ConfigXML)
	if err != nil {
		if code, ok := exitCodeOf(err); ok {
			// wsb itself refused, so nothing was created.
			if code == wsbExitBusy {
				return Handle{}, fmt.Errorf("%w: %w", ErrBusy, err)
			}
			// A leftover server process makes every start fail. If we can end
			// one, try once more; a second refusal is final.
			if d.reapAfterRefusal(ctx) {
				res, err = d.wsb(ctx, "start", "--config", spec.ConfigXML)
				if err != nil {
					// The failed attempt can leave a server of its own behind.
					d.reapAfterRefusal(ctx)
				}
			}
		}
	}
	if err != nil {
		if _, ok := exitCodeOf(err); ok {
			return Handle{}, err
		}
		// wsb was killed or failed to report (for example the boot timeout hit
		// mid-start). The sandbox may exist without us knowing its id.
		return d.adopt(ctx), fmt.Errorf("start sandbox: %w", err)
	}

	var out struct{ ID string }
	if err := json.Unmarshal([]byte(res.Stdout), &out); err != nil || out.ID == "" {
		return d.adopt(ctx), fmt.Errorf("parse wsb start output %q: %v", strings.TrimSpace(res.Stdout), err)
	}
	h := Handle{ID: out.ID}

	if err := d.waitReady(ctx, h); err != nil {
		return h, err
	}
	return h, nil
}

// adopt finds a sandbox left behind by a failed Start so the caller can stop
// it. Preflight guarantees none was running beforehand, and only one can run,
// so a sandbox found now is ours. It uses its own short context because the
// Start context has usually expired by now.
func (d *WSB) adopt(ctx context.Context) Handle {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if ids, err := d.list(ctx); err == nil && len(ids) > 0 {
		return Handle{ID: ids[0]}
	}
	return Handle{}
}

// waitReady retries a trivial System exec until it succeeds or ctx ends.
func (d *WSB) waitReady(ctx context.Context, h Handle) error {
	var last error
	for {
		code, err := d.Exec(ctx, h, Command{Line: readyCommand})
		if err == nil && code == 0 {
			return nil
		}
		if err == nil {
			err = fmt.Errorf("probe exited with code %d", code)
		}
		last = err

		select {
		case <-ctx.Done():
			return fmt.Errorf("sandbox %s not ready: %w (last probe: %v)", h.ID, ctx.Err(), last)
		case <-time.After(d.readyInterval):
		}
	}
}

// Exec implements Driver. The guest exit code comes from wsb's JSON output;
// wsb.exe itself exits 0 whatever the guest returned.
func (d *WSB) Exec(ctx context.Context, h Handle, cmd Command) (int, error) {
	args := []string{"exec", "--id", h.ID, "-r", "System", "-c", cmd.Line}
	if cmd.WorkDir != "" {
		args = append(args, "-d", cmd.WorkDir)
	}
	res, err := d.wsb(ctx, args...)
	if err != nil {
		return 0, err
	}
	var out struct{ ExitCode *int }
	if err := json.Unmarshal([]byte(res.Stdout), &out); err != nil || out.ExitCode == nil {
		return 0, fmt.Errorf("parse wsb exec output %q: missing ExitCode", strings.TrimSpace(res.Stdout))
	}
	return *out.ExitCode, nil
}

// Stop implements Driver: stop the sandbox, then confirm it has left `wsb list`.
// A sandbox wsb no longer knows (exit 13) counts as stopped.
func (d *WSB) Stop(ctx context.Context, h Handle) error {
	if h.ID == "" {
		return nil
	}
	if _, err := d.wsb(ctx, "stop", "--id", h.ID); err != nil {
		if code, ok := exitCodeOf(err); !ok || code != wsbExitNotFound {
			return fmt.Errorf("stop sandbox %s: %w", h.ID, err)
		}
	}

	for {
		ids, err := d.list(ctx)
		if err != nil {
			return fmt.Errorf("confirm sandbox %s stopped: %w", h.ID, err)
		}
		if !slices.Contains(ids, h.ID) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("sandbox %s still listed after stop: %w", h.ID, ctx.Err())
		case <-time.After(d.stopInterval):
		}
	}
}

// Servers implements ServerReaper.
func (d *WSB) Servers(ctx context.Context) ([]int, error) { return d.reaper.Servers(ctx) }

// Kill implements ServerReaper.
func (d *WSB) Kill(ctx context.Context, pid int) error { return d.reaper.Kill(ctx, pid) }

// reapAfterRefusal ends leftover server processes after `wsb start` refused,
// and reports whether it ended any. It only acts when `wsb list` shows no
// sandbox: with one running, the server belongs to it. Errors are not fatal;
// the caller still has wsb's own error to report.
func (d *WSB) reapAfterRefusal(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	ids, err := d.list(ctx)
	if err != nil || len(ids) > 0 {
		return false
	}
	pids, err := d.reaper.Servers(ctx)
	if err != nil {
		return false
	}
	var ended []int
	for _, pid := range pids {
		if d.reaper.Kill(ctx, pid) == nil {
			ended = append(ended, pid)
		}
	}
	if len(ended) > 0 && d.onReap != nil {
		d.onReap(ended)
	}
	return len(ended) > 0
}

// OnReap sets a function called with the process ids each time a refused start
// leads to ending leftover server processes. Call it before the driver is used.
func (d *WSB) OnReap(fn func(pids []int)) { d.onReap = fn }
