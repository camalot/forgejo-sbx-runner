package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/camalot/forgejo-sbx-runner/internal/provision"
)

func newToolsCommand(a *app) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "tools",
		Short: "Manage the tools every sandbox gets (tools.yml and the tool cache)",
		Long: "Every sandbox boots a clean Windows image, so the tools jobs need are listed in tools.yml,\n" +
			"downloaded once on the host into the tool cache, and installed in each sandbox at boot.\n" +
			"See docs/tools.md.\n\n" +
			"  init     write the default tools.yml that ships with this release\n" +
			"  edit     open tools.yml in your editor and check it afterwards\n" +
			"  list     show the tools and whether they are cached\n" +
			"  sync     download and verify the tools into the cache\n" +
			"  update   look up newer versions of winget and xget tools and re-pin them\n" +
			"  diff     compare tools.yml with the defaults that ship with this release\n" +
			"  path     print where tools.yml (or the cache) lives",
	}
	cmd.AddCommand(
		newToolsInitCommand(a),
		newToolsPathCommand(a),
		newToolsEditCommand(a),
		newToolsListCommand(a),
		newToolsSyncCommand(a, "sync"),
		newToolsUpdateCommand(a),
		newToolsDiffCommand(a),
	)
	return cmd
}

// newProvisionToolsCommand is the old name of `tools sync`, kept so existing
// scripts and scheduled tasks keep working.
func newProvisionToolsCommand(a *app) *cobra.Command {
	cmd := newToolsSyncCommand(a, "provision-tools")
	cmd.Hidden = true
	return cmd
}

func newToolsSyncCommand(a *app, use string) *cobra.Command {
	var (
		profiles []string
		user     string
	)

	cmd := &cobra.Command{
		Use:   use,
		Short: "Download and verify the tools listed in tools.yml",
		Long: "Download every tool in the selected profiles of tools.yml into <data_dir>\\toolcache, checking\n" +
			"each file's SHA-256 against the manifest. Files already in the cache that match are not\n" +
			"downloaded again. The cache is shared read-only with each sandbox at C:\\sbx\\tools.\n\n" +
			"Tools with a winget or xget source are fetched by running those programs on this host.\n\n" +
			"Profiles default to tools.profiles from the configuration.\n\n" +
			"The cache is readable only by the account that runs this command (and SYSTEM). If " + appName + " will run as\n" +
			"a different account, pass --user so that account can read it; otherwise run this as that account.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg := a.cfg
			if err := a.grantServiceUser(user); err != nil {
				return err
			}
			if len(profiles) == 0 {
				profiles = cfg.Tools.Profiles
			}

			manifest, err := provision.LoadManifest(cfg.ToolsManifestPath())
			if err != nil {
				return manifestError(cfg.ToolsManifestPath(), err)
			}
			tools, err := manifest.SelectFor(provision.HostArch(), profiles)
			if err != nil {
				return manifestError(cfg.ToolsManifestPath(), err)
			}
			out := cmd.OutOrStdout()
			if len(tools) == 0 {
				_, _ = fmt.Fprintf(out, "No tools in profiles %v in %s.\n", profiles, cfg.ToolsManifestPath())
				return nil
			}

			cache := cfg.ToolCacheDir()
			if err := os.MkdirAll(cache, 0o750); err != nil {
				return fmt.Errorf("create tool cache: %w", err)
			}
			if err := provision.ProtectToolCache(cache, nil, a.serviceGrants...); err != nil {
				return err
			}

			results, err := provision.SyncTools(cmd.Context(), cache, tools, a.source().Fetch)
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
	cmd.Flags().StringVar(&user, "user", "", "the account "+appName+" runs as, as .\\name or DOMAIN\\name; it is given access to the tool cache and xget (recommended when not running this as that account)")
	return cmd
}

// manifestError points a missing manifest at `tools init`.
func manifestError(path string, err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w\nCreate it with `%s tools init`", err, appName)
	}
	return err
}

func newToolsInitCommand(a *app) *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Write the default tools.yml",
		Long: "Write the tools.yml that ships with this release to the manifest path (see `" + appName + " tools path`).\n" +
			"It refuses to overwrite an existing file unless --force is given; use `tools diff` to see how\n" +
			"your file differs from the defaults instead.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path := a.cfg.ToolsManifestPath()
			if err := writeDefaultManifest(path, force); err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(out, "Wrote %s.\n", path)
			_, _ = fmt.Fprintf(out, "Run `%s tools sync` to download the tools, or `%s tools edit` to change the list first.\n", appName, appName)
			return nil
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "overwrite an existing tools.yml")
	return cmd
}

func newToolsPathCommand(a *app) *cobra.Command {
	var cache bool
	cmd := &cobra.Command{
		Use:   "path",
		Short: "Print the location of tools.yml",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cache {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), a.cfg.ToolCacheDir())
			} else {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), a.cfg.ToolsManifestPath())
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&cache, "cache", false, "print the tool cache directory instead")
	return cmd
}

func newToolsEditCommand(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "edit",
		Short: "Open tools.yml in your editor, then check it",
		Long: "Open tools.yml in $VISUAL, $EDITOR or notepad, wait for it to close, then validate the file\n" +
			"and say what is wrong. A typo is reported here rather than at the next sandbox boot.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path := a.cfg.ToolsManifestPath()
			if _, err := os.Stat(path); err != nil {
				return manifestError(path, err)
			}
			edit := a.editor
			if edit == nil {
				edit = runEditor
			}
			if err := edit(cmd.Context(), path); err != nil {
				return fmt.Errorf("editor: %w", err)
			}
			m, err := provision.LoadManifest(path)
			if err != nil {
				return fmt.Errorf("%s is not valid: %w\nRun `%s tools edit` again to fix it", path, err, appName)
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s is valid (%d tools). Run `%s tools sync` to download any changes.\n", path, len(m.Tools), appName)
			return nil
		},
	}
}

// runEditor opens path in the user's editor and waits for it to exit.
func runEditor(ctx context.Context, path string) error {
	spec := firstNonEmpty(os.Getenv("VISUAL"), os.Getenv("EDITOR"), "notepad")
	// The variable may carry arguments, such as "code --wait".
	fields := strings.Fields(spec)
	cmd := exec.CommandContext(ctx, fields[0], append(fields[1:], path)...) //nolint:gosec // G204: the operator chose the editor through their own environment
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func newToolsListCommand(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List the tools and whether they are in the cache",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg := a.cfg
			m, err := provision.LoadManifest(cfg.ToolsManifestPath())
			if err != nil {
				return manifestError(cfg.ToolsManifestPath(), err)
			}
			selected := map[string]bool{}
			// A tool with no build for this host is listed (as not selectable) rather than an error.
			selectedTools, _ := m.SelectFor(provision.HostArch(), cfg.Tools.Profiles)
			for _, t := range selectedTools {
				selected[t.Name] = true
			}
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			_, _ = fmt.Fprintln(w, "NAME\tVERSION\tKIND\tSOURCE\tPROFILES\tCACHE\tSELECTED")
			for _, t := range m.Tools {
				cached := "missing"
				if fi, err := os.Stat(t.CachePath(cfg.ToolCacheDir())); err == nil && fi.Size() > 0 {
					cached = "cached"
				}
				_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", t.Name, t.Version, t.Kind, t.Describe(), strings.Join(t.Profiles, ","), cached, yesNo(selected[t.Name]))
			}
			return w.Flush()
		},
	}
}

func newToolsUpdateCommand(a *app) *cobra.Command {
	var (
		yes    bool
		dryRun bool
	)
	cmd := &cobra.Command{
		Use:   "update [tool...]",
		Short: "Look up newer versions of winget and xget tools and re-pin them",
		Long: "For each winget or xget tool (or just the named ones), find the newest version, download it\n" +
			"to compute its SHA-256, and show what would change. After you confirm, version, tag and sha256\n" +
			"in tools.yml are rewritten; comments and layout are kept. Tools with a plain URL source are\n" +
			"skipped. Nothing is added to the tool cache: run `" + appName + " tools sync` afterwards.\n\n" +
			"Only update from sources you trust: the new hash is whatever the source serves now.\n" +
			"Review the new versions before putting them on a production host.",
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, names []string) error {
			path := a.cfg.ToolsManifestPath()
			data, err := os.ReadFile(path) //nolint:gosec // G304: the manifest path comes from the operator's configuration
			if err != nil {
				return manifestError(path, err)
			}
			out := cmd.OutOrStdout()

			next, changes, err := provision.UpdateManifest(cmd.Context(), provision.HostArch(), data, names, a.source())
			if err != nil {
				return err
			}
			if len(names) > 0 {
				for _, n := range names {
					found := false
					for _, c := range changes {
						found = found || c.Name == n
					}
					if !found {
						return fmt.Errorf("no tool named %q in %s", n, path)
					}
				}
			}

			updates, failures := 0, 0
			for _, c := range changes {
				switch {
				case c.Err != nil:
					failures++
					_, _ = fmt.Fprintf(out, "%s: could not check: %v\n", c.Name, c.Err)
				case c.Skipped != "":
					_, _ = fmt.Fprintf(out, "%s: skipped (%s)\n", c.Name, c.Skipped)
				case c.Updated():
					updates++
					_, _ = fmt.Fprintf(out, "%s: %s -> %s\n    sha256 %s (%s)\n", c.Name, c.OldVersion, c.NewVersion, c.NewSHA256, provision.HostArch())
					if len(c.Stale) > 0 {
						_, _ = fmt.Fprintf(out, "    NOTE: the %s sha256 was not updated (only this host's build is downloaded); update it on a %s host or by hand\n", strings.Join(c.Stale, ", "), strings.Join(c.Stale, "/"))
					}
				default:
					_, _ = fmt.Fprintf(out, "%s: %s is the latest\n", c.Name, c.OldVersion)
				}
			}
			if updates == 0 {
				_, _ = fmt.Fprintln(out, "Nothing to update.")
			} else if dryRun {
				_, _ = fmt.Fprintf(out, "%d tool(s) would be updated (--dry-run).\n", updates)
			} else {
				if !yes {
					ok, err := confirm(cmd.InOrStdin(), out, fmt.Sprintf("Apply %d update(s) to %s?", updates, path))
					if err != nil {
						return err
					}
					if !ok {
						_, _ = fmt.Fprintln(out, "Not applied.")
						return nil
					}
				}
				if err := os.WriteFile(path, next, 0o600); err != nil { //nolint:gosec // G703: the manifest path comes from the operator's configuration
					return fmt.Errorf("write manifest: %w", err)
				}
				_, _ = fmt.Fprintf(out, "Updated %s. Run `%s tools sync` to download the new versions.\n", path, appName)
			}
			if failures > 0 {
				return fmt.Errorf("%d tool(s) could not be checked", failures)
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "apply without asking")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "show what would change without writing tools.yml")
	return cmd
}

// confirm asks a yes/no question, defaulting to no. Input that is not a
// terminal answers by its first line, so scripts must pass --yes.
func confirm(in io.Reader, out io.Writer, question string) (bool, error) {
	_, _ = fmt.Fprintf(out, "%s [y/N] ", question)
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && line == "" {
		return false, fmt.Errorf("no answer given; use --yes to apply without asking")
	}
	a := strings.ToLower(strings.TrimSpace(line))
	return a == "y" || a == "yes", nil
}

func newToolsDiffCommand(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "diff",
		Short: "Compare tools.yml with the defaults that ship with this release",
		Long: "List tools that the defaults have and your tools.yml lacks, tools whose version differs, and tools\n" +
			"only you have. Use it after upgrading sbx-runner to see what the new release suggests.\n" +
			"It exits 0 either way; it never changes your file.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path := a.cfg.ToolsManifestPath()
			have, err := provision.LoadManifest(path)
			if err != nil {
				return manifestError(path, err)
			}
			want, err := provision.ParseManifest(provision.DefaultManifest())
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			lines := provision.DiffManifests(have, want)
			for _, l := range lines {
				_, _ = fmt.Fprintln(out, l)
			}
			if len(lines) == 0 {
				_, _ = fmt.Fprintln(out, "tools.yml matches the defaults.")
			}
			return nil
		},
	}
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}
