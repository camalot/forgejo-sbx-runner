package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/camalot/forgejo-sbx-runner/internal/health"
)

// runOnce runs `run` with extra args until the first cycle's exec, which cancels it.
func runOnce(t *testing.T, cfg string, extra ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	d := &fakeDriver{onExec: cancel}
	return execute(t, ctx, testApp(d), append([]string{"--config", cfg, "run"}, extra...)...)
}

func readHealth(t *testing.T, data string) health.Snapshot {
	t.Helper()
	s, err := health.Read(filepath.Join(data, "health.json"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestRunRecordsItsHealth(t *testing.T) {
	f := newFakeForgejo(t)
	cfg, data := writeConfig(t, f.URL)
	readyHost(t, data, "good-token")

	if out, err := runOnce(t, cfg); err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	s := readHealth(t, data)
	if s.State != "stopped" || s.PID != os.Getpid() || s.Cycles != 1 || s.ConsecutiveFailures != 0 || s.LastCycle == nil || s.LastCycle.Outcome != "canceled" {
		t.Errorf("health = %+v", s)
	}
	if rep := s.Evaluate(time.Now(), 0); rep.Status != health.LevelStopped {
		t.Errorf("a clean stop should read as stopped, got %s", rep.Status)
	}
}

func TestRunRecordsFailedCyclesInHealth(t *testing.T) {
	f := newFakeForgejo(t)
	cfg, data := writeConfig(t, f.URL)
	readyHost(t, data, "good-token")

	// Cancel from outside once the first failed cycle has been recorded.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if s, err := health.Read(filepath.Join(data, "health.json")); err == nil && s.Cycles > 0 {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	_, _ = execute(t, ctx, testApp(&fakeDriver{startErr: errors.New("wsb start failed")}), "--config", cfg, "run")
	if s := readHealth(t, data); s.ConsecutiveFailures == 0 || s.LastCycle == nil || s.LastCycle.Error == "" {
		t.Errorf("a failed cycle was not recorded: %+v", s)
	}
}

func TestRunWritesTheLogFile(t *testing.T) {
	f := newFakeForgejo(t)
	cfg, data := writeConfig(t, f.URL)
	readyHost(t, data, "good-token")
	logPath := filepath.Join(data, "logs", "run.log")

	out, err := runOnce(t, cfg, "--log-file", logPath)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	b, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"starting", "cycle finished", "stopped"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("log file missing %q:\n%s", want, b)
		}
	}
	if !strings.Contains(out, "cycle finished") {
		t.Error("the log should still go to standard error")
	}
	for _, secret := range []string{"good-token", "runner-token"} {
		if strings.Contains(string(b), secret) {
			t.Errorf("the log file leaks %q", secret)
		}
	}
}

func TestRunLogsAFailureToTheFileBecauseNobodyReadsStderr(t *testing.T) {
	f := newFakeForgejo(t)
	cfg, data := writeConfig(t, f.URL) // no token stored
	logPath := filepath.Join(data, "logs", "run.log")

	_, err := execute(t, context.Background(), testApp(&fakeDriver{}), "--config", cfg, "run", "--log-file", logPath)
	if err == nil {
		t.Fatal("run without a token succeeded")
	}
	b, _ := os.ReadFile(logPath)
	if !strings.Contains(string(b), "run failed") || !strings.Contains(string(b), "credential not found") {
		t.Errorf("log file = %q", b)
	}
}

func TestRunExitsZeroWhenAnotherRunIsActive(t *testing.T) {
	f := newFakeForgejo(t)
	cfg, data := writeConfig(t, f.URL)
	readyHost(t, data, "good-token")

	d := &fakeDriver{running: nil}
	a := testApp(d)
	a.lockRun = func() (func(), bool, error) { return func() {}, false, nil }
	out, err := execute(t, context.Background(), a, "--config", cfg, "run")
	if err != nil {
		t.Fatalf("run must exit 0 so the restart settings do not fire: %v", err)
	}
	if !strings.Contains(out, "already active") {
		t.Errorf("output = %q", out)
	}
	if len(d.calls) != 0 || len(f.requests) != 0 {
		t.Errorf("the second run touched the host: driver %v, forgejo %v", d.calls, f.requests)
	}
	if _, err := health.Read(filepath.Join(data, "health.json")); err == nil {
		t.Error("the second run overwrote the first one's health file")
	}
}

func TestRunStopsWhenTheStopSignalArrives(t *testing.T) {
	f := newFakeForgejo(t)
	cfg, data := writeConfig(t, f.URL)
	readyHost(t, data, "good-token")

	var signal context.CancelFunc
	d := &fakeDriver{onExec: func() { signal() }} // stands in for `schedule stop`
	a := testApp(d)
	a.watchStop = func(ctx context.Context) (context.Context, context.CancelFunc, error) {
		c, cancel := context.WithCancel(ctx)
		signal = cancel
		return c, cancel, nil
	}
	out, err := execute(t, context.Background(), a, "--config", cfg, "run")
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	if !d.has("stop new") || !strings.Contains(out, "stopped") {
		t.Errorf("the sandbox was not torn down after the stop signal: %v\n%s", d.calls, out)
	}
}

func TestRunServesHealthOverHTTP(t *testing.T) {
	f := newFakeForgejo(t)
	cfg, data := writeConfig(t, f.URL)
	readyHost(t, data, "good-token")

	// Pick a free loopback port, then give it to the config.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	fh, err := os.OpenFile(cfg, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fmt.Fprintf(fh, "health:\n  listen: %s\n", addr)
	_ = fh.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var status int
	var body []byte
	d := &fakeDriver{onExec: func() {
		resp, err := http.Get("http://" + addr + "/healthz") //nolint:noctx // test against a local listener
		if err == nil {
			status = resp.StatusCode
			body, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
		}
		cancel()
	}}
	out, err := execute(t, ctx, testApp(d), "--config", cfg, "run")
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	var rep health.Report
	if status != http.StatusOK || json.Unmarshal(body, &rep) != nil || rep.Status != health.LevelOK || rep.Snapshot.State != "waiting-for-job" {
		t.Errorf("/healthz while running = %d %s", status, body)
	}
	if _, err := http.Get("http://" + addr + "/healthz"); err == nil { //nolint:noctx,bodyclose // the listener must be closed after run returns
		t.Error("the health endpoint is still up after run returned")
	}
}

func TestRunFailsAtStartupWhenTheHealthPortIsTaken(t *testing.T) {
	f := newFakeForgejo(t)
	cfg, data := writeConfig(t, f.URL)
	readyHost(t, data, "good-token")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	fh, _ := os.OpenFile(cfg, os.O_APPEND|os.O_WRONLY, 0o600)
	_, _ = fmt.Fprintf(fh, "health:\n  listen: %s\n", ln.Addr())
	_ = fh.Close()

	d := &fakeDriver{}
	_, err = execute(t, context.Background(), testApp(d), "--config", cfg, "run")
	if err == nil || !strings.Contains(err.Error(), "health checks") {
		t.Fatalf("err = %v", err)
	}
	if d.has("start") {
		t.Error("a sandbox booted although the health endpoint could not start")
	}
}

func TestRunUnderTheServiceManagerLogsToTheFileOnly(t *testing.T) {
	f := newFakeForgejo(t)
	cfg, data := writeConfig(t, f.URL)
	readyHost(t, data, "good-token")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := &fakeDriver{onExec: cancel}
	a := testApp(d)
	a.inService = func() bool { return true }
	var serviceName string
	a.runService = func(name string, run func(ctx context.Context) error) error {
		serviceName = name
		return run(ctx) // the SCM handler would supply a context that a stop request cancels
	}
	out, err := execute(t, ctx, a, "--config", cfg, "run")
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	if serviceName != "sbx-runner" {
		t.Errorf("service name = %q", serviceName)
	}
	if out != "" {
		t.Errorf("a service has no console, but run wrote %q", out)
	}
	b, err := os.ReadFile(filepath.Join(data, "logs", "sbx-runner.log"))
	if err != nil || !strings.Contains(string(b), "cycle finished") {
		t.Errorf("default service log file: %v\n%s", err, b)
	}
}

func TestRunServesMetricsOverHTTP(t *testing.T) {
	f := newFakeForgejo(t)
	cfg, data := writeConfig(t, f.URL)
	readyHost(t, data, "good-token")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	fh, err := os.OpenFile(cfg, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fmt.Fprintf(fh, "metrics:\n  listen: %s\n", addr)
	_ = fh.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var status int
	var body []byte
	d := &fakeDriver{onExec: func() {
		resp, err := http.Get("http://" + addr + "/metrics") //nolint:noctx // test against a local listener
		if err == nil {
			status = resp.StatusCode
			body, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
		}
		cancel()
	}}
	out, err := execute(t, ctx, testApp(d), "--config", cfg, "run")
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	if status != http.StatusOK || !strings.Contains(string(body), `sbx_runner_state{runner="windows-sbx",runner_labels="windows-latest",state="waiting-for-job"} 1`) {
		t.Errorf("/metrics while running = %d\n%s", status, body)
	}
}

func TestRunFailsAtStartupWhenTheMetricsPortIsTaken(t *testing.T) {
	f := newFakeForgejo(t)
	cfg, data := writeConfig(t, f.URL)
	readyHost(t, data, "good-token")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	fh, _ := os.OpenFile(cfg, os.O_APPEND|os.O_WRONLY, 0o600)
	_, _ = fmt.Fprintf(fh, "metrics:\n  listen: %s\n", ln.Addr())
	_ = fh.Close()

	_, err = execute(t, context.Background(), testApp(&fakeDriver{}), "--config", cfg, "run")
	if err == nil || !strings.Contains(err.Error(), "metrics") {
		t.Fatalf("err = %v", err)
	}
}
