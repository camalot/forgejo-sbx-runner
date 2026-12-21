package doctor

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/camalot/forgejo-sbx-runner/internal/config"
)

const (
	acctSID  = "S-1-5-21-1-2-3-1001"
	otherSID = "S-1-5-21-1-2-3-1002"
)

// exported is what `secedit /export /areas USER_RIGHTS` writes, as documented:
// SIDs are prefixed with *, and some well-known principals appear by name.
const exported = "SeBatchLogonRight = *S-1-5-32-544,*S-1-5-32-551,*S-1-5-32-559\r\n" +
	"SeServiceLogonRight = *S-1-5-80-0,*S-1-5-21-1-2-3-1001\r\n"

func rightsEnv(out string, err error) Env {
	return Env{PowerShell: func(_ context.Context, script string) (string, error) {
		if !strings.Contains(script, "secedit") {
			return "", errors.New("unexpected script")
		}
		return out, err
	}}
}

func resolveTo(s string) func(string) (string, error) {
	return func(string) (string, error) { return s, nil }
}

func runRight(t *testing.T, e Env, user, sid string, r LogonRight) Result {
	t.Helper()
	return RunAll(context.Background(), []Check{LogonRightCheck(e, user, resolveTo(sid), r)})[0]
}

func TestParseRights(t *testing.T) {
	rep := parseRights(exported + "GROUP S-1-5-32-545\r\nnoise\r\n")
	if got := rep.holders["SeBatchLogonRight"]; len(got) != 3 || got[0] != "s-1-5-32-544" {
		t.Errorf("batch holders = %v", got)
	}
	if got := rep.holders["SeServiceLogonRight"]; len(got) != 2 || got[1] != "s-1-5-21-1-2-3-1001" {
		t.Errorf("service holders = %v", got)
	}
	if len(rep.groups) != 1 || rep.groups[0] != "s-1-5-32-545" {
		t.Errorf("groups = %v", rep.groups)
	}
}

func TestLogonRightHeldDirectly(t *testing.T) {
	r := runRight(t, rightsEnv(exported, nil), `.\sbx-runner`, acctSID, ServiceLogon)
	if r.Status != OK || !strings.Contains(r.Detail, "Log on as a service") {
		t.Errorf("%v %s", r.Status, r.Detail)
	}
}

func TestLogonRightHeldThroughALocalGroup(t *testing.T) {
	// The account is in Backup Operators (S-1-5-32-551), which holds the batch right.
	r := runRight(t, rightsEnv(exported+"GROUP S-1-5-32-551\r\n", nil), `.\sbx-runner`, acctSID, BatchLogon)
	if r.Status != OK || !strings.Contains(r.Detail, "s-1-5-32-551") {
		t.Errorf("%v %s", r.Status, r.Detail)
	}
}

func TestLogonRightHeldThroughAGroupEveryTokenCarries(t *testing.T) {
	r := runRight(t, rightsEnv("SeBatchLogonRight = *S-1-5-11\r\n", nil), `.\sbx-runner`, acctSID, BatchLogon)
	if r.Status != OK {
		t.Errorf("%v %s", r.Status, r.Detail)
	}
}

func TestLogonRightHeldByName(t *testing.T) {
	r := runRight(t, rightsEnv("SeBatchLogonRight = HOST\\sbx-runner,*S-1-5-32-544\r\n", nil), `.\sbx-runner`, acctSID, BatchLogon)
	if r.Status != OK {
		t.Errorf("%v %s", r.Status, r.Detail)
	}
}

func TestMissingLogonRightIsAWarningWithAHint(t *testing.T) {
	// Another account holds it, this one does not.
	e := rightsEnv("SeBatchLogonRight = *S-1-5-32-544,*"+otherSID+"\r\n", nil)
	r := runRight(t, e, `.\sbx-runner`, acctSID, BatchLogon)
	if r.Status != Warn {
		t.Fatalf("status = %v, want Warn (never Fail)", r.Status)
	}
	for _, want := range []string{`"Log on as a batch job"`, "secpol.msc", "0x8007052E", "domain group"} {
		if !strings.Contains(r.Detail, want) {
			t.Errorf("detail missing %q: %s", want, r.Detail)
		}
	}
}

func TestTheOtherRightDoesNotCount(t *testing.T) {
	// The service right is held, the batch right is asked for.
	r := runRight(t, rightsEnv(exported, nil), `.\sbx-runner`, acctSID, BatchLogon)
	if r.Status != Warn {
		t.Errorf("%v %s", r.Status, r.Detail)
	}
}

func TestADeniedLogonRightOverridesTheGrant(t *testing.T) {
	out := "SeBatchLogonRight = *" + acctSID + "\r\nSeDenyBatchLogonRight = *" + acctSID + "\r\n"
	r := runRight(t, rightsEnv(out, nil), `.\sbx-runner`, acctSID, BatchLogon)
	if r.Status != Warn || !strings.Contains(r.Detail, "denied") || !strings.Contains(r.Detail, "Deny log on as a batch job") {
		t.Errorf("%v %s", r.Status, r.Detail)
	}
}

func TestUnreadableRightsPolicyIsAWarningNotAFailure(t *testing.T) {
	r := runRight(t, rightsEnv("", errors.New("secedit /export failed (it needs an elevated prompt)")), `.\sbx-runner`, acctSID, ServiceLogon)
	if r.Status != Warn || !strings.Contains(r.Detail, "elevated") || !strings.Contains(r.Detail, `"Log on as a service"`) {
		t.Errorf("%v %s", r.Status, r.Detail)
	}
}

func TestLogonRightIsNotCheckedForAnUnknownAccountOrABadSID(t *testing.T) {
	called := false
	e := Env{PowerShell: func(context.Context, string) (string, error) { called = true; return "", nil }}
	missing := LogonRightCheck(e, `.\nobody`, func(string) (string, error) { return "", errors.New("no account") }, BatchLogon)
	if r := RunAll(context.Background(), []Check{missing})[0]; r.Status != Warn {
		t.Errorf("unknown account = %v", r.Status)
	}
	// The SID goes into a script, so anything that is not a SID must be refused.
	if r := runRight(t, e, `.\x`, "S-1-5-21-1'; Remove-Item C:\\ #", BatchLogon); r.Status != Warn || called {
		t.Errorf("a malformed SID reached PowerShell: %v, called = %v", r.Status, called)
	}
}

func otherEnv(t *testing.T) Env {
	t.Helper()
	cfg := config.Defaults()
	cfg.DataDir = t.TempDir()
	return Env{Config: cfg}
}

func runOther(t *testing.T, e Env) map[string]Result {
	t.Helper()
	out := map[string]Result{}
	for _, r := range RunAll(context.Background(), OtherAccountChecks(e, `.\sbx-runner`)) {
		out[r.Name] = r
	}
	return out
}

func TestOtherAccountTokenFile(t *testing.T) {
	e := otherEnv(t)
	r := runOther(t, e)["api-token-file"]
	if r.Status != Warn || !strings.Contains(r.Detail, "register") {
		t.Errorf("missing = %v %s", r.Status, r.Detail)
	}

	if err := os.MkdirAll(e.Config.CredentialDir(), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.Config.CredentialDir(), "forgejo-api-token.dpapi"), []byte("blob"), 0o600); err != nil {
		t.Fatal(err)
	}
	r = runOther(t, e)["api-token-file"]
	if r.Status != OK || !strings.Contains(r.Detail, "not decrypted") {
		t.Errorf("present = %v %s", r.Status, r.Detail)
	}

	e.Stat = func(string) (os.FileInfo, error) { return nil, fs.ErrPermission }
	r = runOther(t, e)["api-token-file"]
	if r.Status != Warn || !strings.Contains(r.Detail, "belongs to the account") {
		t.Errorf("denied = %v %s", r.Status, r.Detail)
	}

	e.Stat = func(string) (os.FileInfo, error) { return nil, errors.New("boom") }
	if r = runOther(t, e)["api-token-file"]; r.Status != Warn {
		t.Errorf("other error = %v %s", r.Status, r.Detail)
	}
}

func TestOtherAccountToolCacheNeverFails(t *testing.T) {
	e := otherEnv(t)
	r := runOther(t, e)["tool-cache-files"]
	if r.Status != Warn || !strings.Contains(r.Detail, "manifest") {
		t.Errorf("no manifest = %v %s", r.Status, r.Detail)
	}

	if err := os.WriteFile(e.Config.ToolsManifestPath(), []byte(toolsYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	r = runOther(t, e)["tool-cache-files"]
	if r.Status != Warn || !strings.Contains(r.Detail, "tools sync") || !strings.Contains(r.Detail, "git 2.50.0") {
		t.Errorf("uncached = %v %s", r.Status, r.Detail)
	}

	real := e.Stat
	e.Stat = func(string) (os.FileInfo, error) { return nil, fs.ErrPermission }
	r = runOther(t, e)["tool-cache-files"]
	if r.Status != Warn || !strings.Contains(r.Detail, "cannot be seen") {
		t.Errorf("denied = %v %s", r.Status, r.Detail)
	}
	e.Stat = real

	cached := filepath.Join(e.Config.ToolCacheDir(), "git", "2.50.0", "git.zip")
	if err := os.MkdirAll(filepath.Dir(cached), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cached, []byte("zip"), 0o600); err != nil {
		t.Fatal(err)
	}
	if r = runOther(t, e)["tool-cache-files"]; r.Status != OK || !strings.Contains(r.Detail, "hashes were not re-checked") {
		t.Errorf("cached = %v %s", r.Status, r.Detail)
	}
}

// realExport is an excerpt of `secedit /export /areas USER_RIGHTS` run elevated
// on two Windows 11 hosts (2026-12-20), with the machine SID shortened. It shows
// what the parser really meets: spaces around "=", SIDs prefixed with *, some
// principals by bare name (no HOST\ prefix), and unrelated rights around the ones
// we read. A right nobody holds (SeDenyBatchLogonRight) is absent. The file
// itself is UTF-16 with a byte-order mark, which Get-Content decodes before the
// text reaches this parser.
const realExport = `[Unicode]
Unicode=yes
[Privilege Rights]
SeNetworkLogonRight = *S-1-1-0,*S-1-5-32-544,*S-1-5-32-545,*S-1-5-32-551
SeTcbPrivilege = rconr,*S-1-5-21-1-2-3-1015
SeBatchLogonRight = *S-1-5-32-544,*S-1-5-32-551,*S-1-5-32-559,*S-1-5-32-568
SeServiceLogonRight = SQLServer2005SQLBrowserUser$ZANNAH,*S-1-5-21-1-2-3-1015,*S-1-5-80-0,*S-1-5-83-0,*S-1-5-99-0
SeInteractiveLogonRight = __vmware__,Guest,*S-1-5-32-544,*S-1-5-32-545,*S-1-5-32-551
SeDenyNetworkLogonRight = Guest
SeDenyInteractiveLogonRight = *S-1-5-21-1-2-3-1015,Guest
SeRemoteInteractiveLogonRight = *S-1-5-32-544,*S-1-5-32-555
[Version]
signature="$CHICAGO$"
Revision=1
`

func TestRealSeceditExport(t *testing.T) {
	e := rightsEnv(realExport, nil)

	// The default for a new standard user: neither a batch nor a service grant. This is what an
	// operator following docs/setup.md step 4 will see, and the reason for the warning.
	standard := "S-1-5-21-1-2-3-1100"
	if r := runRight(t, e, `.\sbx-runner`, standard, BatchLogon); r.Status != Warn {
		t.Errorf("standard user, batch = %v %s", r.Status, r.Detail)
	}
	if r := runRight(t, e, `.\sbx-runner`, standard, ServiceLogon); r.Status != Warn {
		t.Errorf("standard user, service = %v %s", r.Status, r.Detail)
	}

	// Held by SID, and by bare name (how a local account that was granted the right appears).
	if r := runRight(t, e, `.\x`, "S-1-5-21-1-2-3-1015", ServiceLogon); r.Status != OK {
		t.Errorf("by SID = %v %s", r.Status, r.Detail)
	}
	if r := runRight(t, e, `HOST\SQLServer2005SQLBrowserUser$ZANNAH`, standard, ServiceLogon); r.Status != OK {
		t.Errorf("by name = %v %s", r.Status, r.Detail)
	}

	// Backup Operators (S-1-5-32-551) holds the batch right, so membership counts.
	withGroup := rightsEnv(realExport+"GROUP S-1-5-32-551\r\n", nil)
	if r := runRight(t, withGroup, `.\sbx-runner`, standard, BatchLogon); r.Status != OK {
		t.Errorf("via Backup Operators = %v %s", r.Status, r.Detail)
	}

	// SeDenyInteractiveLogonRight must not be mistaken for a deny of the batch or service right.
	if r := runRight(t, e, `.\x`, "S-1-5-21-1-2-3-1015", ServiceLogon); strings.Contains(r.Detail, "denied") {
		t.Errorf("an interactive deny was read as a service deny: %s", r.Detail)
	}
}
