//go:build windows

package provision

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestBootstrapScriptParses runs the embedded script through PowerShell's
// parser without executing it. A syntax error would otherwise only surface
// inside a booted sandbox.
func TestBootstrapScriptParses(t *testing.T) {
	ps, err := exec.LookPath("powershell.exe")
	if err != nil {
		t.Skip("powershell.exe not available")
	}
	script := filepath.Join(t.TempDir(), "bootstrap.ps1")
	if err := os.WriteFile(script, bootstrapScript, 0o644); err != nil {
		t.Fatal(err)
	}
	check := `$e=$null;$t=$null;[void][System.Management.Automation.Language.Parser]::ParseFile($env:SBX_SCRIPT,[ref]$t,[ref]$e);` +
		`if($e.Count){$e|%{'{0}: {1}' -f $_.Extent.StartLineNumber,$_.Message};exit 1}`
	cmd := exec.Command(ps, "-NoProfile", "-NonInteractive", "-Command", check)
	cmd.Env = append(os.Environ(), "SBX_SCRIPT="+script)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bootstrap.ps1 has syntax errors:\n%s", strings.TrimSpace(string(out)))
	}
}
