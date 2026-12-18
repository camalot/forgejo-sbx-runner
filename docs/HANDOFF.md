# Handoff

The running state of the work, for whoever picks it up next (a person or an
agent). It is not a design document: [DESIGN.md](DESIGN.md) says what we are
building and why, and this file says where we are. **Update it at the end of
every working session and whenever a decision, a blocker or the next step
changes.** Keep it short; delete what is no longer true instead of appending.

Last updated: 2026-12-18 (restored the missing `instance` package; cross-account behavior remains unverified)

## Where we are

Phase 1 (MVP) code is complete and unit-tested; nothing has run against a real
Forgejo job inside a real sandbox yet.

| Area | State |
| --- | --- |
| `config`, `credential`, `winacl`, `forgejo` | Done, tested. |
| `sandbox` (`wsb` driver) | Done, tested with a fake `wsb`; one integration test on a real host (see [wsb-findings.md](wsb-findings.md)). |
| `provision` (run dirs, `bootstrap.ps1`, tool cache) | Done, tested. The real `forgejo-runner` is **not** exercised: the end-to-end test uses a fake runner. |
| `supervisor` (cycle loop, deadlines, backoff, `Cleanup`) | Done, tested with fakes. |
| CLI: `config`, `register`, `tools`, `run`, `cleanup`, `doctor`, `version` | Done, tested with fakes. `doctor` and `cleanup --dry-run` were also run on the dev machine. |
| `tools` (`init`, `edit`, `path`, `list`, `sync`, `update`, `diff`) and the default `tools.yml` | Done, tested with fakes. `tools update` and `tools sync` were run for real against winget, xget and GitHub on the dev machine, and the pinned hashes reproduce. **The guest-side install of these tools has not been run** (see gaps). |
| Live progress (stage logs, guest bootstrap/runner output, 30 s heartbeat) | Done, unit-tested. Not yet seen on a real run. |
| Runner labels (`Declare`) | Done, unit-tested; verified live that a runner created this way shows its labels and `idle`. |
| `run` preflight (config, token, tools manifest, token accepted by Forgejo) | Done, tested with fakes (DESIGN.md §15.1). `sbx-runner help` lists the setup steps. |
| CLI: `schedule`, `service` (`register`, `unregister`, `start`, `stop`, `status`) | Built and tested with fake launchers (`internal/launcher`, `internal/cli/launch.go`; DESIGN.md §15). Read-only paths were run for real (`schedule status`, `service status`, the PowerShell objects the task is built from). **Registering, starting and stopping were never run for real**, nor under the dedicated account. |
| `health` (health file, `health` command, `/healthz`) | Built and tested: supervisor `Observer` hook, `<data_dir>\health.json`, `sbx-runner health`, loopback `/healthz` (`health.listen`). The **Windows Event Log is not built** (not chosen). |
| Log file, single instance, graceful stop | `run --log-file` / `log.*` (rotating file), the `Global\sbx-runner-run` lock (second `run` exits 0), and the `Global\sbx-runner-stop` event that `schedule stop` uses. Named-object coordination tested across processes in one account; **not tested across two accounts**. |
| `restricted` network policy | Not built; `sandbox.network: restricted` is refused at startup. |
| Hyper-V driver, cache share, metrics | Not started (Phase 3). |

## Next steps, in order

1. **Run it for real (Phase 0 spikes, still open).** On the target host, as the
   `sbx-runner` user: `sbx-runner doctor --smoke` (passed on the dev machine),
   `tools init`, `tools sync`, `register`, `run`, and push a trivial workflow.
   Watch `out\bootstrap.log` for the tool installs (Git's Inno installer with
   `/DIR=C:\tools\git`, Node unzipped to `C:\tools\node`, both as SYSTEM). Record results in
   [wsb-findings.md](wsb-findings.md) and fix DESIGN.md. Open questions this
   answers: spike 1 (headless as a Scheduled Task), spike 2 (rights and
   first-run setup), the `file:///C:/sbx/in/token` URL form, boot-to-ready time,
   and whether the `single task poller successfully fetched one task` log line
   still matches the pinned runner.
2. **Try `schedule` and `service` for real** (this is spike 1 for the launchers). From an elevated prompt, with the
   `sbx-runner` account already set up (setup.md steps 4-9 as that account): `schedule register --user .\sbx-runner`,
   `schedule start`, `health`, `schedule status`, push a job, then `schedule stop` and check that no sandbox or Forgejo
   runner is left. Then the same for `service`. Things that may need fixing: whether `wsb` works with no one logged on and
   which rights it needs (the batch or service logon right; not `--highest-privileges`, see the gotcha on elevation); whether the lock and the stop event
   are reachable between the administrator and the `sbx-runner` account; whether `Register-ScheduledTask` accepts the account
   and password as built. Record results in [wsb-findings.md](wsb-findings.md) and DESIGN.md §15.8.
3. Decide on the gaps `register` leaves (DESIGN.md §15.3, §15.8): a check for the logon right, and checking the token and tool
   cache for the account when `register` is run from an administrator shell (today those checks run only as the account).
4. `restricted` network policy in `bootstrap.ps1` (DESIGN.md §7, F7).
5. Windows Event Log entries, if wanted (the log file and `health` cover the need so far).
6. Update `.reference/install.ps1`, `config.yml` and `firewall-rules.ps1` for
   `sbx-runner` (DESIGN.md §11, Phase 2).

## Decisions made since DESIGN.md v0.3

- `run` stops leftover sandboxes and deletes leftover run directories at
  startup (`supervisor.Cleanup`), because Windows Sandbox allows one instance
  and a crashed supervisor leaves one behind. This also kills a sandbox someone
  started by hand; `--no-cleanup` makes `run` refuse instead. `cleanup` is the
  same operation as a command, with `--dry-run`.
- `doctor` fails (non-zero exit) on any `FAIL` and only warns when a check cannot
  be performed (for example the feature check without elevation). Its Forgejo
  check creates and deletes a throwaway runner, like `register`. `--smoke` boots
  a real sandbox and is opt-in.
- Backends are injected into the CLI through `app.newDriver`, `app.newProvisioner`
  and `app.powerShell`, so command tests run without Windows Sandbox.

- Tools can come from a URL, winget or xget (D8 in DESIGN.md). winget and xget
  run on the host only; the shipped defaults are embedded
  (`internal/provision/defaults/tools.yml`) and pinned. To refresh them for a
  release: `tools init` into a scratch data dir with placeholder pins, run
  `tools update --yes`, review, and copy the result back (this is how the
  current pins were made). Do not edit hashes by hand.
- PowerShell 7 is **not** in the defaults: winget serves an MSIX, which the guest
  cannot install. DESIGN.md's baseline lists `pwsh`; the runner falls back to
  Windows PowerShell without it. Decide whether to add it from an MSI/zip source.
- xget is a pinned **host tool**, installed by sbx-runner into `<data_dir>\bin`
  and re-verified before every use; `PATH` is ignored unless `SBX_RUNNER_XGET`
  is set. Verified live with xget absent from `PATH`.
- `provision-tools` remains as a hidden alias of `tools sync`.

- `schedule`/`service` decisions (from the owner, 2026-12-16): logging is a rotating file only; `health` is the health file,
  the `health` command and a loopback `/healthz`; the launchers are built before spike 1 and marked unverified; each has a
  `status` verb. Applied without being asked, easy to change: `register` refuses while the other launcher is registered;
  `unregister` stops but does not run `cleanup`; `--user` has no default.
- A Scheduled Task is stopped through a named event, not by ending the task, because ending it terminates `run` before it
  can tear down the sandbox and delete the Forgejo runner (DESIGN.md §15.5).

## Known gaps and gotchas

- **`wsb` fails from an elevated prompt** (2026-12-16: `wsb list` returned `Cancelled`; fine non-elevated; see
  [wsb-findings.md](wsb-findings.md)). `schedule register`/`start` need elevation, so their gate checks only that
  `wsb.exe` is installed. `--highest-privileges` probably breaks the task; the default (Limited) is the one to try first.
  Confirm the elevation behaviour before relying on it.
- The readiness gate in `register`/`start` cannot read the token or tool cache from an administrator shell: they are
  ACL'd to the account that wrote them. It runs those checks only when the command is run as the target account, and says
  so otherwise. The logon-right ("batch job" / "service") is not checked at all.
- `health` cannot see a supervisor that is stuck inside a call: the file refresh runs on its own goroutine. Every call has
  a timeout, so this should end by itself, but it is untested on a real host.
- After three failed restarts the task or service stays failed (the restart settings are 3 times, as decided).

- **Second real `run` (2026-12-15, 13:10):** live progress works. The sandbox
  booted in 3.7 s; bootstrap took 156 s (git 20 s, **node MSI 134 s**, the same
  as the first run, so slow rather than hung). The guest runner then logged
  `declared successfully` with `labels: [windows-latest]` and polled Forgejo
  every 2 s. Forgejo's API showed the runner as `status: idle` (online) with its
  labels. It looks offline in the UI only between registration + about a minute
  and the end of bootstrap, because nothing polls during the tool installs.
- **The old runner also has the `windows-latest` label.** Forgejo runner id 2 is
  online with `windows-latest` and `gpu`, so a `runs-on: windows-latest` job may go
  to it instead of the sandbox, outside any isolation. To test the sandbox, set
  `forgejo.labels` to a distinct label (for example `windows-sandbox`) or remove
  `windows-latest` from the old runner. DESIGN.md D4 keeps only `gpu` there.

- **First real `run` (2026-12-15):** the runner showed no labels. Cause:
  `one-job` never declares labels and the create API has no labels field. Fixed
  by declaring them from the host (DESIGN.md §14.2). Not yet confirmed that a
  queued job is then picked up and run: that is the next thing to try.
- **Offline gap (fixed, measured 2026-12-15).** Node as a pinned zip installs in 6.5 s (was 135 s). Bootstrap takes about 28 s (git 20 s of it); a runner polls about 38 s after registering. Git is now PortableGit (bash included; 19.5 s to extract on the dev host, not yet timed in a sandbox), which is no faster than the installer was. See [runner-flow.md](runner-flow.md).

- `forgejo.scope` now defaults to `instance` (decided by the owner); tests and
  docs/configuration.md were updated to match.
- The first job ran in a sandbox (task 10, exit 0, 2026-12-15). Whether its
  workflow steps passed was not yet confirmed.
- winget is only detected (`doctor` warns when a selected tool needs it and it
  is missing); sbx-runner does not install it.
- To move to a newer xget, edit `DefaultXGetPin` in `internal/provision/xget.go`:
  version, URL, the archive's SHA-256 (from the release's `checksums.txt`) and
  the SHA-256 of the `xget.exe` inside it. `tools update` does not do this.
- `tools update` downloads each new tool once to hash it and `tools sync`
  downloads it again.

- If the supervisor dies between creating a Forgejo runner and deleting it, that
  runner stays in Forgejo. `cleanup` does not remove it (there is no way to tell
  which runners are ours except by name); ephemeral runners that never run a job
  are not deleted by Forgejo.
- `doctor` cannot detect an incomplete first-run setup (F2) without `--smoke`.
- The `sandbox-feature` doctor check needs elevation and otherwise warns.
- Tests run on Windows only (DPAPI, `icacls`). Linux CI cross-compiles, lints and
  vets with `GOOS=windows`.
- The `instance` package was missing from the repository because a generic Flask
  `instance/` ignore rule matched `internal/instance`. The repository rule is now
  root-anchored and an exception also overrides global ignore rules; the reconstructed
  named-object implementation still needs a real cross-account test.
- Files in this repo use LF. If you edit with a tool that writes CRLF (some
  Windows Python text-mode writes), `gofmt -l` will list the file.

## Verifying a change

`go build ./... && go vet ./... && go test ./...`, then `golangci-lint run ./...`
(or `task ci`). Check `git status` for files you did not mean to touch.
