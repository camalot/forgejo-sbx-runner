// Package credential stores secrets on the host, encrypted with DPAPI at
// machine scope and readable only by the service account.
package credential

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"

	"github.com/camalot/forgejo-sbx-runner/internal/winacl"
)

// Names of the secrets sbx-runner keeps.
const (
	ForgejoToken = "forgejo-api-token" //nolint:gosec // G101: the name of a stored secret, not a secret
)

// ErrNotFound means no secret is stored under the requested name.
var ErrNotFound = errors.New("credential not found")

var validName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// Store keeps encrypted secrets as files in one directory.
type Store struct {
	dir   string
	extra []winacl.Grant
}

// WithAccess returns a Store that also grants these principals access to the
// directory on Save, for a secret written by one account and read by another.
func (s *Store) WithAccess(grants ...winacl.Grant) *Store {
	c := *s
	c.extra = append(slices.Clone(s.extra), grants...)
	return &c
}

// NewStore returns a Store rooted at dir. The directory is created, and its
// access restricted, on the first Save.
func NewStore(dir string) *Store { return &Store{dir: dir} }

func (s *Store) path(name string) (string, error) {
	if !validName.MatchString(name) {
		return "", fmt.Errorf("invalid credential name %q", name)
	}
	return filepath.Join(s.dir, name+".dpapi"), nil
}

// Path returns the file that holds the secret stored under name, so callers
// can check that it exists without decrypting it.
func (s *Store) Path(name string) (string, error) { return s.path(name) }

// Save encrypts secret and stores it under name, replacing any previous value.
//
// Machine-scope DPAPI lets any process on this host decrypt the data, so that
// another account (an administrator running `register --user`) can store a
// token the runner's account can read. The
// directory ACL (this account and SYSTEM only) is what keeps other users out,
// so Save refuses to proceed if it cannot set it.
func (s *Store) Save(name string, secret []byte) error {
	p, err := s.path(name)
	if err != nil {
		return err
	}
	if len(secret) == 0 {
		return errors.New("refusing to store an empty secret")
	}

	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("create credential directory: %w", err)
	}
	me, err := winacl.CurrentUserSID()
	if err != nil {
		return fmt.Errorf("find current user: %w", err)
	}
	grants := append([]winacl.Grant{
		{SID: me, Rights: winacl.Full},
		{SID: winacl.SIDSystem, Rights: winacl.Full},
	}, s.extra...)
	if err := winacl.Reset(s.dir, true, grants...); err != nil {
		return fmt.Errorf("restrict credential directory: %w", err)
	}

	blob, err := protect(secret)
	if err != nil {
		return fmt.Errorf("encrypt credential: %w", err)
	}

	// Write beside the target, then rename, so a crash never leaves a
	// truncated secret.
	tmp, err := os.CreateTemp(s.dir, name+".*.tmp")
	if err != nil {
		return fmt.Errorf("write credential: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // no-op after a successful rename
	if _, err := tmp.Write(blob); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write credential: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write credential: %w", err)
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		return fmt.Errorf("write credential: %w", err)
	}
	return nil
}

// Load returns the secret stored under name, or ErrNotFound.
func (s *Store) Load(name string) ([]byte, error) {
	p, err := s.path(name)
	if err != nil {
		return nil, err
	}
	blob, err := os.ReadFile(p) //nolint:gosec // G304: p is built from a validated credential name inside the store directory
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s (run `sbx-runner register`)", ErrNotFound, name)
	}
	if err != nil {
		return nil, fmt.Errorf("read credential: %w", err)
	}
	secret, err := unprotect(blob)
	if err != nil {
		return nil, fmt.Errorf("decrypt credential %s: %w", name, err)
	}
	return secret, nil
}
