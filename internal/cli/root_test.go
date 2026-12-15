package cli

import (
	"bytes"
	"strings"
	"testing"
)

func TestVersionCommand(t *testing.T) {
	cmd := newRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"version"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.HasPrefix(out.String(), "sbx-runner ") {
		t.Fatalf("unexpected output: %q", out.String())
	}
}

func TestMissingExplicitConfigFails(t *testing.T) {
	cmd := newRootCommand()
	cmd.SetArgs([]string{"--config", "does-not-exist.yml", "version"})
	if err := cmd.Execute(); err == nil {
		t.Fatal("expected error for missing --config file")
	}
}
