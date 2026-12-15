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
}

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
		if err := t.validateSource(); err != nil {
			return fmt.Errorf("%s: %w", who, err)
		}
		if !sha256Re.MatchString(t.SHA256) {
			return fmt.Errorf("%s: sha256 must be 64 hex digits", who)
		}
		switch t.Kind {
		case KindCopy, KindZip, KindMSI:
		case KindEXE, KindScript:
			if strings.TrimSpace(t.Install) == "" {
				return fmt.Errorf("%s: kind %s needs install", who, t.Kind)
			}
		default:
			return fmt.Errorf("%s: kind must be copy, zip, msi, exe or script", who)
		}
		file := t.CacheFile()
		if !safeName.MatchString(file) {
			return fmt.Errorf("%s: cached file name %q is not usable; set file", who, file)
		}
		for _, p := range t.PathAdd {
			if strings.TrimSpace(p) == "" {
				return fmt.Errorf("%s: path_add has an empty entry", who)
			}
			if !windowsRooted(p) && hasDotDot(p) {
				return fmt.Errorf("%s: path_add %q must not climb out of the tool directory", who, p)
			}
		}
		for _, p := range t.Profiles {
			if strings.TrimSpace(p) == "" {
				return fmt.Errorf("%s: profiles has an empty entry", who)
			}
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

// Select returns the tools belonging to any of profiles, in manifest order.
func (m Manifest) Select(profiles []string) []Tool {
	var out []Tool
	for _, t := range m.Tools {
		for _, p := range t.Profiles {
			if slices.Contains(profiles, p) {
				out = append(out, t)
				break
			}
		}
	}
	return out
}

// windowsRooted reports whether p is absolute on Windows, whatever OS this runs on.
func windowsRooted(p string) bool {
	return strings.HasPrefix(p, `\`) || strings.HasPrefix(p, "/") || (len(p) >= 2 && p[1] == ':')
}

func hasDotDot(p string) bool {
	return slices.Contains(strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }), "..")
}
