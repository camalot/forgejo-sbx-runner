package cli

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/camalot/forgejo-sbx-runner/internal/config"
	"github.com/camalot/forgejo-sbx-runner/internal/credential"
	"github.com/camalot/forgejo-sbx-runner/internal/forgejo"
)

// maxTokenBytes bounds how much of a token source is read; real tokens are tiny.
const maxTokenBytes = 4096

func newRegisterCommand(a *app) *cobra.Command {
	var (
		tokenFile  string
		tokenStdin bool
		skipVerify bool
		user       string
	)

	cmd := &cobra.Command{
		Use:   "register",
		Short: "Check Forgejo access and store the API token",
		Long: "Check that Forgejo is reachable and recent enough, verify that the API token can create and\n" +
			"delete runners at the configured scope, and store the token encrypted (DPAPI, machine scope)\n" +
			"under <data_dir>\\credentials. The supervisor uses it to create one ephemeral runner per job and\n" +
			"to remove any that is left over.\n\n" +
			"The token is an API token, not a runner registration token, and it needs permission to manage\n" +
			"runners at forgejo.scope. To avoid leaking it through process listings and shell history it is\n" +
			"read from a file or standard input, never from a flag.\n\n" +
			"The token is readable only by the account that runs this command (and SYSTEM). If " + appName + " will run as a\n" +
			"different account (the usual case: an administrator registers, a service account runs), pass --user\n" +
			"so that account can read it; otherwise run this command as that account.",
		Example: "  " + appName + " register --token-file C:\\secure\\forgejo-token.txt\n" +
			"  Get-Content token.txt | " + appName + " register --token-stdin",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg := a.cfg
			if err := cfg.ValidateForRun(); err != nil {
				return err
			}
			if err := a.grantServiceUser(user); err != nil {
				return err
			}
			token, err := readToken(cmd.InOrStdin(), tokenFile, tokenStdin)
			if err != nil {
				return err
			}

			client, err := newForgejoClient(cfg, token)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()

			version, err := client.CheckVersion(cmd.Context())
			if err != nil {
				return fmt.Errorf("check Forgejo at %s: %w", cfg.Forgejo.Instance, err)
			}
			_, _ = fmt.Fprintf(out, "Forgejo %s at %s\n", version, cfg.Forgejo.Instance)

			if skipVerify {
				_, _ = fmt.Fprintln(out, "Skipped verifying the token (--skip-verify).")
			} else {
				if err := client.VerifyAccess(cmd.Context()); err != nil {
					return fmt.Errorf("verify the API token (scope %s): %w", describeScope(cfg), err)
				}
				_, _ = fmt.Fprintf(out, "Verified: the token can create and delete runners at scope %s.\n", describeScope(cfg))
			}

			store := credential.NewStore(cfg.CredentialDir()).WithAccess(a.serviceGrants...)
			if err := store.Save(credential.ForgejoToken, []byte(token)); err != nil {
				return fmt.Errorf("store the API token: %w", err)
			}
			_, _ = fmt.Fprintf(out, "Stored the API token in %s.\n", cfg.CredentialDir())
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVar(&tokenFile, "token-file", "", "read the API token from this file")
	f.BoolVar(&tokenStdin, "token-stdin", false, "read the API token from standard input")
	f.StringVar(&user, "user", "", "the account "+appName+" runs as, as .\\name or DOMAIN\\name; it is given access to the stored token (recommended when not running this as that account)")
	f.BoolVar(&skipVerify, "skip-verify", false, "store the token without creating and deleting a test runner")
	return cmd
}

// newForgejoClient builds the API client for cfg.
func newForgejoClient(cfg config.Config, token string) (*forgejo.Client, error) {
	return forgejo.NewClient(forgejo.ClientOptions{
		Instance: cfg.Forgejo.Instance,
		Scope:    forgejo.Scope(cfg.Forgejo.Scope),
		Owner:    cfg.Forgejo.Owner,
		Repo:     cfg.Forgejo.Repo,
		Token:    token,
		Name:     cfg.Forgejo.Name,
		Labels:   cfg.Forgejo.Labels,
		Version:  appName + "/" + version,
	})
}

func describeScope(cfg config.Config) string {
	switch cfg.Forgejo.Scope {
	case config.ScopeOrg:
		return "org " + cfg.Forgejo.Owner
	case config.ScopeRepo:
		return "repo " + cfg.Forgejo.Owner + "/" + cfg.Forgejo.Repo
	default:
		return cfg.Forgejo.Scope
	}
}

// readToken reads the token from exactly one of a file or standard input.
func readToken(stdin io.Reader, file string, fromStdin bool) (string, error) {
	switch {
	case file != "" && fromStdin:
		return "", fmt.Errorf("use either --token-file or --token-stdin, not both")
	case file == "" && !fromStdin:
		return "", fmt.Errorf("provide the API token with --token-file or --token-stdin")
	}

	src := stdin
	if file != "" {
		f, err := os.Open(file) //nolint:gosec // G304: the operator names their own token file
		if err != nil {
			return "", fmt.Errorf("read token file: %w", err)
		}
		defer func() { _ = f.Close() }()
		src = f
	}
	data, err := io.ReadAll(io.LimitReader(src, maxTokenBytes+1))
	if err != nil {
		return "", fmt.Errorf("read token: %w", err)
	}
	if len(data) > maxTokenBytes {
		return "", fmt.Errorf("the token is longer than %d bytes; this does not look like an API token", maxTokenBytes)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("the token is empty")
	}
	if strings.ContainsAny(token, " \t\r\n") {
		return "", fmt.Errorf("the token contains whitespace; pass only the token")
	}
	return token, nil
}
