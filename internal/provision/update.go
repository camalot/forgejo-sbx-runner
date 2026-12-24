package provision

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Updater finds and fetches newer versions of tools. *Acquirer implements it.
type Updater interface {
	Latest(ctx context.Context, t Tool) (Release, error)
	Fetch(ctx context.Context, t Tool, dst io.Writer) error
}

// Change is what UpdateManifest found for one tool.
type Change struct {
	Name       string
	OldVersion string
	NewVersion string // equals OldVersion when there is nothing to do
	OldSHA256  string
	NewSHA256  string
	Skipped    string   // why the tool was not checked, if it was not
	Stale      []string // other architectures whose sha256 is now out of date (their build was not fetched)
	Err        error    // why checking failed
}

// Updated reports whether the tool has a new version to apply.
func (c Change) Updated() bool {
	return c.Skipped == "" && c.Err == nil && c.NewVersion != c.OldVersion
}

// UpdateManifest looks up the newest version of every winget and xget tool in
// data (limited to names, if given), downloads each new one to compute its
// SHA-256, and returns the manifest with versions, tags and hashes rewritten.
// Only arch's build is downloaded, so only its hash is rewritten; a tool with a
// different hash for another architecture reports it in Change.Stale.
// Comments and layout are kept. Tools with a plain source are skipped, because
// there is nowhere to ask for a newer version. A tool that fails is reported in
// its Change and left as it was. If nothing changed, the returned bytes equal data.
func UpdateManifest(ctx context.Context, arch string, data []byte, names []string, u Updater) ([]byte, []Change, error) {
	if _, err := ParseManifest(data); err != nil {
		return nil, nil, err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, nil, fmt.Errorf("parse tools manifest: %w", err)
	}
	seq := toolsSequence(&doc)
	if seq == nil {
		return data, nil, nil
	}

	var changes []Change
	for _, node := range seq.Content {
		var t Tool
		if err := node.Decode(&t); err != nil {
			return nil, nil, fmt.Errorf("parse tools manifest: %w", err)
		}
		if len(names) > 0 && !slices.Contains(names, t.Name) {
			continue
		}
		r, err := t.Resolve(arch)
		if err != nil {
			changes = append(changes, Change{Name: t.Name, OldVersion: t.Version, NewVersion: t.Version, Skipped: err.Error()})
			continue
		}
		c := Change{Name: t.Name, OldVersion: t.Version, NewVersion: t.Version, OldSHA256: r.SHA256, NewSHA256: r.SHA256}
		if t.Winget == "" && t.XGet == "" {
			c.Skipped = "plain source: update the version and hash by hand"
			changes = append(changes, c)
			continue
		}

		rel, err := u.Latest(ctx, r)
		if err != nil {
			c.Err = err
			changes = append(changes, c)
			continue
		}
		if rel.Version == t.Version {
			changes = append(changes, c)
			continue
		}

		next := r
		next.Version = rel.Version
		if t.XGet != "" {
			next.Tag = rel.Tag
		}
		h := sha256.New()
		if err := u.Fetch(ctx, next, h); err != nil {
			c.Err = fmt.Errorf("fetch %s: %w", rel.Version, err)
			changes = append(changes, c)
			continue
		}
		c.NewVersion = rel.Version
		c.NewSHA256 = hex.EncodeToString(h.Sum(nil))
		changes = append(changes, c)

		setScalar(node, "version", next.Version, "")
		if t.XGet != "" {
			setScalar(node, "tag", next.Tag, "version")
		}
		if block := archBlock(node, arch); block != nil && t.ARM64 != nil && t.ARM64.SHA256 != "" {
			setScalar(block, "sha256", c.NewSHA256, "")
		} else {
			setScalar(node, "sha256", c.NewSHA256, "")
		}
		for _, other := range []string{ArchAMD64, ArchARM64} {
			if o, err := t.Resolve(other); other != arch && err == nil && o.SHA256 != c.OldSHA256 {
				changes[len(changes)-1].Stale = append(changes[len(changes)-1].Stale, other)
			}
		}
	}

	var applied bool
	for _, c := range changes {
		applied = applied || c.Updated()
	}
	if !applied {
		return data, changes, nil
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return nil, changes, fmt.Errorf("write tools manifest: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, changes, err
	}
	// The result must still be a valid manifest, or we would be writing
	// something the next run rejects.
	if _, err := ParseManifest(buf.Bytes()); err != nil {
		return nil, changes, fmt.Errorf("updated manifest is invalid (not written): %w", err)
	}
	return buf.Bytes(), changes, nil
}

// archBlock returns the mapping under the tool's "arm64" key when arch is
// arm64, or nil.
func archBlock(tool *yaml.Node, arch string) *yaml.Node {
	if arch != ArchARM64 {
		return nil
	}
	for i := 0; i+1 < len(tool.Content); i += 2 {
		if tool.Content[i].Value == ArchARM64 && tool.Content[i+1].Kind == yaml.MappingNode {
			return tool.Content[i+1]
		}
	}
	return nil
}

// toolsSequence returns the node holding the list under the top-level "tools" key.
func toolsSequence(doc *yaml.Node) *yaml.Node {
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil
	}
	root := doc.Content[0]
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == "tools" && root.Content[i+1].Kind == yaml.SequenceNode {
			return root.Content[i+1]
		}
	}
	return nil
}

// setScalar sets key in the mapping node to value as a string, keeping the
// entry's comments. A missing key is added after the key named after, or at the
// end. Setting the string tag makes the encoder quote values such as "26" that
// would otherwise read back as numbers.
func setScalar(mapping *yaml.Node, key, value, after string) {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			v := mapping.Content[i+1]
			v.Kind, v.Tag, v.Value, v.Style = yaml.ScalarNode, "!!str", value, 0
			return
		}
	}
	k := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}
	v := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
	at := len(mapping.Content)
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if after != "" && mapping.Content[i].Value == after {
			at = i + 2
		}
	}
	mapping.Content = slices.Insert(mapping.Content, at, k, v)
}

// DiffLine is one difference between a manifest and the shipped defaults.
type DiffLine struct {
	Name string
	Kind string // "new", "version" or "custom"
	Have string // your version
	Want string // the defaults' version
}

func (d DiffLine) String() string {
	switch d.Kind {
	case "new":
		return fmt.Sprintf("%s %s: in the defaults, not in your manifest", d.Name, d.Want)
	case "version":
		return fmt.Sprintf("%s: yours is %s, the defaults have %s", d.Name, d.Have, d.Want)
	default:
		return fmt.Sprintf("%s %s: only in your manifest", d.Name, d.Have)
	}
}

// DiffManifests compares have against the defaults in want, by tool name.
// Tools you added are reported as "custom" and are not a problem.
func DiffManifests(have, want Manifest) []DiffLine {
	var out []DiffLine
	for _, w := range want.Tools {
		i := slices.IndexFunc(have.Tools, func(t Tool) bool { return t.Name == w.Name })
		switch {
		case i < 0:
			out = append(out, DiffLine{Name: w.Name, Kind: "new", Want: w.Version})
		case have.Tools[i].Version != w.Version:
			out = append(out, DiffLine{Name: w.Name, Kind: "version", Have: have.Tools[i].Version, Want: w.Version})
		}
	}
	for _, h := range have.Tools {
		if !slices.ContainsFunc(want.Tools, func(t Tool) bool { return t.Name == h.Name }) {
			out = append(out, DiffLine{Name: h.Name, Kind: "custom", Have: h.Version})
		}
	}
	return out
}

// Describe renders a source for display: "winget Git.Git", "xget owner/repo" or the URL.
func (t Tool) Describe() string {
	switch {
	case t.Winget != "":
		return "winget " + t.Winget
	case t.XGet != "":
		return "xget " + t.XGet
	default:
		return strings.TrimSpace(t.Source)
	}
}
