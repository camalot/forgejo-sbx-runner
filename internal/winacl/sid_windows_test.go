//go:build windows

package winacl

import (
	"os/user"
	"strings"
	"testing"
)

func TestAccountSIDMatchesTheCurrentUser(t *testing.T) {
	me, err := CurrentUserSID()
	if err != nil {
		t.Fatal(err)
	}
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	// user.Current().Username is DOMAIN\name, which AccountSID must resolve to the same SID.
	got, err := AccountSID(u.Username)
	if err != nil {
		t.Fatalf("AccountSID(%q): %v", u.Username, err)
	}
	if got != me {
		t.Errorf("AccountSID(%q) = %s, want %s", u.Username, got, me)
	}
}

func TestAccountSIDAcceptsTheLocalPrefix(t *testing.T) {
	// The built-in Administrator account exists on every Windows host, even disabled.
	sid, err := AccountSID(`.\Administrator`)
	if err != nil {
		t.Skipf("no local Administrator account here: %v", err)
	}
	if !strings.HasPrefix(sid, "S-1-5-21-") || !strings.HasSuffix(sid, "-500") {
		t.Errorf("sid = %s", sid)
	}
}

func TestAccountSIDRejectsUnknownAccountsAndGroups(t *testing.T) {
	if _, err := AccountSID(`.\no-such-user-sbx`); err == nil {
		t.Error("an unknown account was accepted")
	}
	if _, err := AccountSID(`BUILTIN\Administrators`); err == nil || !strings.Contains(err.Error(), "not a user") {
		t.Errorf("a group was accepted: %v", err)
	}
}
