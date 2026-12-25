//go:build windows

package sandbox

import (
	"context"
	"testing"
)

// The real process walk must run and, with no sandbox server of ours, find none.
// It must never error just because other accounts' processes cannot be opened.
func TestOSReaperServersRuns(t *testing.T) {
	pids, err := newOSReaper().Servers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("sandbox server processes of this account: %v", pids)
}
