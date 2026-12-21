package config

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/spf13/viper"
)

func decodeRendered(t *testing.T, cfg Config) Config {
	t.Helper()
	v := viper.New()
	v.SetConfigType("yaml")
	if err := v.ReadConfig(strings.NewReader(string(cfg.Render()))); err != nil {
		t.Fatalf("ReadConfig: %v\n%s", err, cfg.Render())
	}
	got, err := Decode(v)
	if err != nil {
		t.Fatalf("Decode: %v\n%s", err, cfg.Render())
	}
	return got
}

func TestRenderRoundTripsDefaults(t *testing.T) {
	want := Defaults()
	if got := decodeRendered(t, want); !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip = %+v, want %+v", got, want)
	}
}

func TestRenderRoundTripsCustomValues(t *testing.T) {
	want := Config{
		DataDir: `D:\Run Data\it's here`,
		Forgejo: ForgejoConfig{
			Instance: "https://git.example.com:3000/forgejo",
			Name:     "win host: 01",
			Labels:   []string{"windows-latest", "yes", "123", "dot net", "a#b"},
			Scope:    ScopeRepo,
			Owner:    "acme",
			Repo:     "widgets",
		},
		Sandbox: SandboxConfig{MemoryInMB: 8192, Network: "restricted", AllowHosts: []string{"packages.internal.example", "10.20.0.0/24"}},
		Tools:   ToolsConfig{Manifest: `D:\tools\tools.yml`, Profiles: []string{"base", "dotnet"}},
		Log:     LogConfig{File: `D:\Run Data\logs\sbx.log`, MaxSizeMB: 25, MaxFiles: 3},
		Health:  HealthConfig{Listen: "127.0.0.1:8099"},
		Timeouts: TimeoutConfig{
			Boot:    90 * time.Second,
			MaxIdle: 15 * time.Minute,
			Job:     90*time.Minute + 30*time.Second,
		},
	}
	if got := decodeRendered(t, want); !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip = %+v, want %+v", got, want)
	}
}

func TestRenderOmitsUnsetOptionalValues(t *testing.T) {
	out := string(Defaults().Render())
	for _, want := range []string{"# instance: https://forgejo.example/", "  scope: instance\n", "# memory_in_mb: 8192", "- base", "boot: 2m\n", "max_idle: 30m\n", "job: 3h\n", "# file: C:", "max_size_mb: 10\n", "max_files: 5\n", "# listen: 127.0.0.1:8099"} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered config missing %q:\n%s", want, out)
		}
	}
}

func TestYAMLStringQuotesWhenNeeded(t *testing.T) {
	tests := map[string]string{
		"windows-latest":      "windows-latest",
		`C:\ProgramData\sbx`:  `C:\ProgramData\sbx`,
		"https://x.example/a": "https://x.example/a",
		"true":                "'true'",
		"No":                  "'No'",
		"123":                 "'123'",
		"a b":                 "'a b'",
		"it's":                "'it''s'",
		"":                    "''",
		"a\nb":                `"a\nb"`,
	}
	for in, want := range tests {
		if got := yamlString(in); got != want {
			t.Errorf("yamlString(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestFormatDuration(t *testing.T) {
	tests := map[time.Duration]string{
		120 * time.Second:           "2m",
		30 * time.Minute:            "30m",
		3 * time.Hour:               "3h",
		90 * time.Second:            "1m30s",
		time.Hour + 30*time.Minute:  "1h30m",
		45 * time.Second:            "45s",
		2*time.Hour + 5*time.Second: "2h0m5s",
	}
	for in, want := range tests {
		if got := formatDuration(in); got != want {
			t.Errorf("formatDuration(%s) = %q, want %q", in, got, want)
		}
	}
}
