//go:build windows

package winacl

import (
	"fmt"
	"strings"

	"golang.org/x/sys/windows"
)

// CurrentUserSID returns the SID of the account running this process.
func CurrentUserSID() (string, error) {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", err
	}
	return u.User.Sid.String(), nil
}

// AccountSID returns the SID of a user account given as DOMAIN\name, .\name (the
// local machine) or a bare name. It fails when the account does not exist or is
// not a user.
func AccountSID(account string) (string, error) {
	name := account
	if rest, ok := strings.CutPrefix(account, `.\`); ok {
		host, err := windows.ComputerName()
		if err != nil {
			return "", fmt.Errorf("find this computer's name: %w", err)
		}
		name = host + `\` + rest
	}
	sid, _, kind, err := windows.LookupSID("", name)
	if err != nil {
		return "", fmt.Errorf("no account %q on this host: %w", account, err)
	}
	if kind != windows.SidTypeUser {
		return "", fmt.Errorf("%q is not a user account", account)
	}
	return sid.String(), nil
}
