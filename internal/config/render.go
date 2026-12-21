package config

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Render returns c as a commented sbx-runner.yml document. The output loads
// back through Decode to an equivalent Config. Render does not validate c;
// call Validate first.
func (c Config) Render() []byte {
	var b strings.Builder

	b.WriteString("# sbx-runner configuration. See docs/configuration.md for details.\n")
	fmt.Fprintf(&b, "data_dir: %s\n", yamlString(c.DataDir))

	b.WriteString("\nforgejo:\n")
	b.WriteString("  # Base URL of the Forgejo instance. Required to run the supervisor.\n")
	if c.Forgejo.Instance == "" {
		b.WriteString("  # instance: https://forgejo.example/\n")
	} else {
		fmt.Fprintf(&b, "  instance: %s\n", yamlString(c.Forgejo.Instance))
	}
	fmt.Fprintf(&b, "  name: %s\n", yamlString(c.Forgejo.Name))
	b.WriteString("  labels:\n")
	for _, label := range c.Forgejo.Labels {
		fmt.Fprintf(&b, "    - %s\n", yamlString(label))
	}
	b.WriteString("  # Where ephemeral runners are created: instance (admin token), org (needs owner)\n")
	b.WriteString("  # or repo (needs owner and repo). The API token is stored by `sbx-runner register`.\n")
	if c.Forgejo.Scope == "" {
		b.WriteString("  # scope: repo\n")
	} else {
		fmt.Fprintf(&b, "  scope: %s\n", yamlString(c.Forgejo.Scope))
	}
	if c.Forgejo.Owner != "" {
		fmt.Fprintf(&b, "  owner: %s\n", yamlString(c.Forgejo.Owner))
	}
	if c.Forgejo.Repo != "" {
		fmt.Fprintf(&b, "  repo: %s\n", yamlString(c.Forgejo.Repo))
	}

	b.WriteString("\nsandbox:\n")
	b.WriteString("  # Windows Sandbox defaults to its platform memory allocation when omitted.\n")
	if c.Sandbox.MemoryInMB == 0 {
		b.WriteString("  # memory_in_mb: 8192\n")
	} else {
		fmt.Fprintf(&b, "  memory_in_mb: %d\n", c.Sandbox.MemoryInMB)
	}
	fmt.Fprintf(&b, "  network: %s # nat or restricted\n", yamlString(c.Sandbox.Network))
	b.WriteString("  # With network: restricted the guest can reach the public internet and the Forgejo instance,\n")
	b.WriteString("  # but not private addresses. List anything else it needs on a private network.\n")
	if len(c.Sandbox.AllowHosts) == 0 {
		b.WriteString("  # allow_hosts:\n  #   - packages.internal.example\n  #   - 10.20.0.0/24\n")
	} else {
		b.WriteString("  allow_hosts:\n")
		for _, h := range c.Sandbox.AllowHosts {
			fmt.Fprintf(&b, "    - %s\n", yamlString(h))
		}
	}

	b.WriteString("\ntimeouts:\n")
	fmt.Fprintf(&b, "  boot: %s\n", formatDuration(c.Timeouts.Boot))
	fmt.Fprintf(&b, "  max_idle: %s\n", formatDuration(c.Timeouts.MaxIdle))
	fmt.Fprintf(&b, "  job: %s\n", formatDuration(c.Timeouts.Job))

	b.WriteString("\ntools:\n")
	b.WriteString("  # Defaults to <data_dir>\\tools.yml when omitted.\n")
	if c.Tools.Manifest == "" {
		b.WriteString("  # manifest: C:\\ProgramData\\sbx-runner\\tools.yml\n")
	} else {
		fmt.Fprintf(&b, "  manifest: %s\n", yamlString(c.Tools.Manifest))
	}
	b.WriteString("  profiles:\n")
	for _, p := range c.Tools.Profiles {
		fmt.Fprintf(&b, "    - %s\n", yamlString(p))
	}

	b.WriteString("\nlog:\n")
	b.WriteString("  # Also write the log to this file, rotated. `schedule register` and `service register`\n")
	b.WriteString("  # pass --log-file <data_dir>\\logs\\sbx-runner.log, because a task or service has no console.\n")
	if c.Log.File == "" {
		b.WriteString("  # file: C:\\ProgramData\\sbx-runner\\logs\\sbx-runner.log\n")
	} else {
		fmt.Fprintf(&b, "  file: %s\n", yamlString(c.Log.File))
	}
	fmt.Fprintf(&b, "  max_size_mb: %d\n", c.Log.MaxSizeMB)
	fmt.Fprintf(&b, "  max_files: %d\n", c.Log.MaxFiles)

	b.WriteString("\nhealth:\n")
	b.WriteString("  # Serve GET /healthz on a loopback address while `run` is active. Off when omitted.\n")
	if c.Health.Listen == "" {
		b.WriteString("  # listen: 127.0.0.1:8099\n")
	} else {
		fmt.Fprintf(&b, "  listen: %s\n", yamlString(c.Health.Listen))
	}

	b.WriteString("\nmetrics:\n")
	b.WriteString("  # Serve Prometheus metrics (GET /metrics) on a loopback address while `run` is active. Off when omitted.\n")
	if c.Metrics.Listen == "" {
		b.WriteString("  # listen: 127.0.0.1:9099\n")
	} else {
		fmt.Fprintf(&b, "  listen: %s\n", yamlString(c.Metrics.Listen))
	}

	return []byte(b.String())
}

// formatDuration renders d the way a person would write it ("2m", not "2m0s").
func formatDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// plainScalar matches strings that are safe as unquoted YAML scalars. It must
// start with a letter or path separator so numbers, flow indicators and
// anchors are always quoted.
var plainScalar = regexp.MustCompile(`^[A-Za-z/\\][A-Za-z0-9_./:\\@+-]*$`)

// yamlReserved are words YAML 1.1 parsers read as booleans or null.
var yamlReserved = map[string]bool{
	"y": true, "n": true, "yes": true, "no": true, "on": true, "off": true,
	"true": true, "false": true, "null": true,
}

// yamlString renders s as a YAML scalar, quoting only when needed.
func yamlString(s string) string {
	if plainScalar.MatchString(s) && !yamlReserved[strings.ToLower(s)] {
		return s
	}
	if strings.IndexFunc(s, unicode.IsControl) >= 0 {
		return strconv.Quote(s) // single-quoted YAML would fold newlines
	}
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}
