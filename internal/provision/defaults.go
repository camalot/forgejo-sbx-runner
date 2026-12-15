package provision

import _ "embed"

//go:embed defaults/tools.yml
var defaultManifest []byte

// DefaultManifest returns the tools.yml that ships with this release: the
// minimum set a sandbox needs to run the runner and typical workflows. It is
// what `sbx-runner tools init` writes. The returned slice is a copy.
func DefaultManifest() []byte { return append([]byte(nil), defaultManifest...) }
