package metrics

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/camalot/forgejo-sbx-runner/internal/supervisor"
)

const rl = `runner="host-a",runner_labels="windows-latest,gpu"`

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newTest() (*Collector, *clock) {
	ck := &clock{t: time.Unix(1_000_000, 0)}
	return newCollector("v1.2.3", Identity{Name: "host-a", Labels: []string{"windows-latest", "gpu"}}, ck.now), ck
}

func TestStateAndDuration(t *testing.T) {
	c, ck := newTest()
	c.StateChanged(supervisor.StateRegistering)
	ck.t = ck.t.Add(2 * time.Second)
	c.StateChanged(supervisor.StateRunningJob)
	ck.t = ck.t.Add(90 * time.Second)
	c.StateChanged(supervisor.StateTearingDown)

	if got := testutil.ToFloat64(c.state.WithLabelValues("tearing-down")); got != 1 {
		t.Errorf("tearing-down = %v, want 1", got)
	}
	if got := testutil.ToFloat64(c.state.WithLabelValues("running-job")); got != 0 {
		t.Errorf("running-job = %v, want 0", got)
	}
	body := scrape(t, c)
	for _, want := range []string{
		`sbx_runner_state_duration_seconds_sum{` + rl + `,state="running-job"} 90`,
		`sbx_runner_state_duration_seconds_count{` + rl + `,state="registering"} 1`,
		`sbx_runner_build_info{` + rl + `,version="v1.2.3"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("scrape lacks %q", want)
		}
	}
}

func TestRepeatedStateIsNotANewVisit(t *testing.T) {
	c, _ := newTest()
	c.StateChanged(supervisor.StateBooting)
	c.StateChanged(supervisor.StateBooting)
	c.StateChanged(supervisor.StateWaiting)
	if !strings.Contains(scrape(t, c), `sbx_runner_state_duration_seconds_count{`+rl+`,state="booting"} 1`) {
		t.Error("booting should have been observed once")
	}
}

func TestCycleAccounting(t *testing.T) {
	c, ck := newTest()
	c.CycleFinished(supervisor.CycleResult{Outcome: supervisor.OutcomeFailed, Err: errors.New("boom")})
	c.CycleFinished(supervisor.CycleResult{Outcome: supervisor.OutcomeIdleTimeout, TeardownErr: errors.New("stuck")})
	if got := testutil.ToFloat64(c.consecutive); got != 2 {
		t.Fatalf("consecutive = %v, want 2", got)
	}
	if got := testutil.ToFloat64(c.teardownFails); got != 1 {
		t.Errorf("teardown failures = %v, want 1", got)
	}
	c.CycleFinished(supervisor.CycleResult{Outcome: supervisor.OutcomeCanceled})
	if got := testutil.ToFloat64(c.consecutive); got != 2 {
		t.Errorf("a cancelled cycle changed consecutive to %v", got)
	}
	ck.t = ck.t.Add(time.Minute)
	c.CycleFinished(supervisor.CycleResult{Outcome: supervisor.OutcomeJob, JobPickedUp: true, ExitCode: 1})
	if got := testutil.ToFloat64(c.consecutive); got != 0 {
		t.Errorf("consecutive after a job = %v, want 0 (a failing job is not a failing runner)", got)
	}
	if got := testutil.ToFloat64(c.lastSuccess); got != float64(ck.t.Unix()) {
		t.Errorf("last success = %v, want %v", got, ck.t.Unix())
	}
	if got := testutil.ToFloat64(c.cycles.WithLabelValues("failed")); got != 1 {
		t.Errorf("failed cycles = %v, want 1", got)
	}
}

func TestJobsHandledCountsPickedUpJobsOnly(t *testing.T) {
	c, _ := newTest()
	c.CycleFinished(supervisor.CycleResult{Outcome: supervisor.OutcomeIdleTimeout})
	c.CycleFinished(supervisor.CycleResult{Outcome: supervisor.OutcomeFailed})
	c.CycleFinished(supervisor.CycleResult{Outcome: supervisor.OutcomeJob, JobPickedUp: true, ExitCode: 1})
	c.CycleFinished(supervisor.CycleResult{Outcome: supervisor.OutcomeJobTimeout, JobPickedUp: true})
	if got := testutil.ToFloat64(c.jobsHandled); got != 2 {
		t.Errorf("jobs handled = %v, want 2", got)
	}
}

func TestBootstrapSeconds(t *testing.T) {
	c, _ := newTest()
	c.CycleFinished(supervisor.CycleResult{Outcome: supervisor.OutcomeFailed}) // did not report
	if got := testutil.ToFloat64(c.bootstrapLast); got != 0 {
		t.Fatalf("bootstrap gauge = %v before any report", got)
	}
	a, b := 28.5, 31.5
	c.CycleFinished(supervisor.CycleResult{Outcome: supervisor.OutcomeJob, BootstrapSeconds: &a})
	c.CycleFinished(supervisor.CycleResult{Outcome: supervisor.OutcomeIdleTimeout, BootstrapSeconds: &b})
	c.CycleFinished(supervisor.CycleResult{Outcome: supervisor.OutcomeFailed}) // keeps the last value
	if got := testutil.ToFloat64(c.bootstrapLast); got != 31.5 {
		t.Errorf("bootstrap gauge = %v, want 31.5", got)
	}
	body := scrape(t, c)
	for _, want := range []string{"sbx_runner_bootstrap_duration_seconds_sum{", "} 60\n", "sbx_runner_bootstrap_duration_seconds_count{"} {
		if !strings.Contains(body, want) {
			t.Errorf("scrape lacks %q", want)
		}
	}
}

func TestEverySeriesCarriesTheRunnerLabels(t *testing.T) {
	c, _ := newTest()
	c.StateChanged(supervisor.StateBooting)
	c.CycleFinished(supervisor.CycleResult{Outcome: supervisor.OutcomeJob, JobPickedUp: true})
	const want = rl
	for _, line := range strings.Split(scrape(t, c), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !strings.Contains(line, want) {
			t.Errorf("series without the runner labels: %s", line)
		}
	}
}

func TestHandler(t *testing.T) {
	c, _ := newTest()
	srv := httptest.NewServer(c.Handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	resp, err = http.Get(srv.URL + "/other")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("/other status %d, want 404", resp.StatusCode)
	}
}

func scrape(t *testing.T, c *Collector) string {
	t.Helper()
	rec := httptest.NewRecorder()
	c.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return rec.Body.String()
}
