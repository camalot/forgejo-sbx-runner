// Package doctor checks that a host can run sbx-runner: Windows edition and
// build, virtualization, the Windows Sandbox feature, wsb.exe, the stored API
// token, Forgejo, the tool cache and free disk space.
package doctor

import (
	"context"
	"fmt"
	"io"
)

// Status is the outcome of one check.
type Status int

const (
	// OK means the check passed.
	OK Status = iota
	// Warn means something looks wrong or could not be checked, but sbx-runner
	// may still work.
	Warn
	// Fail means sbx-runner will not work until this is fixed.
	Fail
)

func (s Status) String() string {
	switch s {
	case OK:
		return "OK"
	case Warn:
		return "WARN"
	case Fail:
		return "FAIL"
	default:
		return fmt.Sprintf("Status(%d)", int(s))
	}
}

// Result is what one check found. Detail says what was seen and, for a
// problem, how to fix it.
type Result struct {
	Name   string
	Status Status
	Detail string
}

// Check is one named check. Run must not panic on odd input; it reports
// problems through its Status.
type Check struct {
	Name string
	Run  func(ctx context.Context) (Status, string)
}

// RunAll runs every check in order. Every check runs, so one failure does not
// hide the others. A cancelled ctx stops the remaining checks, which are
// reported as failed.
func RunAll(ctx context.Context, checks []Check) []Result {
	results := make([]Result, 0, len(checks))
	for _, c := range checks {
		if err := ctx.Err(); err != nil {
			results = append(results, Result{Name: c.Name, Status: Fail, Detail: "not run: " + err.Error()})
			continue
		}
		st, detail := c.Run(ctx)
		results = append(results, Result{Name: c.Name, Status: st, Detail: detail})
	}
	return results
}

// Failed reports whether any result is a Fail.
func Failed(results []Result) bool {
	for _, r := range results {
		if r.Status == Fail {
			return true
		}
	}
	return false
}

// Print writes one line per result and a summary line.
func Print(w io.Writer, results []Result) {
	var warns, fails int
	for _, r := range results {
		switch r.Status {
		case Warn:
			warns++
		case Fail:
			fails++
		}
		_, _ = fmt.Fprintf(w, "[%-4s] %s: %s\n", r.Status, r.Name, r.Detail)
	}
	_, _ = fmt.Fprintf(w, "%d checks, %d warnings, %d failures.\n", len(results), warns, fails)
}
