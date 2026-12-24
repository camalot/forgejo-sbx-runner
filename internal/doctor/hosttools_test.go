package doctor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/camalot/forgejo-sbx-runner/internal/config"
	"github.com/camalot/forgejo-sbx-runner/internal/provision"
)

func TestCheckXGet(t *testing.T) {
	p := &provision.XGetProvider{
		Dir:    filepath.Join(t.TempDir(), "bin"),
		Pin:    provision.XGetPin{Version: "1.0", Artifacts: map[string]provision.PinArtifact{"amd64": {ExeSHA256: strings.Repeat("a", 64)}}},
		Getenv: func(string) string { return "" },
		GOARCH: "amd64",
	}
	e := Env{XGet: p}
	if st, d := e.checkXGet(context.Background()); st != Warn || !strings.Contains(d, "tools sync") {
		t.Errorf("not installed = %v (%s)", st, d)
	}

	if err := os.MkdirAll(p.Dir, 0o750); err != nil {
		t.Fatal(err)
	}
	body := []byte("exe")
	sum := sha256.Sum256(body)
	p.Pin.Artifacts["amd64"] = provision.PinArtifact{ExeSHA256: hex.EncodeToString(sum[:])}
	if err := os.WriteFile(filepath.Join(p.Dir, "xget.exe"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	if st, d := e.checkXGet(context.Background()); st != OK {
		t.Errorf("installed = %v (%s)", st, d)
	}

	p.Getenv = func(string) string { return "custom-xget.exe" }
	if st, d := e.checkXGet(context.Background()); st != Warn || !strings.Contains(d, "not verified") {
		t.Errorf("override = %v (%s), want a warning that it is unverified", st, d)
	}

	if st, _ := (&Env{}).checkXGet(context.Background()); st != Warn {
		t.Error("an unconfigured check must be skipped with a warning")
	}
}

func TestCheckWinget(t *testing.T) {
	data := t.TempDir()
	cfg := config.Defaults()
	cfg.DataDir = data
	found := func(string) (string, error) { return "winget.exe", nil }
	missing := func(string) (string, error) { return "", errors.New("nope") }
	manifest := func(source string) {
		body := "tools:\n  - name: a\n    version: \"1\"\n    " + source + "\n    sha256: " +
			strings.Repeat("0", 64) + "\n    kind: copy\n    file: a.exe\n"
		if err := os.WriteFile(filepath.Join(data, "tools.yml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	e := Env{Config: cfg, LookPath: missing}
	if st, _ := e.checkWinget(context.Background()); st != Warn {
		t.Errorf("no manifest = %v, want Warn (the tools check reports it)", st)
	}

	manifest("xget: o/r")
	if st, d := e.checkWinget(context.Background()); st != OK || !strings.Contains(d, "not needed") {
		t.Errorf("xget-only manifest = %v (%s), want OK without winget", st, d)
	}

	manifest("winget: A.B")
	if st, _ := e.checkWinget(context.Background()); st != Warn {
		t.Errorf("winget tool, no winget = %v, want Warn", st)
	}
	e.LookPath = found
	if st, _ := e.checkWinget(context.Background()); st != OK {
		t.Errorf("winget tool, winget present = %v, want OK", st)
	}
}
