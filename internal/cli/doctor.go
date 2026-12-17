package cli

import (
	"errors"

	"github.com/spf13/cobra"

	"github.com/camalot/forgejo-sbx-runner/internal/credential"
	"github.com/camalot/forgejo-sbx-runner/internal/doctor"
)

// doctorEnv builds the environment the doctor checks run against.
func (a *app) doctorEnv(drv sandboxDriver) doctor.Env {
	cfg := a.cfg
	return doctor.Env{
		Config:     cfg,
		PowerShell: a.powerShell,
		LookPath:   a.lookPath,
		Sandbox:    drv,
		XGet:       a.xget(),
		Token: func() (string, error) {
			b, err := credential.NewStore(cfg.CredentialDir()).Load(credential.ForgejoToken)
			return string(b), err
		},
		Forgejo: func(token string) (doctor.ForgejoChecker, error) { return newForgejoClient(cfg, token) },
	}
}

func newDoctorCommand(a *app) *cobra.Command {
	var smoke bool

	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check that this host is ready to run sbx-runner",
		Long: "Check the Windows edition and build, virtualization, the Windows Sandbox feature, wsb.exe, the\n" +
			"stored API token, Forgejo access, the tool cache and free disk space. Each check prints OK,\n" +
			"WARN or FAIL with what to do about it; the command exits non-zero if any check fails.\n\n" +
			"The Forgejo check creates and deletes one throwaway runner, as `" + appName + " register` does.\n" +
			"Some checks (the Windows Sandbox feature) need an elevated prompt and report a warning without one.\n\n" +
			"--smoke also boots a real sandbox, runs a command in it as SYSTEM and stops it. That takes a\n" +
			"minute and needs no other sandbox running; it is the way to find first-run setup problems.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg := a.cfg
			drv := a.newDriver(cfg)
			env := a.doctorEnv(drv)
			checks := doctor.Checks(env)
			if smoke {
				checks = append(checks, doctor.Smoke(drv, cfg.Timeouts.Boot))
			}

			results := doctor.RunAll(cmd.Context(), checks)
			doctor.Print(cmd.OutOrStdout(), results)
			if doctor.Failed(results) {
				return errors.New("doctor found problems")
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&smoke, "smoke", false, "also boot a real sandbox and run a command in it")
	return cmd
}
