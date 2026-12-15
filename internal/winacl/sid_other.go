//go:build !windows

package winacl

import "errors"

// CurrentUserSID is only available on Windows.
func CurrentUserSID() (string, error) {
	return "", errors.New("windows account SIDs are not available on this platform")
}
