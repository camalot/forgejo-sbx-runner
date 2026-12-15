package provision

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func sum(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

func tool(name, content string) Tool {
	return Tool{Name: name, Version: "1.0", Source: "mem://" + name, SHA256: sum(content), Kind: KindCopy, File: name + ".bin"}
}

// memFetcher serves content by tool name and counts fetches.
func memFetcher(content map[string]string, calls *int) Fetcher {
	return func(_ context.Context, t Tool, dst io.Writer) error {
		*calls++
		c, ok := content[strings.TrimPrefix(t.Source, "mem://")]
		if !ok {
			return errors.New("404 not found")
		}
		_, err := io.WriteString(dst, c)
		return err
	}
}

func TestSyncToolsDownloadsVerifiesAndCaches(t *testing.T) {
	dir := t.TempDir()
	calls := 0
	fetch := memFetcher(map[string]string{"a": "alpha", "b": "beta"}, &calls)
	tools := []Tool{tool("a", "alpha"), tool("b", "beta")}

	res, err := SyncTools(context.Background(), dir, tools, fetch)
	if err != nil || len(res) != 2 || !res[0].Downloaded || !res[1].Downloaded {
		t.Fatalf("first sync: %+v, %v", res, err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "a", "1.0", "a.bin"))
	if err != nil || string(data) != "alpha" {
		t.Fatalf("cached file = %q, %v", data, err)
	}

	res, err = SyncTools(context.Background(), dir, tools, fetch)
	if err != nil || res[0].Downloaded || res[1].Downloaded {
		t.Fatalf("second sync should be a no-op: %+v, %v", res, err)
	}
	if calls != 2 {
		t.Errorf("fetch calls = %d, want 2 (nothing re-downloaded)", calls)
	}
}

func TestSyncToolsRejectsHashMismatchAndKeepsNothing(t *testing.T) {
	dir := t.TempDir()
	calls := 0
	bad := tool("a", "alpha")
	bad.SHA256 = sum("something else")

	_, err := SyncTools(context.Background(), dir, []Tool{bad}, memFetcher(map[string]string{"a": "alpha"}, &calls))
	if err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("err = %v", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(dir, "a", "1.0")); len(entries) != 0 {
		t.Errorf("a download that failed verification was kept: %v", entries)
	}
}

func TestSyncToolsReplacesCorruptedCacheEntry(t *testing.T) {
	dir := t.TempDir()
	calls := 0
	tl := tool("a", "alpha")
	p := tl.CachePath(dir)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := SyncTools(context.Background(), dir, []Tool{tl}, memFetcher(map[string]string{"a": "alpha"}, &calls))
	if err != nil || !res[0].Downloaded {
		t.Fatalf("sync: %+v, %v", res, err)
	}
	if data, _ := os.ReadFile(p); string(data) != "alpha" {
		t.Errorf("cache still holds %q", data)
	}
}

func TestSyncToolsAttemptsEveryToolAndJoinsErrors(t *testing.T) {
	dir := t.TempDir()
	calls := 0
	tools := []Tool{tool("missing", "x"), tool("b", "beta")}

	res, err := SyncTools(context.Background(), dir, tools, memFetcher(map[string]string{"b": "beta"}, &calls))
	if err == nil || !strings.Contains(err.Error(), "missing 1.0") {
		t.Fatalf("err = %v", err)
	}
	if len(res) != 1 || res[0].Tool.Name != "b" {
		t.Errorf("results = %+v; the good tool must still be synced", res)
	}
}

func TestSyncToolsStopsOnCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls := 0
	_, err := SyncTools(ctx, t.TempDir(), []Tool{tool("a", "x")}, memFetcher(nil, &calls))
	if !errors.Is(err, context.Canceled) || calls != 0 {
		t.Fatalf("err = %v, calls = %d", err, calls)
	}
}

func TestDefaultFetcher(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ok" {
			fmt.Fprint(w, "payload")
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	fetch := func(source string) (string, error) {
		var b strings.Builder
		err := DefaultFetcher(context.Background(), Tool{Source: source}, &b)
		return b.String(), err
	}

	if got, err := fetch(srv.URL + "/ok"); err != nil || got != "payload" {
		t.Errorf("http: %q, %v", got, err)
	}
	if _, err := fetch(srv.URL + "/nope"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("http 404: %v", err)
	}

	local := filepath.Join(t.TempDir(), "local.bin")
	if err := os.WriteFile(local, []byte("on disk"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := fetch(local); err != nil || got != "on disk" {
		t.Errorf("local path: %q, %v", got, err)
	}
	if got, err := fetch("file:///" + filepath.ToSlash(local)); err != nil || got != "on disk" {
		t.Errorf("file URL: %q, %v", got, err)
	}
	if _, err := fetch(filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Error("missing local file should fail")
	}
}
