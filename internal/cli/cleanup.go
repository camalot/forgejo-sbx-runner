package cli

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/camalot/forgejo-sbx-runner/internal/config"
	"github.com/camalot/forgejo-sbx-runner/internal/supervisor"
)

func newCleanupCommand(a *app) *cobra.Command {
	var dryRun, skipForgejo bool

	cmd := &cobra.Command{
		Use:   "cleanup",
		Short: "Stop leftover sandboxes, delete leftover run directories and orphaned Forgejo runners",
		Long: "Stop every running Windows Sandbox and delete the per-job run directories under\n" +
			"<data_dir>\\runs, which can hold single-use runner tokens. Use it after a crash or to free a\n" +
			"host for manual use. Windows Sandbox allows one instance, so any running sandbox is treated\n" +
			"as a leftover, including one started by hand.\n\n" +
			"It also deletes the ephemeral runners a crash left in Forgejo: those at the configured scope that are\n" +
			"named forgejo.name and were created by " + appName + ". That needs the stored API token, so run it as\n" +
			"the account that ran `register`; without a token, or with --skip-forgejo, only the host is cleaned.\n" +
			"Give every host its own forgejo.name, or one host's cleanup removes another's runner.\n\n" +
			"Do not run it while `" + appName + " run` is active: it would kill the sandbox that is running a job.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg := a.cfg
			if err := cfg.Validate(); err != nil {
				return err
			}
			res, err := supervisor.Cleanup(cmd.Context(), a.newDriver(cfg), cfg.RunsDir(), dryRun)
			out := cmd.OutOrStdout()
			nothing := res.Empty()

			verb := "Removed"
			if dryRun {
				verb = "Would remove"
			}
			for _, id := range res.Sandboxes {
				_, _ = fmt.Fprintf(out, "%s sandbox %s\n", verb, id)
			}
			for _, d := range res.RunDirs {
				_, _ = fmt.Fprintf(out, "%s run directory %s\n", verb, d)
			}
			if err != nil {
				return err
			}
			if !skipForgejo {
				n, err := cleanupForgejoRunners(cmd.Context(), cfg, dryRun, out)
				if err != nil {
					return err
				}
				nothing = nothing && n == 0
			}
			if nothing {
				_, _ = fmt.Fprintln(out, "Nothing to clean up.")
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "list what would be removed without removing it")
	cmd.Flags().BoolVar(&skipForgejo, "skip-forgejo", false, "do not look for orphaned runners in Forgejo")
	return cmd
}

// cleanupForgejoRunners removes (or with dryRun lists) the orphaned runners at
// the configured scope. A host with no token or no Forgejo configured is not an
// error: it says so and returns 0. It returns how many runners it found.
func cleanupForgejoRunners(ctx context.Context, cfg config.Config, dryRun bool, out io.Writer) (int, error) {
	if cfg.Forgejo.Instance == "" {
		_, _ = fmt.Fprintln(out, "Forgejo runners not checked: forgejo.instance is not set.")
		return 0, nil
	}
	if err := cfg.ValidateForRun(); err != nil {
		_, _ = fmt.Fprintf(out, "Forgejo runners not checked: %v\n", err)
		return 0, nil
	}
	token, err := loadToken(cfg)
	if err != nil {
		first, _, _ := strings.Cut(err.Error(), "\n")
		_, _ = fmt.Fprintf(out, "Forgejo runners not checked: %s (run as the account that ran `%s register`, or pass --skip-forgejo)\n", first, appName)
		return 0, nil
	}
	client, err := newForgejoClient(cfg, token)
	if err != nil {
		return 0, err
	}
	found, err := supervisor.CleanupRunners(ctx, client, dryRun)
	verb := "Deleted"
	if dryRun {
		verb = "Would delete"
	}
	for _, r := range found {
		_, _ = fmt.Fprintf(out, "%s Forgejo runner %d (%s, %s, created as %q)\n", verb, r.ID, r.UUID, r.Status, r.Name)
	}
	if err != nil {
		return len(found), fmt.Errorf("delete orphaned Forgejo runners: %w", err)
	}
	return len(found), nil
}
