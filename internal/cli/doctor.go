package cli

import (
	"errors"
	"fmt"
	"os/user"
	"strings"

	"github.com/spf13/cobra"

	"github.com/camalot/forgejo-sbx-runner/internal/credential"
	"github.com/camalot/forgejo-sbx-runner/internal/doctor"
	"github.com/camalot/forgejo-sbx-runner/internal/winacl"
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
	var (
		smoke bool
		user  string
	)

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
			checks, notice := a.doctorChecks(env, user)
			if smoke {
				checks = append(checks, doctor.Smoke(drv, cfg.Timeouts.Boot))
			}

			results := doctor.RunAll(cmd.Context(), checks)
			doctor.Print(cmd.OutOrStdout(), results)
			if notice != "" {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), notice)
			}
			if doctor.Failed(results) {
				return errors.New("doctor found problems")
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&user, "user", "", "the account "+appName+" runs as, as .\\name or DOMAIN\\name; checks that account's access (recommended unless you are running as it)")
	cmd.Flags().BoolVar(&smoke, "smoke", false, "also boot a real sandbox and run a command in it")
	return cmd
}

// currentAccount names the account running this command.
func (a *app) currentAccount() string {
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	return "this account"
}

// doctorChecks picks the checks to run. Without --user they run as the current
// account, which is only right if sbx-runner runs as it too, so a notice says
// what to do otherwise. With --user the checks that read the token and tool
// cache run only when that is the current account; for another account, the
// host checks run plus a look at that account's access.
func (a *app) doctorChecks(env doctor.Env, svcUser string) ([]doctor.Check, string) {
	if strings.TrimSpace(svcUser) == "" {
		me := a.currentAccount()
		return doctor.Checks(env), "Note: --user was not given, so these checks assume " + appName + " runs as " + me + ".\n" +
			"If it runs as a different account, the API token and tool cache written by " + me + " are not readable by it\n" +
			"and you will need to reconfigure: run `" + appName + " register --user <account>` and `" + appName + " tools sync --user <account>`\n" +
			"(or run them as that account), then check with `" + appName + " doctor --user <account>`."
	}
	target, targetErr := a.sidOf(svcUser)
	me, meErr := a.ownSID()
	if targetErr == nil && meErr == nil && strings.EqualFold(target, me) {
		return doctor.Checks(env), ""
	}
	describe := winacl.Describe
	if a.describeACL != nil {
		describe = a.describeACL
	}
	checks := doctor.HostChecks(env)
	checks = append(checks, doctor.AccountChecks(env, svcUser, a.sidOf, describe)...)
	checks = append(checks, doctor.OtherAccountChecks(env, svcUser)...)
	return checks, "Not checked from this account: the API token's contents, Forgejo access, the tool cache's contents and xget belong to " + svcUser + ".\n" +
		"Run `" + appName + " doctor` as " + svcUser + " to check them."
}
