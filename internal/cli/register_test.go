package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/camalot/forgejo-sbx-runner/internal/credential"
)

// fakeForgejo implements just enough of the Forgejo API for `register`.
type fakeForgejo struct {
	*httptest.Server
	mu        sync.Mutex
	version   string
	validAuth string // accepted Authorization header, empty = accept anything
	deleteOK  bool
	requests  []string
	declared  []string // Content-Type of each Declare call
	listBody  string   // body of GET .../actions/runners; default []
	listCode  int      // status of that GET; default 200
}

func newFakeForgejo(t *testing.T) *fakeForgejo {
	t.Helper()
	f := &fakeForgejo{version: "17.0.3+gitea-1.22.0", validAuth: "token good-token", deleteOK: true}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.requests = append(f.requests, r.Method+" "+r.URL.Path)
		f.mu.Unlock()
		switch {
		case r.URL.Path == "/api/v1/version":
			fmt.Fprintf(w, `{"version": %q}`, f.version)
		case r.URL.Path == "/api/actions/runner.v1.RunnerService/Declare":
			// The runner protocol authenticates with the runner's own credentials.
			if r.Header.Get("x-runner-token") != "runner-token" || r.Header.Get("x-runner-uuid") != "u-1" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			f.mu.Lock()
			f.declared = append(f.declared, r.Header.Get("Content-Type"))
			f.mu.Unlock()
			fmt.Fprint(w, `{}`)
		case r.Header.Get("Authorization") != f.validAuth:
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"message": "token is invalid"}`)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/actions/runners"):
			f.mu.Lock()
			body, code := f.listBody, f.listCode
			f.mu.Unlock()
			if code != 0 {
				w.WriteHeader(code)
			}
			if body == "" || r.URL.Query().Get("page") != "1" {
				body = "[]"
			}
			fmt.Fprint(w, body)
		case r.Method == http.MethodPost:
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"id": 5, "uuid": "u-1", "token": "runner-token"}`)
		case r.Method == http.MethodDelete && f.deleteOK:
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

// writeConfig writes a config file pointing at the fake server and returns its
// path and the data directory it uses.
func writeConfig(t *testing.T, instance string) (cfgPath, dataDir string) {
	t.Helper()
	dir := t.TempDir()
	dataDir = filepath.Join(dir, "data")
	cfgPath = filepath.Join(dir, "sbx-runner.yml")
	body := fmt.Sprintf("data_dir: '%s'\nforgejo:\n  instance: %s\n  scope: instance\n", dataDir, instance)
	if err := os.WriteFile(cfgPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return cfgPath, dataDir
}

func runCLIWithStdin(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	cmd := newRootCommand()
	var out strings.Builder
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func storedToken(t *testing.T, dataDir string) (string, error) {
	t.Helper()
	b, err := credential.NewStore(filepath.Join(dataDir, "credentials")).Load(credential.ForgejoToken)
	return string(b), err
}

func TestRegisterVerifiesThenStoresToken(t *testing.T) {
	f := newFakeForgejo(t)
	cfg, data := writeConfig(t, f.URL)

	out, err := runCLIWithStdin(t, "good-token\r\n", "--config", cfg, "register", "--token-stdin")
	if err != nil {
		t.Fatalf("register: %v\n%s", err, out)
	}
	for _, want := range []string{"Forgejo 17.0.3", "Verified", "Stored"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if got, err := storedToken(t, data); err != nil || got != "good-token" {
		t.Fatalf("stored token = %q, %v", got, err)
	}
	if strings.Contains(out, "good-token") {
		t.Error("the token was printed")
	}
	want := []string{"GET /api/v1/version", "POST /api/v1/admin/actions/runners", "POST /api/actions/runner.v1.RunnerService/Declare", "DELETE /api/v1/admin/actions/runners/5"}
	if strings.Join(f.requests, ",") != strings.Join(want, ",") {
		t.Errorf("requests = %v, want %v", f.requests, want)
	}
}

func TestRegisterReadsTokenFile(t *testing.T) {
	f := newFakeForgejo(t)
	cfg, data := writeConfig(t, f.URL)
	tokenFile := filepath.Join(t.TempDir(), "token.txt")
	_ = os.WriteFile(tokenFile, []byte("good-token\n"), 0o600)

	if out, err := runCLIWithStdin(t, "", "--config", cfg, "register", "--token-file", tokenFile); err != nil {
		t.Fatalf("register: %v\n%s", err, out)
	}
	if got, _ := storedToken(t, data); got != "good-token" {
		t.Errorf("stored token = %q", got)
	}
}

func TestRegisterDoesNotStoreARejectedToken(t *testing.T) {
	f := newFakeForgejo(t)
	cfg, data := writeConfig(t, f.URL)

	_, err := runCLIWithStdin(t, "wrong-token", "--config", cfg, "register", "--token-stdin")
	if err == nil || !strings.Contains(err.Error(), "token is invalid") {
		t.Fatalf("err = %v, want Forgejo's rejection", err)
	}
	if strings.Contains(err.Error(), "wrong-token") {
		t.Error("error leaks the token")
	}
	if _, err := storedToken(t, data); err == nil {
		t.Fatal("a token that failed verification must not be stored")
	}
}

func TestRegisterWarnsWhenTokenCannotDelete(t *testing.T) {
	f := newFakeForgejo(t)
	f.deleteOK = false
	cfg, data := writeConfig(t, f.URL)

	_, err := runCLIWithStdin(t, "good-token", "--config", cfg, "register", "--token-stdin")
	if err == nil || !strings.Contains(err.Error(), "left behind") {
		t.Fatalf("err = %v", err)
	}
	if _, err := storedToken(t, data); err == nil {
		t.Error("token stored despite failing verification")
	}
}

func TestRegisterSkipVerifyStoresWithoutCreatingRunners(t *testing.T) {
	f := newFakeForgejo(t)
	cfg, data := writeConfig(t, f.URL)

	out, err := runCLIWithStdin(t, "unverified", "--config", cfg, "register", "--token-stdin", "--skip-verify")
	if err != nil {
		t.Fatalf("register: %v\n%s", err, out)
	}
	if got, _ := storedToken(t, data); got != "unverified" {
		t.Errorf("stored token = %q", got)
	}
	for _, r := range f.requests {
		if strings.HasPrefix(r, "POST") || strings.HasPrefix(r, "DELETE") {
			t.Errorf("unexpected request %q with --skip-verify", r)
		}
	}
}

func TestRegisterRejectsOldForgejo(t *testing.T) {
	f := newFakeForgejo(t)
	f.version = "14.0.2+gitea-1.22.0"
	cfg, data := writeConfig(t, f.URL)

	_, err := runCLIWithStdin(t, "good-token", "--config", cfg, "register", "--token-stdin")
	if err == nil || !strings.Contains(err.Error(), "too old") {
		t.Fatalf("err = %v", err)
	}
	if _, err := storedToken(t, data); err == nil {
		t.Error("token stored for an unsupported Forgejo")
	}
}

func TestRegisterTokenSourceErrors(t *testing.T) {
	f := newFakeForgejo(t)
	cfg, _ := writeConfig(t, f.URL)
	file := filepath.Join(t.TempDir(), "t.txt")
	_ = os.WriteFile(file, []byte("x"), 0o600)

	tests := map[string]struct {
		stdin string
		args  []string
		want  string
	}{
		"no source":       {"", []string{"register"}, "--token-file or --token-stdin"},
		"both sources":    {"x", []string{"register", "--token-stdin", "--token-file", file}, "not both"},
		"empty":           {"  \n", []string{"register", "--token-stdin"}, "empty"},
		"whitespace":      {"two words", []string{"register", "--token-stdin"}, "whitespace"},
		"huge":            {strings.Repeat("a", 5000), []string{"register", "--token-stdin"}, "longer than"},
		"missing file":    {"", []string{"register", "--token-file", filepath.Join(t.TempDir(), "nope")}, "read token file"},
		"token as a flag": {"", []string{"register", "--token", "secret"}, "unknown flag"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := runCLIWithStdin(t, tt.stdin, append([]string{"--config", cfg}, tt.args...)...)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want substring %q", err, tt.want)
			}
			if len(f.requests) != 0 {
				t.Errorf("made requests despite a bad token source: %v", f.requests)
			}
		})
	}
}

func TestRegisterNeedsInstanceAndScope(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "sbx-runner.yml")
	_ = os.WriteFile(cfg, []byte("forgejo:\n  name: x\n"), 0o644)
	_, err := runCLIWithStdin(t, "tok", "--config", cfg, "register", "--token-stdin")
	if err == nil || !strings.Contains(err.Error(), "forgejo.instance") {
		t.Fatalf("err = %v", err)
	}
}

func TestProvisionToolsDownloadsOnceAndIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	payload := "tool-bytes"
	src := filepath.Join(dir, "tool.bin")
	_ = os.WriteFile(src, []byte(payload), 0o644)
	h := sha256.Sum256([]byte(payload))

	manifest := filepath.Join(dir, "tools.yml")
	_ = os.WriteFile(manifest, []byte(fmt.Sprintf(`tools:
  - name: mytool
    version: "1.0"
    source: '%s'
    sha256: %s
    kind: copy
`, src, hex.EncodeToString(h[:]))), 0o644)
	cfg := filepath.Join(dir, "sbx-runner.yml")
	_ = os.WriteFile(cfg, []byte(fmt.Sprintf("data_dir: '%s'\ntools:\n  manifest: '%s'\n", data, manifest)), 0o644)

	out, err := runCLIWithStdin(t, "", "--config", cfg, "provision-tools")
	if err != nil {
		t.Fatalf("provision-tools: %v\n%s", err, out)
	}
	if !strings.Contains(out, "mytool 1.0: downloaded") {
		t.Errorf("output = %q", out)
	}
	cached := filepath.Join(data, "toolcache", "mytool", "1.0", "tool.bin")
	if b, err := os.ReadFile(cached); err != nil || string(b) != payload {
		t.Fatalf("cached file = %q, %v", b, err)
	}

	out, err = runCLIWithStdin(t, "", "--config", cfg, "provision-tools")
	if err != nil || !strings.Contains(out, "mytool 1.0: up to date") {
		t.Fatalf("second run: %v\n%s", err, out)
	}
}

func TestProvisionToolsFailsOnHashMismatch(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "tool.bin")
	_ = os.WriteFile(src, []byte("real"), 0o644)
	manifest := filepath.Join(dir, "tools.yml")
	_ = os.WriteFile(manifest, []byte(fmt.Sprintf(`tools:
  - name: mytool
    version: "1.0"
    source: '%s'
    sha256: %s
    kind: copy
`, src, strings.Repeat("0", 64))), 0o644)
	cfg := filepath.Join(dir, "sbx-runner.yml")
	_ = os.WriteFile(cfg, []byte(fmt.Sprintf("data_dir: '%s'\ntools:\n  manifest: '%s'\n", filepath.Join(dir, "data"), manifest)), 0o644)

	_, err := runCLIWithStdin(t, "", "--config", cfg, "provision-tools")
	if err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("err = %v", err)
	}
}
