package provision

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func sumHex(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// makeZip builds an archive with the given members.
func makeZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(w, body)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// xgetFixture returns a provider whose "download" serves archive, and a counter of downloads.
func xgetFixture(t *testing.T, archive []byte, exe string) (*XGetProvider, *int) {
	t.Helper()
	downloads := 0
	p := &XGetProvider{
		Dir: filepath.Join(t.TempDir(), "bin"),
		Pin: XGetPin{Version: "1.0", Artifacts: map[string]PinArtifact{
			"amd64": {URL: "https://example.test/xget.zip", ZipSHA256: sumHex(archive), ExeSHA256: sumHex([]byte(exe))},
		}},
		Fetch: func(_ context.Context, url string, dst io.Writer) error {
			downloads++
			if url != "https://example.test/xget.zip" {
				t.Errorf("fetched %s", url)
			}
			_, err := dst.Write(archive)
			return err
		},
		Protect: func(string) error { return nil },
		Getenv:  func(string) string { return "" },
		GOARCH:  "amd64",
	}
	return p, &downloads
}

func TestXGetInstallsThePinnedBinaryOnceAndReusesIt(t *testing.T) {
	archive := makeZip(t, map[string]string{"xget.exe": "binary", "README.md": "docs"})
	p, downloads := xgetFixture(t, archive, "binary")

	if state, _ := p.Status(); state != XGetMissing {
		t.Fatalf("state before install = %v", state)
	}
	path, err := p.Path(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != "binary" {
		t.Errorf("installed %q", got)
	}
	if state, _ := p.Status(); state != XGetReady {
		t.Errorf("state after install = %v", state)
	}
	if _, err := p.Path(context.Background()); err != nil || *downloads != 1 {
		t.Errorf("second Path: err = %v, downloads = %d; an installed, verified binary must not be fetched again", err, *downloads)
	}
	if entries, _ := os.ReadDir(p.Dir); len(entries) != 1 {
		t.Errorf("temporary files left in %s: %v", p.Dir, entries)
	}
}

func TestXGetReplacesATamperedBinary(t *testing.T) {
	archive := makeZip(t, map[string]string{"xget.exe": "binary"})
	p, downloads := xgetFixture(t, archive, "binary")
	if _, err := p.Path(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Another account swaps the executable.
	if err := os.WriteFile(filepath.Join(p.Dir, "xget.exe"), []byte("evil"), 0o600); err != nil {
		t.Fatal(err)
	}
	if state, _ := p.Status(); state != XGetMissing {
		t.Fatalf("a modified binary must not count as ready, got %v", state)
	}
	path, err := p.Path(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != "binary" || *downloads != 2 {
		t.Errorf("content %q after %d downloads; want the pinned binary restored", got, *downloads)
	}
}

func TestXGetRefusesBadDownloads(t *testing.T) {
	good := makeZip(t, map[string]string{"xget.exe": "binary"})

	t.Run("archive hash mismatch", func(t *testing.T) {
		p, _ := xgetFixture(t, good, "binary")
		setArtifact(p, func(a *PinArtifact) { a.ZipSHA256 = sumHex([]byte("something else")) })
		_, err := p.Path(context.Background())
		if err == nil || !strings.Contains(err.Error(), "archive sha256 mismatch") {
			t.Fatalf("err = %v", err)
		}
		if _, statErr := os.Stat(filepath.Join(p.Dir, "xget.exe")); !os.IsNotExist(statErr) {
			t.Error("nothing may be installed from an archive that failed its hash")
		}
	})
	t.Run("executable hash mismatch", func(t *testing.T) {
		p, _ := xgetFixture(t, good, "binary")
		setArtifact(p, func(a *PinArtifact) { a.ExeSHA256 = sumHex([]byte("other")) })
		if _, err := p.Path(context.Background()); err == nil || !strings.Contains(err.Error(), "xget.exe sha256 mismatch") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("no xget.exe in the archive", func(t *testing.T) {
		archive := makeZip(t, map[string]string{"sub/xget.exe": "binary"}) // a path, not the exact name
		p, _ := xgetFixture(t, archive, "binary")
		if _, err := p.Path(context.Background()); err == nil || !strings.Contains(err.Error(), "not in the archive") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("download fails", func(t *testing.T) {
		p, _ := xgetFixture(t, good, "binary")
		p.Fetch = func(context.Context, string, io.Writer) error { return errors.New("offline") }
		_, err := p.Path(context.Background())
		if err == nil || !strings.Contains(err.Error(), XGetEnv) {
			t.Fatalf("err = %v; it should mention the %s escape hatch", err, XGetEnv)
		}
	})
	t.Run("unsupported architecture", func(t *testing.T) {
		p, _ := xgetFixture(t, good, "binary")
		p.GOARCH = "riscv64"
		if _, err := p.Path(context.Background()); err == nil {
			t.Fatal("expected an error")
		}
	})
}

func TestXGetProtectsItsDirectoryBeforeWritingAnything(t *testing.T) {
	archive := makeZip(t, map[string]string{"xget.exe": "binary"})
	p, _ := xgetFixture(t, archive, "binary")
	protected := false
	p.Protect = func(dir string) error {
		protected = true
		if entries, _ := os.ReadDir(dir); len(entries) != 0 {
			t.Errorf("files existed before the directory was protected: %v", entries)
		}
		return nil
	}
	if _, err := p.Path(context.Background()); err != nil || !protected {
		t.Fatalf("err = %v, protected = %v", err, protected)
	}

	p, _ = xgetFixture(t, archive, "binary")
	p.Protect = func(string) error { return errors.New("icacls failed") }
	if _, err := p.Path(context.Background()); err == nil {
		t.Error("failing to protect the directory must stop the install")
	}
}

func TestXGetOverrideFromTheEnvironment(t *testing.T) {
	archive := makeZip(t, map[string]string{"xget.exe": "binary"})
	p, downloads := xgetFixture(t, archive, "binary")
	custom := filepath.Join(t.TempDir(), "my-xget.exe")
	_ = os.WriteFile(custom, []byte("mine"), 0o600)

	p.Getenv = func(k string) string {
		if k == XGetEnv {
			return custom
		}
		return ""
	}
	if state, path := p.Status(); state != XGetOverride || path != custom {
		t.Errorf("Status = %v, %s", state, path)
	}
	if path, err := p.Path(context.Background()); err != nil || path != custom || *downloads != 0 {
		t.Errorf("Path = %s, %v, downloads %d", path, err, *downloads)
	}

	p.Getenv = func(string) string { return filepath.Join(t.TempDir(), "missing.exe") }
	if _, err := p.Path(context.Background()); err == nil {
		t.Error("an override that does not exist must be an error, not a silent fallback")
	}
}

// setArtifact edits the amd64 artifact of p's pin.
func setArtifact(p *XGetProvider, edit func(*PinArtifact)) {
	a := p.Pin.Artifacts["amd64"]
	edit(&a)
	p.Pin.Artifacts["amd64"] = a
}

func TestDefaultXGetPinLooksRight(t *testing.T) {
	p := DefaultXGetPin
	for _, arch := range []string{"amd64", "arm64"} { // every architecture goreleaser builds
		a, err := p.For(arch)
		if err != nil {
			t.Errorf("%s: %v", arch, err)
			continue
		}
		for name, h := range map[string]string{"zip": a.ZipSHA256, "exe": a.ExeSHA256} {
			if !sha256Re.MatchString(h) {
				t.Errorf("%s %s hash %q is not 64 hex digits", arch, name, h)
			}
		}
		if !strings.HasPrefix(a.URL, "https://") || !strings.Contains(a.URL, p.Version) || !strings.Contains(a.URL, "windows_"+arch) {
			t.Errorf("%s URL %q does not match version %s and architecture", arch, a.URL, p.Version)
		}
	}
	if a, b := p.Artifacts["amd64"], p.Artifacts["arm64"]; a.ZipSHA256 == b.ZipSHA256 || a.ExeSHA256 == b.ExeSHA256 {
		t.Error("amd64 and arm64 share a hash; one of them was copied")
	}
}

func TestXGetInstallsTheArchitecturesOwnBuild(t *testing.T) {
	archive := makeZip(t, map[string]string{"xget.exe": "arm-binary"})
	p, _ := xgetFixture(t, archive, "arm-binary")
	p.Pin.Artifacts["arm64"] = p.Pin.Artifacts["amd64"]
	delete(p.Pin.Artifacts, "amd64")
	p.GOARCH = "arm64"
	if _, err := p.Path(context.Background()); err != nil {
		t.Fatalf("arm64 install: %v", err)
	}
}

func TestAcquirerRunsTheResolvedXGet(t *testing.T) {
	var ran string
	a := &Acquirer{
		XGetPath: func(context.Context) (string, error) { return `C:\bin\xget.exe`, nil },
		Run: func(_ context.Context, name string, args ...string) (string, error) {
			ran = name
			_ = os.WriteFile(filepath.Join(argAfter(args, "--to"), "t.exe"), []byte("x"), 0o600)
			return "", nil
		},
	}
	if err := a.Fetch(context.Background(), Tool{XGet: "o/r", Version: "1", File: "t.exe"}, &strings.Builder{}); err != nil {
		t.Fatal(err)
	}
	if ran != `C:\bin\xget.exe` {
		t.Errorf("ran %q, want the resolved path and not xget from PATH", ran)
	}

	a.XGetPath = func(context.Context) (string, error) { return "", errors.New("cannot install") }
	if err := a.Fetch(context.Background(), Tool{XGet: "o/r", Version: "1", File: "t.exe"}, &strings.Builder{}); err == nil {
		t.Error("a failure to provide xget must stop the fetch")
	}
}
