package provision

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// argAfter returns the argument following flag.
func argAfter(args []string, flag string) string {
	if i := slices.Index(args, flag); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

func TestFetchWingetRunsWingetAndReturnsTheInstaller(t *testing.T) {
	var gotName string
	var gotArgs []string
	a := &Acquirer{Run: func(_ context.Context, name string, args ...string) (string, error) {
		gotName, gotArgs = name, args
		dir := argAfter(args, "--download-directory")
		_ = os.WriteFile(filepath.Join(dir, "Pkg_1.2_X64.msi"), []byte("installer"), 0o600)
		_ = os.WriteFile(filepath.Join(dir, "Pkg_1.2_X64.yaml"), []byte("manifest"), 0o600) // must be ignored
		return "", nil
	}}

	var b strings.Builder
	err := a.Fetch(context.Background(), Tool{Name: "p", Version: "1.2", Winget: "Vendor.Pkg", File: "p.msi"}, &b)
	if err != nil {
		t.Fatal(err)
	}
	if b.String() != "installer" {
		t.Errorf("content = %q, want the installer and not the manifest", b.String())
	}
	if gotName != "winget" || argAfter(gotArgs, "--id") != "Vendor.Pkg" || argAfter(gotArgs, "--version") != "1.2" {
		t.Errorf("ran %s %v", gotName, gotArgs)
	}
	for _, want := range []string{"--exact", "--accept-package-agreements", "--accept-source-agreements", "--disable-interactivity"} {
		if !slices.Contains(gotArgs, want) {
			t.Errorf("missing %s in %v", want, gotArgs)
		}
	}
	if dir := argAfter(gotArgs, "--download-directory"); dir != "" {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Error("the temporary download directory was left behind")
		}
	}
}

func TestFetchXGetNamesTheBinaryAndPinsTheTag(t *testing.T) {
	var gotArgs []string
	a := &Acquirer{Run: func(_ context.Context, name string, args ...string) (string, error) {
		gotArgs = args
		_ = os.WriteFile(filepath.Join(argAfter(args, "--to"), "tool.exe"), []byte("binary"), 0o600)
		return "", nil
	}}
	var b strings.Builder
	tl := Tool{Name: "tool", Version: "1.0", Tag: "tool-1.0", XGet: "owner/repo", File: "tool.exe"}
	if err := a.Fetch(context.Background(), tl, &b); err != nil || b.String() != "binary" {
		t.Fatalf("Fetch = %q, %v", b.String(), err)
	}
	if argAfter(gotArgs, "--tag") != "tool-1.0" || argAfter(gotArgs, "--binary") != "tool" || gotArgs[1] != "owner/repo" {
		t.Errorf("args = %v", gotArgs)
	}
	for _, want := range []string{"--untracked", "--non-interactive"} {
		if !slices.Contains(gotArgs, want) {
			t.Errorf("missing %s in %v", want, gotArgs)
		}
	}

	// Without a tag, the version is the tag.
	tl.Tag = ""
	_ = a.Fetch(context.Background(), tl, &strings.Builder{})
	if argAfter(gotArgs, "--tag") != "1.0" {
		t.Errorf("tag = %q, want the version", argAfter(gotArgs, "--tag"))
	}
}

func TestFetchRefusesAnAmbiguousDownload(t *testing.T) {
	for name, files := range map[string][]string{"none": nil, "two": {"a.exe", "b.exe"}} {
		a := &Acquirer{Run: func(_ context.Context, _ string, args ...string) (string, error) {
			for _, f := range files {
				_ = os.WriteFile(filepath.Join(argAfter(args, "--to"), f), []byte("x"), 0o600)
			}
			return "", nil
		}}
		err := a.Fetch(context.Background(), Tool{XGet: "o/r", Version: "1", File: "x.exe"}, &strings.Builder{})
		if err == nil || !strings.Contains(err.Error(), "expected one downloaded file") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestFetchReportsProgramFailure(t *testing.T) {
	a := &Acquirer{Run: func(context.Context, string, ...string) (string, error) { return "", errors.New("winget failed") }}
	if err := a.Fetch(context.Background(), Tool{Winget: "A.B", Version: "1", File: "x"}, &strings.Builder{}); err == nil {
		t.Fatal("expected error")
	}
}

func TestFetchPlainSourceStillWorks(t *testing.T) {
	src := filepath.Join(t.TempDir(), "f.bin")
	_ = os.WriteFile(src, []byte("plain"), 0o600)
	var b strings.Builder
	if err := (&Acquirer{}).Fetch(context.Background(), Tool{Source: src}, &b); err != nil || b.String() != "plain" {
		t.Fatalf("%q, %v", b.String(), err)
	}
}

func TestLatestWinget(t *testing.T) {
	show := func(out string) *Acquirer {
		return &Acquirer{Run: func(_ context.Context, name string, args ...string) (string, error) {
			if name != "winget" || args[0] != "show" || argAfter(args, "--id") != "A.B" {
				t.Errorf("ran %s %v", name, args)
			}
			return out, nil
		}}
	}
	rel, err := show("Found B [A.B]\r\nVersion: 4.55.1\r\nPublisher: x\r\n").Latest(context.Background(), Tool{Winget: "A.B"})
	if err != nil || rel.Version != "4.55.1" || rel.Tag != "" {
		t.Fatalf("Latest = %+v, %v", rel, err)
	}
	if _, err := show("no version here").Latest(context.Background(), Tool{Winget: "A.B"}); err == nil {
		t.Error("expected an error when the version cannot be read")
	}
	if _, err := show("Version: ../../evil").Latest(context.Background(), Tool{Winget: "A.B"}); err == nil {
		t.Error("a version that is not a safe name must be rejected")
	}
}

func TestLatestXGetReadsTheGitHubTag(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/v/releases/latest":
			fmt.Fprint(w, `{"tag_name":"v13.3.0"}`)
		case "/repos/o/prefixed/releases/latest":
			fmt.Fprint(w, `{"tag_name":"jq-1.8.2"}`)
		case "/repos/o/bad/releases/latest":
			fmt.Fprint(w, `{"tag_name":"../x y"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	a := &Acquirer{GitHubAPI: srv.URL}

	for repo, want := range map[string]Release{
		"o/v":        {Version: "13.3.0", Tag: "v13.3.0"},
		"o/prefixed": {Version: "1.8.2", Tag: "jq-1.8.2"},
	} {
		got, err := a.Latest(context.Background(), Tool{XGet: repo})
		if err != nil || got != want {
			t.Errorf("%s = %+v, %v; want %+v", repo, got, err, want)
		}
	}
	for _, repo := range []string{"o/bad", "o/missing"} {
		if _, err := a.Latest(context.Background(), Tool{XGet: repo}); err == nil {
			t.Errorf("%s: expected an error", repo)
		}
	}
	if _, err := a.Latest(context.Background(), Tool{Source: "https://x"}); err == nil {
		t.Error("a plain source has no latest version")
	}
}

func TestVersionFromTag(t *testing.T) {
	for tag, want := range map[string]string{
		"v1.2.3": "1.2.3", "jq-1.8.2": "1.8.2", "1.2.3": "1.2.3", "release": "release", "v": "v", "tool_v2": "2",
	} {
		if got := versionFromTag(tag); got != want {
			t.Errorf("versionFromTag(%q) = %q, want %q", tag, got, want)
		}
	}
}

func TestFetchWingetAsksForTheToolsArchitecture(t *testing.T) {
	for arch, want := range map[string]string{ArchAMD64: "x64", ArchARM64: "arm64", "": "x64"} {
		var gotArgs []string
		a := &Acquirer{Run: func(_ context.Context, _ string, args ...string) (string, error) {
			gotArgs = args
			_ = os.WriteFile(filepath.Join(argAfter(args, "--download-directory"), "p.msi"), []byte("x"), 0o600)
			return "", nil
		}}
		tl, err := Tool{Name: "p", Version: "1", Winget: "V.P", File: "p.msi", Arch: []string{ArchAMD64, ArchARM64}}.Resolve(arch)
		if arch == "" {
			tl, err = Tool{Name: "p", Version: "1", Winget: "V.P", File: "p.msi"}, nil
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Fetch(context.Background(), tl, io.Discard); err != nil {
			t.Fatal(err)
		}
		if got := argAfter(gotArgs, "--architecture"); got != want {
			t.Errorf("arch %q: --architecture %q, want %q", arch, got, want)
		}
	}
}
