package doctor

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"github.com/camalot/forgejo-sbx-runner/internal/credential"
	"github.com/camalot/forgejo-sbx-runner/internal/provision"
)

// HostChecks is the part of Checks that gives the same answer whichever account
// runs it: the Windows edition, virtualization, the sandbox feature, wsb and
// disk space. The other checks read the API token, the tool cache and the
// xget copy, which belong to the account that ran `register` and `tools sync`
// and are unreadable to anyone else.
func HostChecks(e Env) []Check {
	keep := map[string]bool{"windows": true, "virtualization": true, "sandbox-feature": true, "wsb": true, "disk": true}
	var out []Check
	for _, c := range Checks(e) {
		if keep[c.Name] {
			out = append(out, c)
		}
	}
	return out
}

// WithoutWSBRun replaces the check that runs `wsb list` with one that only looks
// for wsb.exe. `schedule register` and `start` need an elevated prompt, and wsb
// appears not to work from one (observed: `wsb list` returned Cancelled when
// elevated and worked from a normal prompt), so a failure there says nothing
// about the account the task will run as.
func WithoutWSBRun(e Env, checks []Check) []Check {
	out := make([]Check, 0, len(checks))
	for _, c := range checks {
		if c.Name == "wsb" {
			c = Check{Name: "wsb-installed", Run: func(context.Context) (Status, string) {
				path, err := e.lookPath("wsb.exe")
				if err != nil {
					return Fail, "wsb.exe is not on PATH: enable the Windows Sandbox feature and open Windows Sandbox once"
				}
				return OK, path + " is installed (not run: wsb appears not to work from an elevated prompt)"
			}}
		}
		out = append(out, c)
	}
	return out
}

// AccountChecks check the account a Scheduled Task or service will run as. sid
// resolves an account name to its SID and acl prints a path's ACL (icacls).
func AccountChecks(e Env, user string, sid func(account string) (string, error), acl func(path string) (string, error)) []Check {
	var resolved string
	return []Check{
		{Name: "account", Run: func(context.Context) (Status, string) {
			s, err := sid(user)
			if err != nil {
				return Fail, fmt.Sprintf("%v: create it as a standard local user (docs/setup.md step 4), and give --user as .\\name or DOMAIN\\name", err)
			}
			resolved = s
			return OK, fmt.Sprintf("%s exists (%s)", user, s)
		}},
		{Name: "account-rights", Run: func(ctx context.Context) (Status, string) {
			if resolved == "" {
				return Warn, "not checked: the account was not found"
			}
			out, err := e.ps(ctx, `Get-LocalGroupMember -SID 'S-1-5-32-544' | ForEach-Object { $_.SID.Value }`)
			if err != nil {
				return Warn, "could not read the local Administrators group: " + err.Error()
			}
			for _, line := range strings.Fields(out) {
				if line == resolved {
					return Warn, user + " is a local administrator. The design wants a standard user (DESIGN.md D6); keep this only if `wsb` needs it (spike 2, not yet verified)"
				}
			}
			return OK, user + " is not a local administrator (membership through nested groups is not checked)"
		}},
		{Name: "data-dir", Run: func(context.Context) (Status, string) {
			dir := e.Config.DataDir
			if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
				return Fail, dir + " does not exist: run the setup steps (docs/setup.md steps 7-9) as " + user
			}
			out, err := acl(dir)
			if err != nil {
				return Warn, "could not read the ACL of " + dir + ": " + err.Error()
			}
			_, name, _ := strings.Cut(user, `\`)
			if name == "" {
				name = user
			}
			if !strings.Contains(strings.ToLower(out), `\`+strings.ToLower(name)+":") && !strings.Contains(strings.ToLower(out), "\n"+strings.ToLower(name)+":") {
				return Warn, fmt.Sprintf("%s is not named in the ACL of %s; it needs Modify rights there to write runs, logs and the health file (`icacls %s /grant \"%s:(OI)(CI)M\"`)", user, dir, dir, user)
			}
			return OK, fmt.Sprintf("%s is named in the ACL of %s", user, dir)
		}},
	}
}

// OtherAccountChecks stand in for the api-token and tools checks when the
// command runs as a different account (typically an administrator registering
// a task for a service account). The token and the tool cache belong to that
// account, so an administrator usually cannot read them. These look only at
// file metadata, say what could not be seen, and never fail: a wrong FAIL would
// block a setup that is fine. Run `doctor` as the account to check them for
// real.
func OtherAccountChecks(e Env, user string) []Check {
	asAccount := fmt.Sprintf("Run `sbx-runner doctor` as %s to check it properly.", user)
	return []Check{
		{Name: "api-token-file", Run: func(context.Context) (Status, string) {
			path, err := credential.NewStore(e.Config.CredentialDir()).Path(credential.ForgejoToken)
			if err != nil {
				return Warn, err.Error()
			}
			switch fi, err := e.stat(path); {
			case err == nil:
				return OK, fmt.Sprintf("a token file exists (%d bytes). It was not decrypted or tried against Forgejo from this account. %s", fi.Size(), asAccount)
			case errors.Is(err, fs.ErrPermission):
				return Warn, fmt.Sprintf("%s cannot be seen from this account: it belongs to the account that ran `sbx-runner register`, which should be %s. %s", path, user, asAccount)
			case errors.Is(err, fs.ErrNotExist):
				return Warn, fmt.Sprintf("no token file at %s (or it is hidden from this account). `run` cannot register runners without one: run `sbx-runner register` as %s. %s", path, user, asAccount)
			default:
				return Warn, fmt.Sprintf("could not look at %s: %v. %s", path, err, asAccount)
			}
		}},
		{Name: "tool-cache-files", Run: func(context.Context) (Status, string) {
			cfg := e.Config
			manifest, err := provision.LoadManifest(cfg.ToolsManifestPath())
			if err != nil {
				return Warn, fmt.Sprintf("could not read the tools manifest: %v. %s", err, asAccount)
			}
			tools, err := manifest.SelectFor(provision.HostArch(), cfg.Tools.Profiles)
			if err != nil {
				return Warn, err.Error()
			}
			if len(tools) == 0 {
				return Warn, fmt.Sprintf("no tools in profiles %v in %s", cfg.Tools.Profiles, cfg.ToolsManifestPath())
			}
			var missing, hidden []string
			for _, t := range tools {
				fi, err := e.stat(t.CachePath(cfg.ToolCacheDir()))
				switch {
				case err == nil && fi.Size() > 0:
				case errors.Is(err, fs.ErrPermission):
					hidden = append(hidden, t.Name+" "+t.Version)
				default:
					missing = append(missing, t.Name+" "+t.Version)
				}
			}
			switch {
			case len(hidden) > 0:
				return Warn, fmt.Sprintf("the tool cache belongs to %s, so %d of %d tools cannot be seen from this account. %s", user, len(hidden)+len(missing), len(tools), asAccount)
			case len(missing) > 0:
				return Warn, fmt.Sprintf("not in the tool cache (or hidden from this account): %s. Run `sbx-runner tools sync` as %s. %s", strings.Join(missing, ", "), user, asAccount)
			}
			return OK, fmt.Sprintf("%d tools are cached for profiles %v (file sizes only; hashes were not re-checked)", len(tools), cfg.Tools.Profiles)
		}},
	}
}
