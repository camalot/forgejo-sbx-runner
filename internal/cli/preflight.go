package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/camalot/forgejo-sbx-runner/internal/config"
	"github.com/camalot/forgejo-sbx-runner/internal/credential"
	"github.com/camalot/forgejo-sbx-runner/internal/forgejo"
	"github.com/camalot/forgejo-sbx-runner/internal/provision"
)

// checkConfigPresent fails when there is no configuration to run from: no
// config file was found and nothing set the Forgejo instance (flag or
// environment). `run` cannot guess a Forgejo, so the operator creates a file.
func checkConfigPresent(a *app) error {
	if a.configFile != "" || a.cfg.Forgejo.Instance != "" {
		return nil
	}
	return fmt.Errorf("no configuration found (looked for ./%[1]s.yml, ~/.config/forgejo/%[1]s.yml and ~/.config/%[1]s/%[1]s.yml)\n"+
		"Create one with `%[1]s config init --forgejo.instance https://your-forgejo.example`, then run `%[1]s register`", appName)
}

// loadToken returns the stored API token, or an error that says to run register.
func loadToken(cfg config.Config) (string, error) {
	secret, err := credential.NewStore(cfg.CredentialDir()).Load(credential.ForgejoToken)
	if errors.Is(err, credential.ErrNotFound) {
		return "", err // already says to run `register`
	}
	if err != nil {
		return "", fmt.Errorf("%w\nRun `%s register` again to store a new token", err, appName)
	}
	return string(secret), nil
}

// ensureToolsManifest makes sure a tools manifest exists. A missing manifest at
// the default location (<data_dir>\tools.yml) is created from the defaults
// built into this release; one named by tools.manifest is the operator's
// choice, so a missing file there is an error.
func ensureToolsManifest(cfg config.Config, log *slog.Logger) error {
	path := cfg.ToolsManifestPath()
	_, err := os.Stat(path)
	if err == nil {
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("check tools manifest: %w", err)
	}
	if cfg.Tools.Manifest != "" {
		return fmt.Errorf("tools.manifest %s does not exist: create it with `%s tools init` or fix the path", path, appName)
	}
	if err := writeDefaultManifest(path, false); err != nil {
		return err
	}
	log.Info("no tools manifest found; wrote the defaults", "path", path,
		"next", "edit it with `"+appName+" tools edit`; tools are downloaded to the cache with `"+appName+" tools sync`")
	return nil
}

// writeDefaultManifest writes the manifest that ships with this release to path,
// creating its directory. Without force it refuses to overwrite a file.
func writeDefaultManifest(path string, force bool) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return fmt.Errorf("create manifest directory: %w", err)
	}
	flags := os.O_WRONLY | os.O_CREATE | os.O_EXCL
	if force {
		flags = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	}
	f, err := os.OpenFile(path, flags, 0o600) //nolint:gosec // G304: the manifest path comes from the operator's configuration
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("%s already exists; use --force to overwrite it, or `%s tools diff` to compare", path, appName)
	}
	if err != nil {
		return fmt.Errorf("write manifest: %w", err)
	}
	_, werr := f.Write(provision.DefaultManifest())
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return fmt.Errorf("write manifest: %w", werr)
	}
	return nil
}

// explainTokenError turns a rejected token into an instruction.
func explainTokenError(err error) error {
	var he *forgejo.HTTPError
	if errors.As(err, &he) && (he.Status == 401 || he.Status == 403) {
		return fmt.Errorf("the stored API token was rejected by Forgejo (HTTP %d): run `%s register` with a token that can manage runners: %w", he.Status, appName, err)
	}
	return err
}

// ensureToolCache makes sure every tool in the selected profiles is in the tool
// cache, downloading what is missing or does not match its pinned hash. A cache
// that is already complete costs only the hash check. A tool that cannot be
// fetched stops `run`: booting sandboxes that cannot install their tools would
// only fail every cycle.
func ensureToolCache(ctx context.Context, a *app, log *slog.Logger) error {
	cfg := a.cfg
	manifest, err := provision.LoadManifest(cfg.ToolsManifestPath())
	if err != nil {
		return manifestError(cfg.ToolsManifestPath(), err)
	}
	tools, err := manifest.SelectFor(provision.HostArch(), cfg.Tools.Profiles)
	if err != nil {
		return manifestError(cfg.ToolsManifestPath(), err)
	}
	if len(tools) == 0 {
		return fmt.Errorf("no tools in profiles %v in %s", cfg.Tools.Profiles, cfg.ToolsManifestPath())
	}
	cache := cfg.ToolCacheDir()
	if err := os.MkdirAll(cache, 0o750); err != nil {
		return fmt.Errorf("create tool cache: %w", err)
	}
	if err := provision.ProtectToolCache(cache, nil); err != nil {
		return err
	}

	source := a.source()
	fetch := func(ctx context.Context, t provision.Tool, dst io.Writer) error {
		log.Info("downloading tool", "tool", t.Name, "version", t.Version, "from", t.Describe())
		return source.Fetch(ctx, t, dst)
	}
	results, err := provision.SyncTools(ctx, cache, tools, fetch)
	if err != nil {
		return fmt.Errorf("prepare the tool cache (retry with `%s tools sync`): %w", appName, err)
	}
	downloaded := 0
	for _, r := range results {
		if r.Downloaded {
			downloaded++
		}
	}
	log.Info("tool cache ready", "tools", len(results), "downloaded", downloaded, "dir", cache)
	return nil
}
