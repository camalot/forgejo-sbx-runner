# Handoff

The running state of the work, for whoever picks it up next (a person or an
agent). It is not a design document: [DESIGN.md](DESIGN.md) says what we are
building and why, and this file says where we are. **Update it at the end of
every working session and whenever a decision, a blocker or the next step
changes.** Keep it short; delete what is no longer true instead of appending.

Last updated: 2026-12-24 (stale WindowsSandboxServer.exe cleanup; arm64 release build shelved; config default moved to ~/.config/forgejo/sbx-runner.yml; release workflow git-cliff flag off; scope trimmed; Prometheus metrics, orphaned-runner cleanup, the restricted network policy and the readiness-gate warnings built)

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
| `health` (health file, `health` command, `/healthz`) | Built and tested: supervisor `Observer` hook, `<data_dir>\health.json`, `sbx-runner health`, loopback `/healthz` (`health.listen`). The Windows Event Log is out of scope. |
| Log file, single instance, graceful stop | `run --log-file` / `log.*` (rotating file), the `Global\sbx-runner-run` lock (second `run` exits 0), and the `Global\sbx-runner-stop` event that `schedule stop` uses. Named-object coordination tested across processes in one account; **not tested across two accounts**. |
| `restricted` network policy (C1) | Built (`sandbox.network: restricted`, `sandbox.allow_hosts`; DESIGN.md §16.7). **Verified in a real Windows Sandbox on the dev host** with `TestSandboxNetworkPolicy`: Forgejo, listed hosts and the internet reachable, a LAN host blocked, a `nat` baseline reaching all. Not yet run under the service account or on another host. |
| Prometheus metrics (`metrics.listen`, `/metrics`; C9) | Built and unit-tested, including through `run`: cycles, jobs handled, bootstrap seconds, state durations, and `runner`/`runner_labels` labels on every series. Not yet scraped by a real Prometheus. |
| Cache share (C8) | Not started. Hyper-V driver: out of scope. |
| User documentation | Only maintainer-facing docs exist (`setup.md`, `configuration.md`, `tools.md`, `runner-flow.md`). No workflow author guide, command reference, operations runbook, troubleshooting, security or FAQ page, and the README has no quick start (D1-D10). |
| Orphaned Forgejo runner cleanup (C2) | `cleanup` and `run` startup delete our leftover runners; unit-tested with a fake Forgejo, not yet run against a real one. |
| Release | GoReleaser and the scoop manifest render in `release:dry-run`; a real tagged release has not been published (C11). |

## Next steps, in order

The full scope, with item ids (V, C, D), is DESIGN.md §16. In order:

1. **Verify on a real host (V1-V6).** Nothing below is trustworthy until this is done.
   - **V1** On the target host, as `sbx-runner`: `doctor --smoke`, `tools init`, `tools sync`, `register`, `run`, and push a
     workflow with `actions/checkout` and a `shell: bash` step. Confirm the **steps pass**, not just that the sandbox exited 0.
     Use a distinct label (`windows-sandbox`) so the old runner (id 2, also `windows-latest`) cannot take the job (V6).
     Watch `out\bootstrap.log`. Also answers: the `file:///C:/sbx/in/token` URL form, and whether the
     `single task poller successfully fetched one task` line still matches the pinned runner. Time PortableGit in the sandbox (V5).
   - **V2/V3** `schedule register --user .\sbx-runner`, `start`, `health`, `status`, push a job, `stop`, check nothing is left;
     reboot with no one logged on. Then `service`. Unknowns: does `wsb` work headless and which rights it needs (batch or
     service logon right; not `--highest-privileges`, see the elevation gotcha), whether `Register-ScheduledTask` accepts the
     account and password as built. Record in [wsb-findings.md](wsb-findings.md) and DESIGN.md §15.8.
   - **V4** The lock and stop event between the administrator and `sbx-runner`.
2. **Write the user documentation (D1-D10, DESIGN.md §16.4), with examples.** Start with D1 (README quick start) and D2
   (`docs/workflows.md`, the workflow author guide with worked workflows) as soon as V1 passes; then D3 (command reference),
   D4 (operations runbook), D5 (troubleshooting), D6 (security), and D7-D10 (configuration examples, setup.md cleanup, tools
   examples, FAQ). Every example is run on a real host or marked "not yet tested on a real host".
3. ~~Orphaned Forgejo runners (C2)~~ built; try it against the real Forgejo during V1 (create a runner by hand with the same name and description, or kill `run` mid-cycle, then `cleanup --dry-run`).
4. ~~`restricted` network policy (C1)~~ built and verified in a real sandbox; repeat `TestSandboxNetworkPolicy` under the service account during V1, and write D6 (security) around it.
5. ~~Readiness-gate gaps (C3)~~ built as warnings only; the parser matches real elevated `secedit` output from two hosts. Run
   `schedule register` once under the real account (V3) to see the whole gate.
6. **Decide on PowerShell 7 in the guest (C5)**, which also settles Q6; per-label profiles (C4) when a second label exists.
7. **Release (C11):** run a tagged release through GoReleaser and the scoop bucket. D1's install instructions depend on this.
8. Later or optional: `tools update` double download (C6), cache share and `cleanup --cache` (C8). Decide Q7 (fork PRs) before documenting the runner as safe for any public repo.

## Decisions made since DESIGN.md v0.3

- Network policy (owner, 2026-12-20): `restricted` allows the Forgejo instance and `sandbox.allow_hosts`, and blocks private ranges; allow-list values are names, IPs or CIDRs and are ignored with `nat`.
- Out of scope (owner, 2026-12-20; re-add if a use case appears): Windows Event Log (C7), Hyper-V driver (C9, Windows Sandbox
  works), and updating `.reference/` (C10, reference material only). Added and built: a Prometheus-compatible metrics exporter on its own `metrics.listen` address (C9).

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

- **`restricted` is defence in depth** (DESIGN.md §16.7): a job is an administrator in the guest and can remove the rules;
  allow-list names are resolved once per cycle; all ports are open to allowed addresses; inbound is untouched; it adds
  about 5-6 s per cycle; `doctor` does not check it. The image's `Container: allow outbound` rule is disabled by the policy
  and a different image could add another wide rule, in which case the cycle fails closed (exit 70) rather than run open.
- **`wsb` fails from an elevated prompt** (2026-12-16: `wsb list` returned `Cancelled`; fine non-elevated; see
  [wsb-findings.md](wsb-findings.md)). `schedule register`/`start` need elevation, so their gate checks only that
  `wsb.exe` is installed. `--highest-privileges` probably breaks the task; the default (Limited) is the one to try first.
  Confirm the elevation behaviour before relying on it.
- The readiness gate in `register`/`start` cannot decrypt the token or hash the tool cache from an administrator shell: they are
  ACL'd to the account that wrote them. It runs those checks only when the command is run as the target account, and says
  so otherwise (it then only checks that the files exist, with warnings). The logon-right ("batch job" / "service") is a
  warning, not a failure, and only local groups are resolved; the parser was checked against real `secedit` output from two hosts, but the gate itself has not run under the service account.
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
  version, then for each of amd64 and arm64 the URL, the archive's SHA-256 (from
  the release's `checksums.txt`) and the SHA-256 of the `xget.exe` inside it. `tools update` does not do this.
- **Blocker (2026-12-24, real host, decision needed):** `wsb start` fails with `0x80070005` from the task's batch
  logon (session 0, logon type Password) every cycle, but passes from an interactive session and from a temporary
  task with logon type Interactive (run as `sbx-runner`, deleted afterwards). Most likely cause, not proven:
  Windows Sandbox refuses a batch logon. This contradicts D2 (no login session needed). Not changed yet; options:
  `schedule register` with an interactive logon type (needs a logged-on session: auto-logon, a kept session, or
  another launcher). See docs/wsb-findings.md.
- **Stale `WindowsSandboxServer.exe` (same host):** a server left after the first sandbox died (the operator
  signed the account out on purpose) blocked every start, interactive ones too, until killed. Built: after a
  refused `wsb start` with an empty `wsb list`, the driver ends this account's servers and retries once, and logs
  a warning with the ids. `cleanup` does not touch servers because an idle one is normal. Seen working on the
  host (a server was ended on each refused start), but the retry still failed there because of the batch-logon
  problem above, so a successful recovery has not been observed.
- `register` and `tools sync` take an optional `--user <account>` that grants the service account access to
  `credentials\`, `toolcache\` and `bin\` when they are run from another account; `doctor --user` checks that account
  and, without it, prints a notice. Found on the first real host (2026-12-24): register had been run as admin,
  so the `sbx-runner` task got `Access is denied`. Not yet re-verified end to end.
- **arm64 is shelved (2026-12-24):** GoReleaser builds windows/amd64 only. The code still supports arm64 (below), but there is no use for an arm64 build yet; re-add `arm64` to `goarch` in `.goreleaser.yaml` to ship one.
- Tools are per-architecture: `tools.yml` entries take an `arm64:` block (and `arch:`); the host's
  architecture selects (see docs/tools.md). The default arm64 hashes were computed from the published
  downloads and are not yet tested on a real arm64 host. `wget`, `unzip` and `zip` have no arm64 build in
  the defaults, so the default profile fails on arm64 until they are removed or given one (open question).
  `tools update` rewrites only the host architecture's hash and reports the other as stale.
- `tools update` downloads each new tool once to hash it and `tools sync`
  downloads it again.

- If the supervisor dies between creating a Forgejo runner and deleting it, that
  runner stays in Forgejo until `cleanup` or the next `run` startup deletes it (matched by ephemeral, `forgejo.name` and
  the description; DESIGN.md §16.6). Hosts at one scope must have distinct `forgejo.name` values.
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
