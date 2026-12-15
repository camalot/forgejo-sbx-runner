// Package winacl sets Windows file permissions by shelling out to icacls.
//
// Principals are always given as SIDs so the result does not depend on the
// Windows display language.
package winacl

import (
	"fmt"
	"os/exec"
	"strings"
)

// Well-known SIDs.
const (
	SIDSystem = "S-1-5-18" // NT AUTHORITY\SYSTEM
)

// icacls permission codes.
const (
	Full        = "F"
	Modify      = "M"
	ReadExecute = "RX"
	Read        = "R"
)

// Grant gives a principal rights on a path.
type Grant struct {
	SID    string
	Rights string
}

// Reset replaces the ACL of path: existing explicit entries and inherited
// permissions are removed, and only grants remain. For a directory the grants
// are inherited by everything created inside it.
func Reset(path string, isDir bool, grants ...Grant) error {
	if len(grants) == 0 {
		return fmt.Errorf("refusing to remove all access to %s", path)
	}
	if err := run(path, "/reset", "/q"); err != nil {
		return err
	}
	args := []string{path, "/inheritance:r", "/q"}
	for _, g := range grants {
		args = append(args, "/grant:r", spec(g, isDir))
	}
	return run(args...)
}

// spec renders a grant as an icacls argument such as *S-1-5-18:(OI)(CI)RX.
func spec(g Grant, isDir bool) string {
	inherit := ""
	if isDir {
		inherit = "(OI)(CI)"
	}
	return "*" + g.SID + ":" + inherit + g.Rights
}

// run executes icacls with args, wrapping failures with its output.
func run(args ...string) error {
	out, err := exec.Command("icacls.exe", args...).CombinedOutput() //nolint:gosec // G204: fixed program; SIDs and paths are passed as argv, not through a shell
	if err != nil {
		return fmt.Errorf("icacls %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Describe returns icacls' view of path's ACL, for diagnostics and tests.
func Describe(path string) (string, error) {
	out, err := exec.Command("icacls.exe", path).CombinedOutput() //nolint:gosec // G204: fixed program; path is passed as argv, not through a shell
	if err != nil {
		return "", fmt.Errorf("icacls: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}
