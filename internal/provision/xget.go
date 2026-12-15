package provision

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// XGetEnv names the environment variable that points at an xget executable to
// use instead of the pinned one, for hosts that cannot reach GitHub.
const XGetEnv = "SBX_RUNNER_XGET"

// XGetPin identifies the one xget release sbx-runner trusts. It is a host tool:
// it is never copied into a sandbox. Update it, with both hashes taken from the
// release's checksums.txt and the extracted file, when moving to a newer xget.
type XGetPin struct {
	Version   string
	URL       string // zip archive
	ZipSHA256 string
	ExeSHA256 string // of xget.exe inside the archive
}

// DefaultXGetPin is the xget release this version of sbx-runner uses.
var DefaultXGetPin = XGetPin{
	Version:   "2.8.2",
	URL:       "https://github.com/camalot/xget/releases/download/v2.8.2/xget_2.8.2_windows_amd64.zip",
	ZipSHA256: "5ea2c2c122be0443b1b07f3918560bbc2bf55e843876c99c458eb3045970f406",
	ExeSHA256: "67dbdb37122eb2920b92840dcead118487ae4226b37ccca5401cd302e670a6df",
}

// maxXGetBytes bounds what is read from the archive and the executable.
const maxXGetBytes = 256 << 20

// XGetState says where xget stands.
type XGetState int

const (
	// XGetReady means the pinned xget is installed and its hash matches.
	XGetReady XGetState = iota
	// XGetMissing means it is not installed (or does not match) and Path will download it.
	XGetMissing
	// XGetOverride means SBX_RUNNER_XGET names the executable to use.
	XGetOverride
)

// XGetProvider installs and locates xget for the host. It is trust-on-pin:
// the executable's SHA-256 is checked before every use, so a file that another
// account replaced is discarded rather than run.
type XGetProvider struct {
	Dir     string // directory for xget.exe, normally <data_dir>\bin
	Pin     XGetPin
	Getenv  func(string) string                                        // default: os.Getenv
	Fetch   func(ctx context.Context, url string, dst io.Writer) error // default: HTTP GET
	Protect func(dir string) error                                     // restricts Dir; default: ProtectToolCache
	GOARCH  string                                                     // default: runtime.GOARCH
}

// NewXGetProvider returns a provider installing into dir with the default pin.
func NewXGetProvider(dir string) *XGetProvider {
	return &XGetProvider{Dir: dir, Pin: DefaultXGetPin}
}

func (p *XGetProvider) getenv(k string) string {
	if p.Getenv != nil {
		return p.Getenv(k)
	}
	return os.Getenv(k)
}

func (p *XGetProvider) exePath() string { return filepath.Join(p.Dir, "xget.exe") }

// Status reports the state without installing anything. The string is the
// path in use (or that would be used).
func (p *XGetProvider) Status() (XGetState, string) {
	if v := strings.TrimSpace(p.getenv(XGetEnv)); v != "" {
		return XGetOverride, v
	}
	if sum, err := hashFile(p.exePath()); err == nil && strings.EqualFold(sum, p.Pin.ExeSHA256) {
		return XGetReady, p.exePath()
	}
	return XGetMissing, p.exePath()
}

// Path returns the xget executable to run, installing the pinned release first
// when needed.
func (p *XGetProvider) Path(ctx context.Context) (string, error) {
	state, path := p.Status()
	switch state {
	case XGetOverride:
		if fi, err := os.Stat(path); err != nil || fi.IsDir() {
			return "", fmt.Errorf("%s=%q is not a file", XGetEnv, path)
		}
		return path, nil
	case XGetReady:
		return path, nil
	}
	if err := p.install(ctx); err != nil {
		return "", fmt.Errorf("install xget %s: %w (or set %s to an xget you trust)", p.Pin.Version, err, XGetEnv)
	}
	return p.exePath(), nil
}

func (p *XGetProvider) install(ctx context.Context) error {
	arch := p.GOARCH
	if arch == "" {
		arch = runtime.GOARCH
	}
	if arch != "amd64" {
		return fmt.Errorf("no pinned xget for %s", arch)
	}
	if err := os.MkdirAll(p.Dir, 0o750); err != nil {
		return err
	}
	protect := p.Protect
	if protect == nil {
		protect = func(d string) error { return ProtectToolCache(d, nil) }
	}
	if err := protect(p.Dir); err != nil {
		return err
	}

	// Download the archive, verifying it before anything is extracted.
	zf, err := os.CreateTemp(p.Dir, ".xget-*.zip")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(zf.Name()) }()
	h := sha256.New()
	fetch := p.Fetch
	if fetch == nil {
		fetch = func(ctx context.Context, url string, dst io.Writer) error {
			return fetchSource(ctx, http.DefaultClient, url, dst)
		}
	}
	if err := fetch(ctx, p.Pin.URL, io.MultiWriter(zf, h)); err != nil {
		_ = zf.Close()
		return err
	}
	if err := zf.Close(); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); !strings.EqualFold(got, p.Pin.ZipSHA256) {
		return fmt.Errorf("archive sha256 mismatch: pinned %s, downloaded %s", p.Pin.ZipSHA256, got)
	}

	zr, err := zip.OpenReader(zf.Name())
	if err != nil {
		return err
	}
	defer func() { _ = zr.Close() }()

	var member *zip.File
	for _, f := range zr.File {
		if f.Name == "xget.exe" { // exact name: never a path from the archive
			member = f
		}
	}
	if member == nil {
		return errors.New("xget.exe is not in the archive")
	}
	rc, err := member.Open()
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()

	tmp, err := os.CreateTemp(p.Dir, ".xget-*.exe")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // no-op after the rename
	eh := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, eh), io.LimitReader(rc, maxXGetBytes+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if n > maxXGetBytes {
		return errors.New("xget.exe in the archive is implausibly large")
	}
	if got := hex.EncodeToString(eh.Sum(nil)); !strings.EqualFold(got, p.Pin.ExeSHA256) {
		return fmt.Errorf("xget.exe sha256 mismatch: pinned %s, extracted %s", p.Pin.ExeSHA256, got)
	}

	dest := p.exePath()
	if err := os.Rename(tmp.Name(), dest); err != nil {
		// Windows cannot rename over an existing file.
		if rmErr := os.Remove(dest); rmErr != nil {
			return err
		}
		return os.Rename(tmp.Name(), dest)
	}
	return nil
}
