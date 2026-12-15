package cli

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/camalot/forgejo-sbx-runner/internal/provision"
)

func newProvisionToolsCommand(a *app) *cobra.Command {
	var profiles []string

	cmd := &cobra.Command{
		Use:   "provision-tools",
		Short: "Download and verify the tools listed in tools.yml",
		Long: "Download every tool in the selected profiles of tools.yml into <data_dir>\\toolcache, checking\n" +
			"each file's SHA-256 against the manifest. Files already in the cache that match are not\n" +
			"downloaded again. The cache is shared read-only with each sandbox at C:\\sbx\\tools.\n\n" +
			"Profiles default to tools.profiles from the configuration.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg := a.cfg
			if len(profiles) == 0 {
				profiles = cfg.Tools.Profiles
			}

			manifest, err := provision.LoadManifest(cfg.ToolsManifestPath())
			if err != nil {
				return err
			}
			tools := manifest.Select(profiles)
			out := cmd.OutOrStdout()
			if len(tools) == 0 {
				_, _ = fmt.Fprintf(out, "No tools in profiles %v in %s.\n", profiles, cfg.ToolsManifestPath())
				return nil
			}

			cache := cfg.ToolCacheDir()
			if err := os.MkdirAll(cache, 0o750); err != nil {
				return fmt.Errorf("create tool cache: %w", err)
			}
			if err := provision.ProtectToolCache(cache, nil); err != nil {
				return err
			}

			results, err := provision.SyncTools(cmd.Context(), cache, tools, nil)
			for _, r := range results {
				state := "up to date"
				if r.Downloaded {
					state = "downloaded"
				}
				_, _ = fmt.Fprintf(out, "%s %s: %s\n", r.Tool.Name, r.Tool.Version, state)
			}
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(out, "Tool cache ready: %s\n", cache)
			return nil
		},
	}
	cmd.Flags().StringSliceVar(&profiles, "profile", nil, "manifest profile to sync (repeatable); default: tools.profiles")
	return cmd
}
