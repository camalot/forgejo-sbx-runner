package provision

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// Fetcher copies the content of t's source to dst. Which source applies
// (a URL or path, winget or xget) is the Fetcher's business.
type Fetcher func(ctx context.Context, t Tool, dst io.Writer) error

// DefaultFetcher fetches a tool with the default Acquirer: http(s) URLs and
// local files directly, winget and xget by running them on the host.
func DefaultFetcher(ctx context.Context, t Tool, dst io.Writer) error {
	return (&Acquirer{}).Fetch(ctx, t, dst)
}

// fetchSource downloads http(s) URLs and copies local files (a plain path or a
// file: URL).
func fetchSource(ctx context.Context, client *http.Client, source string, dst io.Writer) error {
	u, err := url.Parse(source)
	if err == nil && (u.Scheme == "http" || u.Scheme == "https") {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req) // no overall timeout: large tools, bounded by ctx
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("download %s: %s", source, resp.Status)
		}
		_, err = io.Copy(dst, resp.Body)
		return err
	}

	local := source
	if err == nil && u.Scheme == "file" {
		local = strings.TrimPrefix(u.Path, "/")
		if u.Host != "" {
			local = `\\` + u.Host + u.Path // file://server/share/x
		}
	}
	f, err := os.Open(local) //nolint:gosec // G304: a local tool source is chosen by the operator in tools.yml
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	_, err = io.Copy(dst, f)
	return err
}

// SyncResult describes what SyncTools did for one tool.
type SyncResult struct {
	Tool       Tool
	Path       string
	Downloaded bool // false when the cached copy already matched
}

// SyncTools makes sure every tool is present in cacheDir with the SHA-256 the
// manifest declares. Tools whose cached file already matches are left alone, so
// repeated runs download nothing. Every tool is attempted; failures are joined.
func SyncTools(ctx context.Context, cacheDir string, tools []Tool, fetch Fetcher) ([]SyncResult, error) {
	if fetch == nil {
		fetch = DefaultFetcher
	}
	var (
		results []SyncResult
		errs    []error
	)
	for _, t := range tools {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		res, err := syncTool(ctx, cacheDir, t, fetch)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s %s: %w", t.Name, t.Version, err))
			continue
		}
		results = append(results, res)
	}
	return results, errors.Join(errs...)
}

func syncTool(ctx context.Context, cacheDir string, t Tool, fetch Fetcher) (SyncResult, error) {
	dest := t.CachePath(cacheDir)
	res := SyncResult{Tool: t, Path: dest}

	if sum, err := hashFile(dest); err == nil && strings.EqualFold(sum, t.SHA256) {
		return res, nil // already verified
	}

	if err := os.MkdirAll(filepath.Dir(dest), 0o750); err != nil {
		return res, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".download-*")
	if err != nil {
		return res, err
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // no-op after a successful rename

	h := sha256.New()
	if err := fetch(ctx, t, io.MultiWriter(tmp, h)); err != nil {
		_ = tmp.Close()
		return res, err
	}
	if err := tmp.Close(); err != nil {
		return res, err
	}
	if got := hex.EncodeToString(h.Sum(nil)); !strings.EqualFold(got, t.SHA256) {
		return res, fmt.Errorf("sha256 mismatch: manifest says %s, download is %s", strings.ToLower(t.SHA256), got)
	}
	if err := os.Rename(tmp.Name(), dest); err != nil {
		// Windows cannot rename over an existing file.
		if rmErr := os.Remove(dest); rmErr != nil {
			return res, err
		}
		if err := os.Rename(tmp.Name(), dest); err != nil {
			return res, err
		}
	}
	res.Downloaded = true
	return res, nil
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path) //nolint:gosec // G304: path is a cache location derived from the manifest
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
