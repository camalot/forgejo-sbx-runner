package provision

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Kinds of tool, which decide how bootstrap installs them in the guest.
const (
	KindCopy   = "copy"   // copy the file into C:\tools\<name> (a portable single binary)
	KindZip    = "zip"    // extract the archive into C:\tools\<name>
	KindMSI    = "msi"    // msiexec /i; install holds extra arguments (default /qn /norestart)
	KindEXE    = "exe"    // run the installer; install holds its arguments
	KindScript = "script" // run the install PowerShell snippet; $ToolFile and $ToolDir are set
)

const defaultProfile = "base"

// Architectures a tool can be built for. They are runtime.GOARCH values, and
// the sandbox guest has the same architecture as the host.
const (
	ArchAMD64 = "amd64"
	ArchARM64 = "arm64"
)

// HostArch is the architecture of this host, and so of its sandboxes.
func HostArch() string { return runtime.GOARCH }

// Tool is one entry of tools.yml.
type Tool struct {
	Name     string   `yaml:"name"`
	Version  string   `yaml:"version"`
	Source   string   `yaml:"source"` // https URL, file: URL or local path
	Winget   string   `yaml:"winget"` // winget package id; fetched on the host with `winget download`
	XGet     string   `yaml:"xget"`   // owner/repo; fetched on the host with xget from GitHub releases
	Tag      string   `yaml:"tag"`    // xget release tag; default: version
	SHA256   string   `yaml:"sha256"`
	Kind     string   `yaml:"kind"`
	File     string   `yaml:"file"`     // cached file name; default: base name of source
	Install  string   `yaml:"install"`  // see the Kind constants
	PathAdd  []string `yaml:"path_add"` // directories for PATH; relative ones are under C:\tools\<name>
	Profiles []string `yaml:"profiles"` // default: [base]

	// Arch lists the architectures the values above serve; default [amd64].
	// List both (for a tool that runs unchanged under emulation, or a script)
	// to use them on arm64 as well.
	Arch []string `yaml:"arch"`
	// ARM64 replaces the values above on arm64 hosts. Only the fields that
	// differ per architecture can be set.
	ARM64 *ArchOverride `yaml:"arm64"`

	arch string // set by Resolve: the architecture this value was resolved for
}

// ArchOverride is the part of a Tool that can differ per architecture. Empty
// fields keep the tool's own value.
type ArchOverride struct {
	Source  string   `yaml:"source"`
	SHA256  string   `yaml:"sha256"`
	File    string   `yaml:"file"`
	Install string   `yaml:"install"`
	PathAdd []string `yaml:"path_add"`
}

// Resolve returns the tool as it applies to arch: the arm64 block merged over
// the base values on arm64, the base values on an architecture the tool lists
// in arch. It fails when the tool has no build for arch.
func (t Tool) Resolve(arch string) (Tool, error) {
	r := t
	r.arch, r.ARM64 = arch, nil
	if o := t.ARM64; o != nil && arch == ArchARM64 {
		if o.Source != "" {
			r.Source = o.Source
		}
		if o.SHA256 != "" {
			r.SHA256 = o.SHA256
		}
		if o.File != "" {
			r.File = o.File
		}
		if o.Install != "" {
			r.Install = o.Install
		}
		if o.PathAdd != nil {
			r.PathAdd = o.PathAdd
		}
		return r, nil
	}
	if slices.Contains(t.servedArchs(), arch) {
		return r, nil
	}
	return Tool{}, fmt.Errorf("tool %s has no %s build: add an %s: block (or list %s under arch:) in tools.yml, or remove it from the selected profiles", t.Name, arch, arch, arch)
}

// servedArchs is the architectures the tool's base values apply to.
func (t Tool) servedArchs() []string {
	if len(t.Arch) == 0 {
		return []string{ArchAMD64}
	}
	return t.Arch
}

// ResolvedArch is the architecture a tool was resolved for, or "" for one
// that came straight from a manifest.
func (t Tool) ResolvedArch() string { return t.arch }

// Manifest is the parsed tools.yml.
type Manifest struct {
	Tools []Tool `yaml:"tools"`
}

var (
	safeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	sha256Re = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	// Ids and repositories reach a program's command line, so they must not
	// start with '-' (an option) and may not contain separators or spaces.
	wingetIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	repoRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

// LoadManifest reads and validates tools.yml. Unknown keys are errors, so a
// typo such as "sha25" cannot silently disable hash checking.
func LoadManifest(file string) (Manifest, error) {
	data, err := os.ReadFile(file) //nolint:gosec // G304: the manifest path comes from the operator's configuration
	if err != nil {
		return Manifest{}, fmt.Errorf("read tools manifest: %w", err)
	}
	return ParseManifest(data)
}

// ParseManifest parses and validates tools.yml content.
func ParseManifest(data []byte) (Manifest, error) {
	var m Manifest
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&m); err != nil && !errors.Is(err, io.EOF) {
		return Manifest{}, fmt.Errorf("parse tools manifest: %w", err)
	}
	for i := range m.Tools {
		if len(m.Tools[i].Profiles) == 0 {
			m.Tools[i].Profiles = []string{defaultProfile}
		}
	}
	if err := m.Validate(); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

// Validate checks every entry.
func (m Manifest) Validate() error {
	seen := map[string]bool{}
	for i, t := range m.Tools {
		who := fmt.Sprintf("tools[%d]", i)
		if t.Name != "" {
			who = fmt.Sprintf("tool %q", t.Name)
		}
		if !safeName.MatchString(t.Name) {
			return fmt.Errorf("%s: name must be letters, digits, '.', '_' or '-'", who)
		}
		if seen[t.Name] {
			return fmt.Errorf("%s: duplicate name", who)
		}
		seen[t.Name] = true
		if !safeName.MatchString(t.Version) {
			return fmt.Errorf("%s: version must be letters, digits, '.', '_' or '-'", who)
		}
		for _, a := range t.Arch {
			if a != ArchAMD64 && a != ArchARM64 {
				return fmt.Errorf("%s: arch %q must be amd64 or arm64", who, a)
			}
		}
		// Every architecture the tool serves must be a complete, valid tool.
		variants := 0
		for _, arch := range []string{ArchAMD64, ArchARM64} {
			r, err := t.Resolve(arch)
			if err != nil {
				continue
			}
			variants++
			if err := r.validateArch(); err != nil {
				return fmt.Errorf("%s (%s): %w", who, arch, err)
			}
		}
		if variants == 0 {
			return fmt.Errorf("%s: arch lists no supported architecture", who)
		}
		if err := t.validateCommon(); err != nil {
			return fmt.Errorf("%s: %w", who, err)
		}
	}
	return nil
}

// validateCommon checks what does not depend on the architecture.
func (t Tool) validateCommon() error {
	for _, p := range t.Profiles {
		if strings.TrimSpace(p) == "" {
			return errors.New("profiles has an empty entry")
		}
	}
	return nil
}

// validateArch checks one architecture's resolved values.
func (t Tool) validateArch() error {
	if err := t.validateSource(); err != nil {
		return err
	}
	if !sha256Re.MatchString(t.SHA256) {
		return errors.New("sha256 must be 64 hex digits")
	}
	switch t.Kind {
	case KindCopy, KindZip, KindMSI:
	case KindEXE, KindScript:
		if strings.TrimSpace(t.Install) == "" {
			return fmt.Errorf("kind %s needs install", t.Kind)
		}
	default:
		return errors.New("kind must be copy, zip, msi, exe or script")
	}
	if file := t.CacheFile(); !safeName.MatchString(file) {
		return fmt.Errorf("cached file name %q is not usable; set file", file)
	}
	for _, p := range t.PathAdd {
		if strings.TrimSpace(p) == "" {
			return errors.New("path_add has an empty entry")
		}
		if !windowsRooted(p) && hasDotDot(p) {
			return fmt.Errorf("path_add %q must not climb out of the tool directory", p)
		}
	}
	return nil
}

// validateSource checks that exactly one of source, winget and xget is set,
// and that the value is safe to hand to a program as an argument.
func (t Tool) validateSource() error {
	n := 0
	for _, v := range []string{t.Source, t.Winget, t.XGet} {
		if strings.TrimSpace(v) != "" {
			n++
		}
	}
	switch {
	case n == 0:
		return errors.New("one of source, winget or xget is required")
	case n > 1:
		return errors.New("use only one of source, winget and xget")
	}
	if t.Winget == "" && t.XGet == "" {
		if t.Tag != "" {
			return errors.New("tag only applies to xget")
		}
		return nil
	}
	if t.File == "" {
		return errors.New("file is required with winget or xget, because the downloaded file's name is not known in advance")
	}
	if t.Winget != "" && !wingetIDRe.MatchString(t.Winget) {
		return fmt.Errorf("winget id %q must be letters, digits, '.', '_' or '-'", t.Winget)
	}
	if t.XGet != "" && !repoRe.MatchString(t.XGet) {
		return fmt.Errorf("xget %q must be owner/repo", t.XGet)
	}
	if t.Tag != "" && (!safeName.MatchString(t.Tag) || t.Winget != "") {
		return fmt.Errorf("tag %q must be letters, digits, '.', '_' or '-', and only applies to xget", t.Tag)
	}
	return nil
}

// ReleaseTag is the xget release tag to download: tag, or version when unset.
func (t Tool) ReleaseTag() string {
	if t.Tag != "" {
		return t.Tag
	}
	return t.Version
}

// CacheFile is the file name under which the download is cached.
func (t Tool) CacheFile() string {
	if t.File != "" {
		return t.File
	}
	if u, err := url.Parse(t.Source); err == nil && u.Scheme != "" && len(u.Scheme) > 1 && u.Path != "" {
		return path.Base(u.Path) // http(s) and file: URLs; a one-letter scheme is a drive letter
	}
	return filepath.Base(strings.ReplaceAll(t.Source, `\`, "/"))
}

// CachePath is the file's location below the tool cache directory.
func (t Tool) CachePath(cacheDir string) string {
	return filepath.Join(cacheDir, t.Name, t.Version, t.CacheFile())
}

// SelectFor returns the tools belonging to any of profiles, in manifest order,
// resolved for arch. It fails if a selected tool has no build for arch, naming
// every such tool; tools in other profiles are not checked.
func (m Manifest) SelectFor(arch string, profiles []string) ([]Tool, error) {
	var out []Tool
	var errs []error
	for _, t := range m.Tools {
		if !slices.ContainsFunc(t.Profiles, func(p string) bool { return slices.Contains(profiles, p) }) {
			continue
		}
		r, err := t.Resolve(arch)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		out = append(out, r)
	}
	return out, errors.Join(errs...)
}

// windowsRooted reports whether p is absolute on Windows, whatever OS this runs on.
func windowsRooted(p string) bool {
	return strings.HasPrefix(p, `\`) || strings.HasPrefix(p, "/") || (len(p) >= 2 && p[1] == ':')
}

func hasDotDot(p string) bool {
	return slices.Contains(strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }), "..")
}
