package provision

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// Runner runs a program and returns its standard output. The default runs it
// as a child process with no shell, so arguments are never parsed.
type Runner func(ctx context.Context, name string, args ...string) (string, error)

// Release is the newest version of a tool that its source offers.
type Release struct {
	Version string // for the manifest's version
	Tag     string // for xget's --tag; empty for winget
}

// Acquirer fetches tools on the host. winget and xget are not available in the
// guest, and the guest installs only from the cache this fills. The zero value
// is ready to use.
type Acquirer struct {
	Run       Runner       // default: run the program
	Client    *http.Client // default: http.DefaultClient
	GitHubAPI string       // default: https://api.github.com
	// XGetPath returns the xget executable to run, installing it if needed.
	// Default: "xget" from PATH.
	XGetPath func(ctx context.Context) (string, error)
}

func (a *Acquirer) run(ctx context.Context, name string, args ...string) (string, error) {
	if a.Run != nil {
		return a.Run(ctx, name, args...)
	}
	return execRun(ctx, name, args...)
}

func (a *Acquirer) client() *http.Client {
	if a.Client != nil {
		return a.Client
	}
	return http.DefaultClient
}

func execRun(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // G204: the program is fixed (winget or xget); arguments are validated manifest values
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		switch {
		case errors.Is(err, exec.ErrNotFound):
			return "", fmt.Errorf("%s is not installed or not on PATH", name)
		case errors.As(err, &ee):
			detail := strings.TrimSpace(string(ee.Stderr))
			if detail == "" {
				detail = lastLines(string(out), 3)
			}
			return "", fmt.Errorf("%s failed (%w): %s", name, err, detail)
		}
		return "", err
	}
	return string(out), nil
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n")), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// Fetch implements Fetcher.
func (a *Acquirer) Fetch(ctx context.Context, t Tool, dst io.Writer) error {
	switch {
	case t.Winget != "":
		return a.fetchWinget(ctx, t, dst)
	case t.XGet != "":
		return a.fetchXGet(ctx, t, dst)
	default:
		return fetchSource(ctx, a.client(), t.Source, dst)
	}
}

func (a *Acquirer) fetchWinget(ctx context.Context, t Tool, dst io.Writer) error {
	dir, err := os.MkdirTemp("", "sbx-winget-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	// winget checks the installer against the hash in its own manifest; the
	// manifest's sha256 then pins what we got.
	if _, err := a.run(ctx, "winget", "download", "--id", t.Winget, "--exact", "--version", t.Version,
		"--architecture", wingetArch(t.ResolvedArch()), "--download-directory", dir,
		"--accept-package-agreements", "--accept-source-agreements", "--disable-interactivity"); err != nil {
		return err
	}
	return copyOnlyFile(dir, dst, ".yaml", ".yml") // winget also leaves the package manifest
}

// wingetArch is winget's name for a Go architecture; x64 when unknown.
func wingetArch(arch string) string {
	if arch == ArchARM64 {
		return "arm64"
	}
	return "x64"
}

func (a *Acquirer) fetchXGet(ctx context.Context, t Tool, dst io.Writer) error {
	dir, err := os.MkdirTemp("", "sbx-xget-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	// --binary keeps the extension, so name it from file without one.
	binary := strings.TrimSuffix(t.File, filepath.Ext(t.File))
	xget := "xget"
	if a.XGetPath != nil {
		if xget, err = a.XGetPath(ctx); err != nil {
			return err
		}
	}
	if _, err := a.run(ctx, xget, "install", t.XGet, "--tag", t.ReleaseTag(), "--to", dir,
		"--binary", binary, "--untracked", "--non-interactive", "--quiet"); err != nil {
		return err
	}
	return copyOnlyFile(dir, dst)
}

// copyOnlyFile copies the single file in dir (ignoring the listed extensions)
// to dst. Anything else is ambiguous and an error rather than a guess.
func copyOnlyFile(dir string, dst io.Writer, ignoreExt ...string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() || containsFold(ignoreExt, filepath.Ext(e.Name())) {
			continue
		}
		names = append(names, e.Name())
	}
	if len(names) != 1 {
		return fmt.Errorf("expected one downloaded file, found %d (%s)", len(names), strings.Join(names, ", "))
	}
	f, err := os.Open(filepath.Join(dir, names[0])) //nolint:gosec // G304: a file in a temporary directory this process made
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	_, err = io.Copy(dst, f)
	return err
}

func containsFold(list []string, s string) bool {
	for _, v := range list {
		if strings.EqualFold(v, s) {
			return true
		}
	}
	return false
}

var wingetVersionRe = regexp.MustCompile(`(?m)^Version:\s*(\S+)\s*$`)

// Latest returns the newest release of a winget or xget tool.
func (a *Acquirer) Latest(ctx context.Context, t Tool) (Release, error) {
	switch {
	case t.Winget != "":
		out, err := a.run(ctx, "winget", "show", "--id", t.Winget, "--exact",
			"--accept-source-agreements", "--disable-interactivity")
		if err != nil {
			return Release{}, err
		}
		m := wingetVersionRe.FindStringSubmatch(out)
		if m == nil || !safeName.MatchString(m[1]) {
			return Release{}, fmt.Errorf("could not read the version of %s from winget", t.Winget)
		}
		return Release{Version: m[1]}, nil

	case t.XGet != "":
		base := a.GitHubAPI
		if base == "" {
			base = "https://api.github.com"
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/repos/"+t.XGet+"/releases/latest", nil)
		if err != nil {
			return Release{}, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		resp, err := a.client().Do(req)
		if err != nil {
			return Release{}, err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return Release{}, fmt.Errorf("latest release of %s: %s", t.XGet, resp.Status)
		}
		var body struct {
			Tag string `json:"tag_name"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
			return Release{}, fmt.Errorf("latest release of %s: %w", t.XGet, err)
		}
		if !safeName.MatchString(body.Tag) {
			return Release{}, fmt.Errorf("latest release of %s has an unusable tag %q", t.XGet, body.Tag)
		}
		return Release{Version: versionFromTag(body.Tag), Tag: body.Tag}, nil
	}
	return Release{}, errors.New("no winget or xget source to check for updates")
}

var tagPrefixRe = regexp.MustCompile(`^[A-Za-z_-]+([0-9])`)

// versionFromTag drops a leading word such as "v" or "jq-" from a release tag,
// so v13.3.0 and jq-1.8.2 become 13.3.0 and 1.8.2. A tag with no version after
// the prefix is used as it is.
func versionFromTag(tag string) string {
	if m := tagPrefixRe.FindStringSubmatchIndex(tag); m != nil {
		return tag[m[2]:]
	}
	return tag
}
