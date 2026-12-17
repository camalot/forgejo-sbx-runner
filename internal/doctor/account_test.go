package doctor

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/camalot/forgejo-sbx-runner/internal/config"
)

func TestHostChecksExcludeTheAccountBoundOnes(t *testing.T) {
	var names []string
	for _, c := range HostChecks(Env{}) {
		names = append(names, c.Name)
	}
	want := []string{"windows", "virtualization", "sandbox-feature", "wsb", "disk"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("host checks = %v, want %v", names, want)
	}
}

func runAccount(t *testing.T, e Env, user string, sid func(string) (string, error), acl func(string) (string, error)) map[string]Result {
	t.Helper()
	out := map[string]Result{}
	for _, r := range RunAll(context.Background(), AccountChecks(e, user, sid, acl)) {
		out[r.Name] = r
	}
	return out
}

func envWith(t *testing.T, adminSIDs string) Env {
	t.Helper()
	cfg := config.Defaults()
	cfg.DataDir = t.TempDir()
	return Env{Config: cfg, PowerShell: func(context.Context, string) (string, error) { return adminSIDs, nil }}
}

func found(string) (string, error) { return "S-1-5-21-1-2-3-1001", nil }
func aclNamingRunner(string) (string, error) {
	return "C:\\data HOST\\sbx-runner:(OI)(CI)(M)\n NT AUTHORITY\\SYSTEM:(OI)(CI)(F)", nil
}

func TestAccountChecksPassForAStandardUserWithAccess(t *testing.T) {
	r := runAccount(t, envWith(t, "S-1-5-21-1-2-3-500"), `.\sbx-runner`, found, aclNamingRunner)
	for _, name := range []string{"account", "account-rights", "data-dir"} {
		if r[name].Status != OK {
			t.Errorf("%s = %v %s", name, r[name].Status, r[name].Detail)
		}
	}
}

func TestAccountMustExist(t *testing.T) {
	r := runAccount(t, envWith(t, ""), `.\nobody`, func(string) (string, error) { return "", errors.New("no account") }, aclNamingRunner)
	if r["account"].Status != Fail || r["account-rights"].Status != Warn {
		t.Errorf("account %v, rights %v", r["account"], r["account-rights"])
	}
}

func TestAnAdministratorAccountIsAWarning(t *testing.T) {
	r := runAccount(t, envWith(t, "S-1-5-21-1-2-3-500\nS-1-5-21-1-2-3-1001"), `.\sbx-runner`, found, aclNamingRunner)
	if r["account-rights"].Status != Warn || !strings.Contains(r["account-rights"].Detail, "administrator") {
		t.Errorf("rights = %+v", r["account-rights"])
	}
}

func TestRightsCheckFailureIsAWarning(t *testing.T) {
	e := envWith(t, "")
	e.PowerShell = func(context.Context, string) (string, error) { return "", errors.New("no module") }
	r := runAccount(t, e, `.\sbx-runner`, found, aclNamingRunner)
	if r["account-rights"].Status != Warn {
		t.Errorf("rights = %+v", r["account-rights"])
	}
}

func TestDataDirMustExistAndNameTheAccount(t *testing.T) {
	e := envWith(t, "")
	r := runAccount(t, e, `.\sbx-runner`, found, func(string) (string, error) { return "C:\\data BUILTIN\\Administrators:(F)", nil })
	if r["data-dir"].Status != Warn || !strings.Contains(r["data-dir"].Detail, "icacls") {
		t.Errorf("data-dir = %+v", r["data-dir"])
	}

	if err := os.RemoveAll(e.Config.DataDir); err != nil {
		t.Fatal(err)
	}
	r = runAccount(t, e, `.\sbx-runner`, found, aclNamingRunner)
	if r["data-dir"].Status != Fail {
		t.Errorf("a missing data dir = %+v", r["data-dir"])
	}
}

func TestDataDirACLReadFailureIsAWarning(t *testing.T) {
	r := runAccount(t, envWith(t, ""), `.\sbx-runner`, found, func(string) (string, error) { return "", errors.New("icacls failed") })
	if r["data-dir"].Status != Warn {
		t.Errorf("data-dir = %+v", r["data-dir"])
	}
}
