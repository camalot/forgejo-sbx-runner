//go:build windows

package winacl

import "golang.org/x/sys/windows"

// CurrentUserSID returns the SID of the account running this process.
func CurrentUserSID() (string, error) {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", err
	}
	return u.User.Sid.String(), nil
}
