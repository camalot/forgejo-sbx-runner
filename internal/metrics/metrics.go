// Package metrics exposes the supervisor's progress in the Prometheus text
// format. A Collector is a supervisor.Observer: it derives everything from the
// state changes and finished cycles the supervisor already reports.
package metrics

import (
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/camalot/forgejo-sbx-runner/internal/supervisor"
)

const namespace = "sbx_runner"

var allStates = []supervisor.State{
	supervisor.StateRegistering, supervisor.StateBooting, supervisor.StateWaiting, supervisor.StateRunningJob,
	supervisor.StateTearingDown, supervisor.StateBackingOff, supervisor.StateStopped,
}

var allOutcomes = []supervisor.Outcome{
	supervisor.OutcomeJob, supervisor.OutcomeIdleTimeout, supervisor.OutcomeJobTimeout,
	supervisor.OutcomeFailed, supervisor.OutcomeCanceled,
}

// Identity says which runner the metrics belong to. Both values become constant
// labels on every series, so a dashboard over several hosts can filter on them.
type Identity struct {
	Name   string   // forgejo.name
	Labels []string // forgejo.labels, the labels workflows use in runs-on
}

// Collector records supervisor events as Prometheus metrics. Use New.
type Collector struct {
	reg *prometheus.Registry
	now func() time.Time

	state         *prometheus.GaugeVec
	stateDuration *prometheus.HistogramVec
	cycles        *prometheus.CounterVec
	teardownFails prometheus.Counter
	jobsHandled   prometheus.Counter
	bootstrapHist prometheus.Histogram
	bootstrapLast prometheus.Gauge
	consecutive   prometheus.Gauge
	lastSuccess   prometheus.Gauge

	mu        sync.Mutex
	cur       supervisor.State
	curSince  time.Time
	consecutN float64
}

// New returns a Collector with its own registry, which also carries the Go
// runtime and process metrics. version is exported as sbx_runner_build_info.
// Every series carries runner=id.Name and runner_labels=<id.Labels joined by
// commas>.
func New(version string, id Identity) *Collector { return newCollector(version, id, time.Now) }

func newCollector(version string, id Identity, now func() time.Time) *Collector {
	c := &Collector{reg: prometheus.NewRegistry(), now: now}
	reg := prometheus.WrapRegistererWith(prometheus.Labels{"runner": id.Name, "runner_labels": strings.Join(id.Labels, ",")}, c.reg)
	c.state = prometheus.NewGaugeVec(prometheus.GaugeOpts{Namespace: namespace, Name: "state",
		Help: "1 for the state the supervisor is in, 0 for the others."}, []string{"state"})
	c.stateDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{Namespace: namespace, Name: "state_duration_seconds",
		Help:    "Time spent in a supervisor state per visit. running-job is the job duration; waiting-for-job includes the tool installs.",
		Buckets: []float64{1, 5, 15, 30, 60, 120, 300, 900, 1800, 3600, 10800},
	}, []string{"state"})
	c.cycles = prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: namespace, Name: "cycles_total",
		Help: "Finished cycles by outcome: job, idle-timeout, job-timeout, failed, canceled."}, []string{"outcome"})
	c.teardownFails = prometheus.NewCounter(prometheus.CounterOpts{Namespace: namespace, Name: "teardown_failures_total",
		Help: "Cycles whose teardown left something behind."})
	c.jobsHandled = prometheus.NewCounter(prometheus.CounterOpts{Namespace: namespace, Name: "jobs_handled_total",
		Help: "Jobs this runner picked up, whatever their result (the result is only visible in Forgejo)."})
	c.bootstrapHist = prometheus.NewHistogram(prometheus.HistogramOpts{Namespace: namespace, Name: "bootstrap_duration_seconds",
		Help:    "Guest bootstrap time (tool installs) per cycle, as the guest reported it. Cycles whose bootstrap did not finish are not counted.",
		Buckets: []float64{5, 10, 20, 30, 45, 60, 90, 120, 180, 300},
	})
	c.bootstrapLast = prometheus.NewGauge(prometheus.GaugeOpts{Namespace: namespace, Name: "bootstrap_seconds",
		Help: "Guest bootstrap time of the most recent cycle that reported it; 0 until one has."})
	c.consecutive = prometheus.NewGauge(prometheus.GaugeOpts{Namespace: namespace, Name: "consecutive_failures",
		Help: "Cycles in a row that could not run a job or failed teardown."})
	c.lastSuccess = prometheus.NewGauge(prometheus.GaugeOpts{Namespace: namespace, Name: "last_success_timestamp_seconds",
		Help: "Unix time of the last cycle that did not fail; 0 if none yet."})
	build := prometheus.NewGaugeVec(prometheus.GaugeOpts{Namespace: namespace, Name: "build_info",
		Help: "Always 1; the version is a label."}, []string{"version"})
	start := prometheus.NewGauge(prometheus.GaugeOpts{Namespace: namespace, Name: "start_time_seconds",
		Help: "Unix time this process started."})

	reg.MustRegister(c.state, c.stateDuration, c.cycles, c.teardownFails, c.jobsHandled, c.bootstrapHist, c.bootstrapLast, c.consecutive, c.lastSuccess, build, start,
		collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))

	build.WithLabelValues(version).Set(1)
	t := now()
	start.Set(float64(t.Unix()))
	for _, s := range allStates {
		c.state.WithLabelValues(string(s)).Set(0)
	}
	for _, o := range allOutcomes { // so every series exists from the start
		c.cycles.WithLabelValues(o.String())
	}
	c.cur, c.curSince = "", t
	return c
}

// StateChanged implements supervisor.Observer. It closes the duration of the
// state being left and marks the new one.
func (c *Collector) StateChanged(st supervisor.State) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if st == c.cur {
		return
	}
	t := c.now()
	if c.cur != "" && c.cur != supervisor.StateStopped {
		c.stateDuration.WithLabelValues(string(c.cur)).Observe(t.Sub(c.curSince).Seconds())
		c.state.WithLabelValues(string(c.cur)).Set(0)
	}
	c.state.WithLabelValues(string(st)).Set(1)
	c.cur, c.curSince = st, t
}

// CycleFinished implements supervisor.Observer. Failure accounting matches the
// health file: a cancelled cycle is neither a failure nor a success.
func (c *Collector) CycleFinished(res supervisor.CycleResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cycles.WithLabelValues(res.Outcome.String()).Inc()
	if res.JobPickedUp {
		c.jobsHandled.Inc()
	}
	if res.BootstrapSeconds != nil {
		c.bootstrapHist.Observe(*res.BootstrapSeconds)
		c.bootstrapLast.Set(*res.BootstrapSeconds)
	}
	if res.TeardownErr != nil {
		c.teardownFails.Inc()
	}
	switch {
	case res.Outcome == supervisor.OutcomeCanceled:
	case res.NeedsBackoff():
		c.consecutN++
	default:
		c.consecutN = 0
		c.lastSuccess.Set(float64(c.now().Unix()))
	}
	c.consecutive.Set(c.consecutN)
}

// Handler serves GET /metrics.
func (c *Collector) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(c.reg, promhttp.HandlerOpts{}))
	return mux
}
