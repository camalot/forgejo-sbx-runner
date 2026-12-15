package cli

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/camalot/forgejo-sbx-runner/internal/config"
	"github.com/camalot/forgejo-sbx-runner/internal/credential"
	"github.com/camalot/forgejo-sbx-runner/internal/provision"
)

func TestCheckConfigPresent(t *testing.T) {
	err := checkConfigPresent(&app{})
	if err == nil || !strings.Contains(err.Error(), "config init") {
		t.Fatalf("no config: err = %v, want an instruction to run config init", err)
	}
	if err := checkConfigPresent(&app{configFile: "x.yml"}); err != nil {
		t.Errorf("config file found: %v", err)
	}
	a := &app{}
	a.cfg.Forgejo.Instance = "https://forgejo.example/"
	if err := checkConfigPresent(a); err != nil {
		t.Errorf("instance set by flag or environment: %v", err)
	}
}

func TestRunTellsYouToRegisterWithoutAToken(t *testing.T) {
	f := newFakeForgejo(t)
	cfg, _ := writeConfig(t, f.URL)
	_, err := execute(t, context.Background(), testApp(&fakeDriver{}), "--config", cfg, "run")
	if !errors.Is(err, credential.ErrNotFound) || !strings.Contains(err.Error(), appName+" register") {
		t.Fatalf("err = %v, want ErrNotFound mentioning `%s register`", err, appName)
	}
	if len(f.requests) != 0 {
		t.Errorf("no request may be made without a token: %v", f.requests)
	}
}

func TestRunTellsYouToRegisterWhenForgejoRejectsTheToken(t *testing.T) {
	f := newFakeForgejo(t)
	cfg, data := writeConfig(t, f.URL)
	storeToken(t, data, "revoked-token")
	d := &fakeDriver{}
	_, err := execute(t, context.Background(), testApp(d), "--config", cfg, "run")
	if err == nil || !strings.Contains(err.Error(), "rejected") || !strings.Contains(err.Error(), appName+" register") {
		t.Fatalf("err = %v, want a rejected-token error that says to run register", err)
	}
	if d.has("start") {
		t.Error("no sandbox may boot with a rejected token")
	}
}

func TestRunWritesDefaultToolsManifestWhenMissing(t *testing.T) {
	f := newFakeForgejo(t)
	cfg, data := writeConfig(t, f.URL)
	storeToken(t, data, "good-token")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out, err := execute(t, ctx, testApp(&fakeDriver{onExec: cancel}), "--config", cfg, "run")
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	got, err := os.ReadFile(filepath.Join(data, "tools.yml"))
	if err != nil {
		t.Fatalf("tools.yml was not created: %v", err)
	}
	if string(got) != string(provision.DefaultManifest()) {
		t.Error("tools.yml is not the embedded default")
	}
	if !strings.Contains(out, "no tools manifest found") {
		t.Errorf("the log does not say the manifest was created:\n%s", out)
	}
}

func TestRunKeepsAnExistingToolsManifest(t *testing.T) {
	f := newFakeForgejo(t)
	cfg, data := writeConfig(t, f.URL)
	storeToken(t, data, "good-token")
	if err := os.MkdirAll(data, 0o750); err != nil {
		t.Fatal(err)
	}
	mine := filepath.Join(data, "tools.yml")
	if err := os.WriteFile(mine, []byte("tools: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if out, err := execute(t, ctx, testApp(&fakeDriver{onExec: cancel}), "--config", cfg, "run"); err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	if got, _ := os.ReadFile(mine); string(got) != "tools: []\n" {
		t.Errorf("the operator's manifest was overwritten: %q", got)
	}
}

func TestEnsureToolsManifestFailsForAnExplicitMissingPath(t *testing.T) {
	var cfg config.Config
	cfg.Tools.Manifest = filepath.Join(t.TempDir(), "mine.yml")
	err := ensureToolsManifest(cfg, discardLogger())
	if err == nil || !strings.Contains(err.Error(), "tools init") {
		t.Fatalf("err = %v, want a failure naming tools init", err)
	}
	if _, statErr := os.Stat(cfg.Tools.Manifest); statErr == nil {
		t.Error("an explicitly configured manifest must not be created behind the operator's back")
	}
}

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }
