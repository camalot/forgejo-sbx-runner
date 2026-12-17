package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/camalot/forgejo-sbx-runner/internal/health"
)

func writeSnapshot(t *testing.T, data string, mutate func(*health.Snapshot)) {
	t.Helper()
	now := time.Now()
	s := health.Snapshot{PID: 4242, Version: "1.0.0", StartedAt: now.Add(-time.Hour), UpdatedAt: now, State: "waiting-for-job", StateSince: now.Add(-time.Minute), Cycles: 7}
	if mutate != nil {
		mutate(&s)
	}
	b, _ := json.Marshal(s)
	if err := os.MkdirAll(data, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, "health.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestHealthOK(t *testing.T) {
	cfg, data := writeConfig(t, "https://forgejo.example")
	writeSnapshot(t, data, func(s *health.Snapshot) {
		ok := time.Now().Add(-5 * time.Minute)
		s.LastSuccess = &ok
		s.LastCycle = &health.CycleInfo{At: ok, Outcome: "job", JobPickedUp: true, ExitCode: 3}
	})
	out, err := execute(t, context.Background(), testApp(&fakeDriver{}), "--config", cfg, "health")
	if err != nil {
		t.Fatalf("health: %v\n%s", err, out)
	}
	for _, want := range []string{"Status:", "ok", "waiting-for-job", "pid 4242", "7 (0 failed in a row)", "guest exit code 3", "Last ok:"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

func TestHealthExitsNonZeroWhenNotOK(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*health.Snapshot)
		args   []string
		want   string
	}{
		{"failing", func(s *health.Snapshot) {
			s.ConsecutiveFailures = 4
			s.LastCycle = &health.CycleInfo{At: time.Now(), Outcome: "failed", Error: "boot: timeout"}
		}, nil, "failing"},
		{"stale", func(s *health.Snapshot) { s.UpdatedAt = time.Now().Add(-10 * time.Minute) }, nil, "stale"},
		{"stopped", func(s *health.Snapshot) { s.State = "stopped" }, nil, "stopped"},
		{"custom stale limit", func(s *health.Snapshot) { s.UpdatedAt = time.Now().Add(-30 * time.Second) }, []string{"--stale-after", "10s"}, "stale"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, data := writeConfig(t, "https://forgejo.example")
			writeSnapshot(t, data, tt.mutate)
			out, err := execute(t, context.Background(), testApp(&fakeDriver{}), append([]string{"--config", cfg, "health"}, tt.args...)...)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v", err)
			}
			if !strings.Contains(out, "Status:") {
				t.Errorf("the report was not printed:\n%s", out)
			}
		})
	}
}

func TestHealthFailingShowsTheError(t *testing.T) {
	cfg, data := writeConfig(t, "https://forgejo.example")
	writeSnapshot(t, data, func(s *health.Snapshot) {
		s.ConsecutiveFailures = 3
		s.LastCycle = &health.CycleInfo{At: time.Now(), Outcome: "failed", Error: "boot: timeout"}
	})
	out, _ := execute(t, context.Background(), testApp(&fakeDriver{}), "--config", cfg, "health")
	if !strings.Contains(out, "3 cycles failed in a row: boot: timeout") {
		t.Errorf("output:\n%s", out)
	}
}

func TestHealthJSON(t *testing.T) {
	cfg, data := writeConfig(t, "https://forgejo.example")
	writeSnapshot(t, data, nil)
	out, err := execute(t, context.Background(), testApp(&fakeDriver{}), "--config", cfg, "health", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var rep health.Report
	if err := json.Unmarshal([]byte(out), &rep); err != nil || rep.Status != health.LevelOK || rep.Snapshot.PID != 4242 {
		t.Fatalf("json = %q (%v)", out, err)
	}
}

func TestHealthWithoutAFile(t *testing.T) {
	cfg, _ := writeConfig(t, "https://forgejo.example")
	_, err := execute(t, context.Background(), testApp(&fakeDriver{}), "--config", cfg, "health")
	if !errors.Is(err, health.ErrNoFile) {
		t.Fatalf("err = %v", err)
	}
}
