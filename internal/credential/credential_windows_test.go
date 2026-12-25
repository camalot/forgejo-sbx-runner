//go:build windows

package credential

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/camalot/forgejo-sbx-runner/internal/winacl"
)

func TestSaveLoadRoundTrip(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "creds"))
	secret := []byte("tok-0123456789abcdef")

	if err := s.Save(ForgejoToken, secret); err != nil {
		t.Fatal(err)
	}
	got, err := s.Load(ForgejoToken)
	if err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("Load = %q, %v", got, err)
	}

	raw, err := os.ReadFile(filepath.Join(s.dir, ForgejoToken+".dpapi"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, secret) {
		t.Fatal("the secret is stored in plaintext")
	}
}

func TestSaveReplacesAndLeavesNoTempFiles(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "creds"))
	for _, v := range []string{"first", "second"} {
		if err := s.Save(ForgejoToken, []byte(v)); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := s.Load(ForgejoToken)
	if string(got) != "second" {
		t.Errorf("Load = %q, want the newer value", got)
	}
	entries, _ := os.ReadDir(s.dir)
	if len(entries) != 1 {
		t.Errorf("directory has %d entries, want just the credential", len(entries))
	}
}

func TestLoadMissingIsErrNotFound(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "creds"))
	if _, err := s.Load(ForgejoToken); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestLoadRejectsTamperedFile(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "creds"))
	if err := s.Save(ForgejoToken, []byte("secret")); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(s.dir, ForgejoToken+".dpapi")
	raw, _ := os.ReadFile(p)
	raw[len(raw)-1] ^= 0xff
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Load(ForgejoToken); err == nil {
		t.Fatal("a modified credential file must not decrypt")
	}
}

func TestSaveRestrictsDirectoryToServiceAccountAndSystem(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "creds"))
	if err := s.Save(ForgejoToken, []byte("secret")); err != nil {
		t.Fatal(err)
	}
	out, err := winacl.Describe(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	// Each ACE line ends in a permission group such as (OI)(CI)(F).
	aces := regexp.MustCompile(`(?m)\((?:OI|CI|IO|NP|I)\)*\((?:F|M|RX|R)\)\s*$`).FindAllString(out, -1)
	if len(aces) != 2 {
		t.Fatalf("want exactly 2 access entries (service account, SYSTEM), got %d:\n%s", len(aces), out)
	}
}

func TestInvalidNamesAreRejected(t *testing.T) {
	s := NewStore(t.TempDir())
	for _, name := range []string{"", "../x", `a\b`, "A", "a b", "a/b"} {
		if err := s.Save(name, []byte("x")); err == nil {
			t.Errorf("Save(%q) should fail", name)
		}
		if _, err := s.Load(name); err == nil {
			t.Errorf("Load(%q) should fail", name)
		}
	}
}

func TestEmptySecretIsRejected(t *testing.T) {
	if err := NewStore(t.TempDir()).Save(ForgejoToken, nil); err == nil {
		t.Fatal("expected an error")
	}
}

func TestSaveGrantsTheServiceAccountAccess(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "creds")).WithAccess(winacl.Grant{SID: "S-1-5-32-545", Rights: winacl.Read}) // BUILTIN\Users
	if err := s.Save(ForgejoToken, []byte("tok-0123456789abcdef")); err != nil {
		t.Fatal(err)
	}
	acl, err := winacl.Describe(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?i)users`).MatchString(acl) {
		t.Errorf("the extra account was not granted access: %s", acl)
	}
}
