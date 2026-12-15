package provision

import (
	"reflect"
	"strings"
	"testing"
)

const sha = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestParseManifest(t *testing.T) {
	m, err := ParseManifest([]byte(`
tools:
  - name: forgejo-runner
    version: "13.0.0"
    source: https://example.test/dl/forgejo-runner-windows-amd64.exe?token=abc
    sha256: ` + sha + `
    kind: copy
    file: forgejo-runner.exe
    path_add: ["."]
  - name: git
    version: 2.47.1
    source: C:\mirror\PortableGit.zip
    sha256: ` + strings.ToUpper(sha) + `
    kind: zip
    path_add: [cmd, 'C:\absolute\bin']
    profiles: [base, dotnet]
`))
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Tools) != 2 {
		t.Fatalf("tools = %d", len(m.Tools))
	}
	if got := m.Tools[0].Profiles; !reflect.DeepEqual(got, []string{"base"}) {
		t.Errorf("default profiles = %v, want [base]", got)
	}
	if got := m.Tools[1].CacheFile(); got != "PortableGit.zip" {
		t.Errorf("CacheFile for a local path = %q", got)
	}
}

func TestCacheFile(t *testing.T) {
	tests := map[string]string{
		"https://example.test/a/b/tool.zip?x=1":  "tool.zip",
		"https://example.test/a/b/tool.zip#frag": "tool.zip",
		`C:\mirror\tool.msi`:                     "tool.msi",
		"file:///C:/mirror/tool.exe":             "tool.exe",
		`\\server\share\tool.zip`:                "tool.zip",
		"./relative/tool.zip":                    "tool.zip",
	}
	for source, want := range tests {
		if got := (Tool{Source: source}).CacheFile(); got != want {
			t.Errorf("CacheFile(%q) = %q, want %q", source, got, want)
		}
	}
	if got := (Tool{Source: "https://x/y.zip", File: "custom.zip"}).CacheFile(); got != "custom.zip" {
		t.Errorf("explicit file ignored: %q", got)
	}
}

func TestManifestValidation(t *testing.T) {
	base := func(extra string) string {
		return "tools:\n  - name: t\n    version: 1.0\n    source: https://x/t.zip\n    sha256: " + sha + "\n    kind: zip\n" + extra
	}
	tests := []struct {
		name string
		yaml string
		want string
	}{
		{"valid", base(""), ""},
		{"unknown key (typo)", base("    sha25: abc\n"), "sha25"},
		{"bad name", strings.Replace(base(""), "name: t", "name: ../evil", 1), "name"},
		{"bad version", strings.Replace(base(""), "version: 1.0", `version: "1/0"`, 1), "version"},
		{"short hash", strings.Replace(base(""), sha, "abc", 1), "sha256"},
		{"missing source", strings.Replace(base(""), "source: https://x/t.zip", "source: ''", 1), "source"},
		{"bad kind", strings.Replace(base(""), "kind: zip", "kind: rpm", 1), "kind"},
		{"exe needs install", strings.Replace(base(""), "kind: zip", "kind: exe", 1), "install"},
		{"script needs install", strings.Replace(base(""), "kind: zip", "kind: script", 1), "install"},
		{"path_add climbs out", base("    path_add: ['..\\\\x']\n"), "climb"},
		{"path_add empty", base("    path_add: ['']\n"), "empty"},
		{"absolute path_add may contain dots", base("    path_add: ['C:\\\\a\\\\..\\\\b']\n"), ""},
		{"duplicate", base("") + base("")[len("tools:\n"):], "duplicate"},
		{"cache file name unusable", strings.Replace(base(""), "https://x/t.zip", "https://x/", 1), "file"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseManifest([]byte(tt.yaml))
			if tt.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want substring %q", err, tt.want)
			}
		})
	}
}

func TestEmptyManifestIsValid(t *testing.T) {
	m, err := ParseManifest(nil)
	if err != nil || len(m.Tools) != 0 {
		t.Fatalf("ParseManifest(nil) = %+v, %v", m, err)
	}
}

func TestSelectByProfile(t *testing.T) {
	m := Manifest{Tools: []Tool{
		{Name: "a", Profiles: []string{"base"}},
		{Name: "b", Profiles: []string{"dotnet"}},
		{Name: "c", Profiles: []string{"base", "dotnet"}},
	}}
	names := func(ts []Tool) (out []string) {
		for _, t := range ts {
			out = append(out, t.Name)
		}
		return
	}
	if got := names(m.Select([]string{"base"})); !reflect.DeepEqual(got, []string{"a", "c"}) {
		t.Errorf("base = %v", got)
	}
	if got := names(m.Select([]string{"base", "dotnet"})); !reflect.DeepEqual(got, []string{"a", "b", "c"}) {
		t.Errorf("both = %v (manifest order, no duplicates)", got)
	}
	if got := m.Select([]string{"none"}); len(got) != 0 {
		t.Errorf("none = %v", got)
	}
}
