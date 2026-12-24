package provision

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
)

type fakeUpdater struct {
	latest  map[string]Release // by tool name
	content map[string]string  // by tool name + " " + version
	errs    map[string]error   // Latest errors by tool name
	fetched []string
}

func (f *fakeUpdater) Latest(_ context.Context, t Tool) (Release, error) {
	if err := f.errs[t.Name]; err != nil {
		return Release{}, err
	}
	return f.latest[t.Name], nil
}

func (f *fakeUpdater) Fetch(_ context.Context, t Tool, dst io.Writer) error {
	f.fetched = append(f.fetched, t.Name+" "+t.Version+" "+t.Tag)
	c, ok := f.content[t.Name+" "+t.Version]
	if !ok {
		return errors.New("404")
	}
	_, err := io.WriteString(dst, c)
	return err
}

func hexSum(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

const zeros = "0000000000000000000000000000000000000000000000000000000000000000"

const updateYAML = `# top comment
tools:
  - name: runner   # the runner
    version: "1.0.0"
    tag: v1.0.0
    xget: o/runner
    sha256: ` + zeros + `
    kind: copy
    file: runner.exe
  - name: node
    version: "25"
    winget: A.Node
    sha256: ` + zeros + `
    kind: msi
    file: node.msi
  - name: custom
    version: "1"
    source: https://example.com/c.zip
    sha256: ` + zeros + `
    kind: zip
`

func TestUpdateManifestRewritesVersionsTagsAndHashesKeepingComments(t *testing.T) {
	u := &fakeUpdater{
		latest:  map[string]Release{"runner": {Version: "2.0.0", Tag: "v2.0.0"}, "node": {Version: "26"}},
		content: map[string]string{"runner 2.0.0": "new runner", "node 26": "new node"},
	}
	out, changes, err := UpdateManifest(context.Background(), ArchAMD64, []byte(updateYAML), nil, u)
	if err != nil {
		t.Fatal(err)
	}

	m, err := ParseManifest(out)
	if err != nil {
		t.Fatalf("result is not a valid manifest: %v\n%s", err, out)
	}
	byName := map[string]Tool{}
	for _, tl := range m.Tools {
		byName[tl.Name] = tl
	}
	if r := byName["runner"]; r.Version != "2.0.0" || r.Tag != "v2.0.0" || r.SHA256 != hexSum("new runner") {
		t.Errorf("runner = %+v", r)
	}
	if n := byName["node"]; n.Version != "26" || n.SHA256 != hexSum("new node") {
		t.Errorf("node = %+v (a numeric-looking version must stay a string)", n)
	}
	if c := byName["custom"]; c.Version != "1" || c.SHA256 != zeros {
		t.Errorf("custom = %+v, must be untouched", c)
	}
	for _, keep := range []string{"# top comment", "# the runner"} {
		if !strings.Contains(string(out), keep) {
			t.Errorf("lost comment %q:\n%s", keep, out)
		}
	}

	if len(changes) != 3 {
		t.Fatalf("changes = %+v", changes)
	}
	if !changes[0].Updated() || !changes[1].Updated() || changes[2].Skipped == "" {
		t.Errorf("changes = %+v", changes)
	}
	// The hash is computed from the NEW version's download, with its new tag.
	if want := "runner 2.0.0 v2.0.0"; u.fetched[0] != want {
		t.Errorf("fetched %q, want %q", u.fetched[0], want)
	}
}

func TestUpdateManifestAddsAMissingTag(t *testing.T) {
	in := strings.Replace(updateYAML, "    tag: v1.0.0\n", "", 1)
	u := &fakeUpdater{
		latest:  map[string]Release{"runner": {Version: "2.0.0", Tag: "v2.0.0"}, "node": {Version: "25"}},
		content: map[string]string{"runner 2.0.0": "x"},
	}
	out, _, err := UpdateManifest(context.Background(), ArchAMD64, []byte(in), nil, u)
	if err != nil {
		t.Fatal(err)
	}
	m, _ := ParseManifest(out)
	if m.Tools[0].Tag != "v2.0.0" {
		t.Errorf("tag = %q", m.Tools[0].Tag)
	}
}

func TestUpdateManifestNothingToDoReturnsTheInputUnchanged(t *testing.T) {
	u := &fakeUpdater{latest: map[string]Release{"runner": {Version: "1.0.0", Tag: "v1.0.0"}, "node": {Version: "25"}}}
	out, changes, err := UpdateManifest(context.Background(), ArchAMD64, []byte(updateYAML), nil, u)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != updateYAML {
		t.Error("an up-to-date manifest must come back byte for byte, not reformatted")
	}
	if len(u.fetched) != 0 {
		t.Errorf("downloaded %v although nothing was newer", u.fetched)
	}
	for _, c := range changes {
		if c.Updated() {
			t.Errorf("%+v", c)
		}
	}
}

func TestUpdateManifestLeavesAFailingToolAloneAndUpdatesTheRest(t *testing.T) {
	u := &fakeUpdater{
		latest:  map[string]Release{"node": {Version: "26"}},
		content: map[string]string{"node 26": "n"},
		errs:    map[string]error{"runner": errors.New("rate limited")},
	}
	out, changes, err := UpdateManifest(context.Background(), ArchAMD64, []byte(updateYAML), nil, u)
	if err != nil {
		t.Fatal(err)
	}
	if changes[0].Err == nil || changes[0].Updated() {
		t.Errorf("runner change = %+v", changes[0])
	}
	m, _ := ParseManifest(out)
	if m.Tools[0].Version != "1.0.0" || m.Tools[1].Version != "26" {
		t.Errorf("versions = %s, %s", m.Tools[0].Version, m.Tools[1].Version)
	}

	// A failed download is reported, and the tool keeps its old pin.
	u = &fakeUpdater{latest: map[string]Release{"node": {Version: "26"}, "runner": {Version: "1.0.0", Tag: "v1.0.0"}}}
	_, changes, err = UpdateManifest(context.Background(), ArchAMD64, []byte(updateYAML), []string{"node"}, u)
	if err != nil || len(changes) != 1 || changes[0].Err == nil {
		t.Errorf("changes = %+v, err = %v", changes, err)
	}
}

func TestUpdateManifestRestrictsToNamedTools(t *testing.T) {
	u := &fakeUpdater{latest: map[string]Release{"node": {Version: "25"}}}
	_, changes, err := UpdateManifest(context.Background(), ArchAMD64, []byte(updateYAML), []string{"node"}, u)
	if err != nil || len(changes) != 1 || changes[0].Name != "node" {
		t.Fatalf("changes = %+v, err = %v", changes, err)
	}
}

func TestUpdateManifestRejectsAnInvalidManifest(t *testing.T) {
	if _, _, err := UpdateManifest(context.Background(), ArchAMD64, []byte("tools:\n  - name: x\n"), nil, &fakeUpdater{}); err == nil {
		t.Fatal("expected a validation error")
	}
}

func TestDiffManifests(t *testing.T) {
	have := Manifest{Tools: []Tool{{Name: "a", Version: "1"}, {Name: "b", Version: "1"}, {Name: "mine", Version: "9"}}}
	want := Manifest{Tools: []Tool{{Name: "a", Version: "1"}, {Name: "b", Version: "2"}, {Name: "c", Version: "3"}}}
	got := DiffManifests(have, want)
	wantLines := []DiffLine{
		{Name: "b", Kind: "version", Have: "1", Want: "2"},
		{Name: "c", Kind: "new", Want: "3"},
		{Name: "mine", Kind: "custom", Have: "9"},
	}
	if len(got) != len(wantLines) {
		t.Fatalf("got %+v", got)
	}
	for i := range got {
		if got[i] != wantLines[i] {
			t.Errorf("[%d] = %+v, want %+v", i, got[i], wantLines[i])
		}
		if got[i].String() == "" {
			t.Error("empty description")
		}
	}
	if len(DiffManifests(want, want)) != 0 {
		t.Error("identical manifests must have no differences")
	}
}

func TestDefaultManifestIsValidPinnedAndProvidesTheRunner(t *testing.T) {
	m, err := ParseManifest(DefaultManifest())
	if err != nil {
		t.Fatalf("shipped defaults are invalid: %v", err)
	}
	names := map[string]Tool{}
	for _, tl := range m.Tools {
		names[tl.Name] = tl
		if strings.Trim(tl.SHA256, "0") == "" {
			t.Errorf("%s still has the placeholder hash", tl.Name)
		}
		if tl.Version == "0.0.0" {
			t.Errorf("%s still has the placeholder version", tl.Version)
		}
		if tl.Winget == "" && tl.XGet == "" && tl.Source == "" {
			t.Errorf("%s has no source", tl.Name)
		}
	}
	for _, want := range []string{"forgejo-runner", "git", "node", "yq", "jq"} {
		if _, ok := names[want]; !ok {
			t.Errorf("defaults are missing %s", want)
		}
	}
	if r := names["forgejo-runner"]; !strings.Contains(strings.Join(r.PathAdd, ","), ".") {
		t.Error("the runner must add its directory to PATH, or bootstrap cannot find it")
	}
	// The caller may modify what it gets without affecting the next caller.
	b := DefaultManifest()
	b[0] = 'X'
	if DefaultManifest()[0] == 'X' {
		t.Error("DefaultManifest must return a copy")
	}
}

func TestValidateSourceRules(t *testing.T) {
	base := Tool{Name: "t", Version: "1", SHA256: zeros, Kind: KindCopy, File: "t.exe"}
	tests := []struct {
		name string
		mod  func(*Tool)
		ok   bool
	}{
		{"source", func(t *Tool) { t.Source = "https://x/t.exe" }, true},
		{"winget", func(t *Tool) { t.Winget = "A.B" }, true},
		{"xget", func(t *Tool) { t.XGet = "o/r"; t.Tag = "v1" }, true},
		{"none", func(*Tool) {}, false},
		{"two sources", func(t *Tool) { t.Source = "https://x"; t.Winget = "A.B" }, false},
		{"winget needs file", func(t *Tool) { t.Winget = "A.B"; t.File = "" }, false},
		{"winget id looks like an option", func(t *Tool) { t.Winget = "--source=evil" }, false},
		{"xget not owner/repo", func(t *Tool) { t.XGet = "justarepo" }, false},
		{"xget repo is an option", func(t *Tool) { t.XGet = "-x/y" }, false},
		{"tag on winget", func(t *Tool) { t.Winget = "A.B"; t.Tag = "v1" }, false},
		{"tag on plain source", func(t *Tool) { t.Source = "https://x"; t.Tag = "v1" }, false},
		{"unsafe tag", func(t *Tool) { t.XGet = "o/r"; t.Tag = "v1 --evil" }, false},
	}
	for _, tt := range tests {
		tl := base
		tt.mod(&tl)
		err := Manifest{Tools: []Tool{tl}}.Validate()
		if (err == nil) != tt.ok {
			t.Errorf("%s: err = %v, want ok=%v", tt.name, err, tt.ok)
		}
	}
}

func TestDefaultManifestShipsUnzipAndZipAsPinnedMSYS2Packages(t *testing.T) {
	m, err := ParseManifest(DefaultManifest())
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]int{}
	for i, tool := range m.Tools {
		byName[tool.Name] = i
	}
	for _, name := range []string{"unzip", "zip"} {
		i, ok := byName[name]
		if !ok {
			t.Errorf("default manifest has no %s", name)
			continue
		}
		tool := m.Tools[i]
		if tool.Kind != KindScript || !strings.HasPrefix(tool.Source, "https://repo.msys2.org/") || len(tool.SHA256) != 64 ||
			!strings.Contains(tool.Install, "tar.exe") || !strings.Contains(tool.Install, `C:\tools\git`) {
			t.Errorf("%s = %+v, want a pinned MSYS2 package unpacked into the git tool directory", name, tool)
		}
		if i < byName["git"] {
			t.Errorf("%s must be installed after git, which provides the MSYS runtime and the directory", name)
		}
	}
}

func TestDefaultManifestShipsTheHTTPClientsAsPinnedZips(t *testing.T) {
	m, err := ParseManifest(DefaultManifest())
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]Tool{}
	for _, tool := range m.Tools {
		byName[tool.Name] = tool
	}
	for name, pathAdd := range map[string]string{"curl": `curl-8.24.0_1-win64-mingw\bin`, "wget": "."} {
		tool, ok := byName[name]
		if !ok {
			t.Errorf("default manifest has no %s", name)
			continue
		}
		if tool.Kind != KindZip || tool.Source == "" || len(tool.SHA256) != 64 || len(tool.PathAdd) != 1 || tool.PathAdd[0] != pathAdd {
			t.Errorf("%s = %+v, want a pinned zip source with path_add %q", name, tool, pathAdd)
		}
	}
}

const archUpdateYAML = `tools:
  - name: runner
    version: "1.0.0"
    tag: v1.0.0
    xget: o/runner
    sha256: ` + zeros + `
    kind: copy
    file: runner.exe
    arm64:
      sha256: ` + ones + `
`

func TestUpdateManifestWritesTheHostArchitecturesHash(t *testing.T) {
	newer := func() *fakeUpdater {
		return &fakeUpdater{
			latest:  map[string]Release{"runner": {Version: "2.0.0", Tag: "v2.0.0"}},
			content: map[string]string{"runner 2.0.0": "new runner"},
		}
	}
	want := hexSum("new runner")

	out, changes, err := UpdateManifest(context.Background(), ArchARM64, []byte(archUpdateYAML), nil, newer())
	if err != nil {
		t.Fatal(err)
	}
	m, err := ParseManifest(out)
	if err != nil {
		t.Fatal(err)
	}
	if m.Tools[0].SHA256 != zeros || m.Tools[0].ARM64.SHA256 != want {
		t.Errorf("arm64 host: base = %s, arm64 = %s; want only the arm64 hash to change to %s", m.Tools[0].SHA256, m.Tools[0].ARM64.SHA256, want)
	}
	if len(changes[0].Stale) != 1 || changes[0].Stale[0] != ArchAMD64 {
		t.Errorf("Stale = %v, want [amd64]", changes[0].Stale)
	}

	out, changes, err = UpdateManifest(context.Background(), ArchAMD64, []byte(archUpdateYAML), nil, newer())
	if err != nil {
		t.Fatal(err)
	}
	if m, _ = ParseManifest(out); m.Tools[0].SHA256 != want || m.Tools[0].ARM64.SHA256 != ones {
		t.Errorf("amd64 host: base = %s, arm64 = %s; want only the base hash to change", m.Tools[0].SHA256, m.Tools[0].ARM64.SHA256)
	}
	if len(changes[0].Stale) != 1 || changes[0].Stale[0] != ArchARM64 {
		t.Errorf("Stale = %v, want [arm64]", changes[0].Stale)
	}
}

func TestUpdateManifestSkipsAToolWithoutABuildForTheHost(t *testing.T) {
	_, changes, err := UpdateManifest(context.Background(), ArchARM64, []byte(updateYAML), []string{"runner"}, &fakeUpdater{})
	if err != nil {
		t.Fatal(err)
	}
	if changes[0].Skipped == "" || !strings.Contains(changes[0].Skipped, "arm64") {
		t.Errorf("Skipped = %q, want a note about arm64", changes[0].Skipped)
	}
}

func TestDefaultManifestHasArm64Builds(t *testing.T) {
	m, err := ParseManifest(DefaultManifest())
	if err != nil {
		t.Fatal(err)
	}
	withArm64 := []string{"forgejo-runner", "git", "node", "curl", "yq", "jq"}
	for _, tl := range m.Tools {
		arm, err := tl.Resolve(ArchARM64)
		if !slices.Contains(withArm64, tl.Name) {
			continue // wget, unzip and zip have no arm64 build yet; see docs/tools.md
		}
		if err != nil {
			t.Errorf("%s: %v", tl.Name, err)
			continue
		}
		if arm.SHA256 == tl.SHA256 {
			t.Errorf("%s: the arm64 sha256 equals the amd64 one, so it was copied", tl.Name)
		}
	}
	if _, err := m.SelectFor(ArchARM64, []string{"base"}); err == nil {
		t.Error("expected the amd64-only tools to be reported on arm64")
	}
}
