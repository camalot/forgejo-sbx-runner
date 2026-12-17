package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	"github.com/camalot/forgejo-sbx-runner/internal/health"
)

func newHealthCommand(a *app) *cobra.Command {
	var (
		asJSON     bool
		staleAfter time.Duration
	)

	cmd := &cobra.Command{
		Use:   "health",
		Short: "Show whether the runner is running and healthy",
		Long: "Read <data_dir>\\health.json, which `" + appName + " run` keeps current, and say whether the runner is\n" +
			"healthy. The command exits non-zero unless the status is ok, so a monitor can use it.\n\n" +
			"  ok       running, and recent cycles did not fail\n" +
			"  failing  running, but " + fmt.Sprint(health.FailingAfter) + " or more cycles in a row failed (Forgejo, the sandbox or the tools)\n" +
			"  stale    the file was not updated within --stale-after: the process has died or is hung\n" +
			"  stopped  the runner stopped cleanly\n\n" +
			"A job that fails is not a failing runner: only cycles that could not run a job count. The guest\n" +
			"exit code shown is not the job's result; that is in Forgejo.\n\n" +
			"With health.listen set, the running process also serves the same verdict on http://<listen>/healthz.\n" +
			"This command reads the file, so it works without that setting and after the process has gone.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			snap, err := health.Read(a.cfg.HealthFile())
			if err != nil {
				return err
			}
			rep := snap.Evaluate(time.Now(), staleAfter)
			out := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				if err := enc.Encode(rep); err != nil {
					return err
				}
			} else {
				printReport(out, rep, time.Now())
			}
			if !rep.Healthy() {
				return fmt.Errorf("the runner is %s", rep.Status)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the report as JSON")
	cmd.Flags().DurationVar(&staleAfter, "stale-after", health.DefaultStaleAfter, "how long without an update means the process is dead or hung")
	return cmd
}

// printReport writes rep for a person.
func printReport(w io.Writer, rep health.Report, now time.Time) {
	s := rep.Snapshot
	p := func(label, format string, args ...any) {
		_, _ = fmt.Fprintf(w, "%-12s"+format+"\n", append([]any{label + ":"}, args...)...)
	}
	p("Status", "%s", rep.Status)
	for _, r := range rep.Reasons {
		p("", "%s", r)
	}
	p("State", "%s (for %s)", s.State, ago(now, s.StateSince))
	p("Process", "pid %d, sbx-runner %s, up %s", s.PID, s.Version, ago(now, s.StartedAt))
	p("Updated", "%s ago", ago(now, s.UpdatedAt))
	p("Cycles", "%d (%d failed in a row)", s.Cycles, s.ConsecutiveFailures)
	if c := s.LastCycle; c != nil {
		line := fmt.Sprintf("%s, %s ago", c.Outcome, ago(now, c.At))
		if c.JobPickedUp {
			line += fmt.Sprintf(", job picked up, guest exit code %d", c.ExitCode)
		}
		if c.Error != "" {
			line += ": " + c.Error
		}
		p("Last cycle", "%s", line)
	}
	if s.LastSuccess != nil {
		p("Last ok", "%s ago", ago(now, *s.LastSuccess))
	}
}

// ago formats the time from t to now, never negative.
func ago(now, t time.Time) string {
	d := now.Sub(t)
	if d < 0 {
		d = 0
	}
	return d.Round(time.Second).String()
}
