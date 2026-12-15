package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/camalot/forgejo-sbx-runner/internal/supervisor"
)

func newCleanupCommand(a *app) *cobra.Command {
	var dryRun bool

	cmd := &cobra.Command{
		Use:   "cleanup",
		Short: "Stop leftover sandboxes and delete leftover run directories",
		Long: "Stop every running Windows Sandbox and delete the per-job run directories under\n" +
			"<data_dir>\\runs, which can hold single-use runner tokens. Use it after a crash or to free a\n" +
			"host for manual use. Windows Sandbox allows one instance, so any running sandbox is treated\n" +
			"as a leftover, including one started by hand.\n\n" +
			"Do not run it while `" + appName + " run` is active: it would kill the sandbox that is running a job.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg := a.cfg
			if err := cfg.Validate(); err != nil {
				return err
			}
			res, err := supervisor.Cleanup(cmd.Context(), a.newDriver(cfg), cfg.RunsDir(), dryRun)
			out := cmd.OutOrStdout()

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
			if res.Empty() {
				_, _ = fmt.Fprintln(out, "Nothing to clean up.")
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "list what would be removed without removing it")
	return cmd
}
