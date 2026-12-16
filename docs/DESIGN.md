# Design Spec: Sandboxed Forgejo Runner on Windows (`sbx-runner`)

Status: Draft v0.4 — 2026-12-15 (maintainer answers and `wsb` field notes folded in, see §12, §14)
Audience: the maintainer of this repo (implementation spec)

## 1. Goal

Run Forgejo Actions jobs on a Windows host so that every job executes inside a
disposable Windows Sandbox. When the job finishes, the sandbox is destroyed and
nothing the job did survives. The host is never exposed to job code.

Requirements:

- R1. Operators register and manage it **like a normal Forgejo runner**: runner
  appears in Forgejo's admin/org/repo runner list, jobs target it by label
  (e.g. `runs-on: windows-latest`), logs stream live in the Forgejo UI.
- R2. **One job per sandbox.** Fresh sandbox per job, destroyed afterwards.
- R3. The host is isolated from job code: no host filesystem access beyond
  explicitly mapped folders, no host credentials in the guest beyond a
  single-use runner credential.
- R4. Unattended: survives reboots, recovers from stuck/crashed sandboxes.
- R5. Reuse the upstream runner unmodified if at all possible.

Non-goals: Docker/container actions inside the sandbox (no Docker in Windows
Sandbox), concurrent jobs on one host (see §4.2), Linux/macOS guests.

## 2. Research findings

### 2.1 Existing pieces in this repo

`.reference/` today: `config.yml` (labels
`windows-latest:host`, `gpu:host`; `host.workdir_parent: Q:\forgejo-runner\working`;
connection `bit13` -> `https://git.bit13.com/` with templated uuid/token),
`install.ps1` (uses `xget` to install `Crown0815/Forgejo-runner-windows-builder`
and `shanselman/sandbox-mcp` into `C:\forgejo\bin`), `firewall-rules.ps1`, and a
boot-triggered scheduled task running `forgejo-runner daemon`.


### 2.2 Crown0815/Forgejo-runner-windows-builder

A **build pipeline, not a fork**. It checks out an official runner tag from
`code.forgejo.org/forgejo/runner`, applies `patches/Windows/*.patch` (only
touches a test file, `act/container/docker/cli_test.go`), cross-compiles
(`windows/amd64|386|arm64`) and publishes GitHub releases. Binaries are
functionally the upstream runner. **Conclusion: we get the runner binary from
here (or build upstream ourselves); nothing to fork.**

### 2.3 shanselman/sandbox-mcp

Node.js / PowerShell tool for AI agents to drive Windows Sandbox. Useful as a
**reference for how to drive `wsb.exe`**, not as a dependency:

- Does not use `.wsb` files. Boots with `wsb start --config "<xml>"`, then
  `wsb share` (mapped folders, RO/RW), `wsb connect`, `wsb exec -r
  ExistingLogin|System -c <cmd>`, `wsb list`, `wsb ip`, `wsb stop`; all with
  `--raw` for JSON output.
- Enforces single-sandbox (`wsb list` non-empty -> refuse).
- Requires Win11 build >= 26100 (24H2), Pro/Enterprise/Education (not Home or
  Server), virtualization enabled, feature `Containers-DisposableClientVM`,
  and an interactive user session for `wsb connect`/desktop actions.
- Timings it uses: boot <= 120 s, user logon <= 90 s.
- Detects exit by polling `wsb list` for the sandbox id.
- Guest control channel (TCP agent / shared-folder mailbox) is its own
  invention; **we do not need one** (§3).

Not verified (not read): `src/server.js`, `agent/agent.ps1`, behaviour of
`wsb` under a non-interactive/service session.

### 2.4 Upstream runner capabilities (verified in `forgejo/runner` main, module `/v13`, Go 1.26)

| Capability | Finding | Use |
|---|---|---|
| `one-job` subcommand | Exists (`internal/app/cmd/job.go`). Fetches exactly one task, runs it, exits. Flags: `--wait`, `--url`, `--uuid`, `--token-url`, `--label`, `--fetch-interval`, `--handle` (Forgejo >= 15). Exit code 2 = no task received, 1 = error. | **Core primitive.** |
| Ephemeral registration | `register --ephemeral`: Forgejo deletes the runner after one job. Requires **Forgejo >= 15**. | Single-use credential per sandbox. |
| Non-interactive register | `register --no-interactive --instance --token --name --labels`. Marked deprecated in favour of `server.connections` in config. | Fallback. |
| `host` backend | Runs steps directly on the machine; default shell `pwsh` (falls back to `powershell`) on Windows. | Inside the sandbox, "host" == the sandbox. |
| Pluggable backends | In-tree: docker, host, lxc, plugin (gRPC, `act/plugin/proto/v1alpha`). | Only needed for the fork-style alternative (§9). |
| Server protocol | connect-rpc + `code.forgejo.org/forgejo/actions-proto`. | Only needed for the fully homegrown alternative (§9). |
| Windows support | Not officially supported upstream (README: Linux-kernel OSes); host mode works in practice (today's setup). | Risk, already accepted. |

Not verified: Forgejo server version in use (need >= 15 for ephemeral and
`--handle`); whether `one-job` honours `runner.capacity`; the plugin loader.

## 3. Decision

**No fork of the runner and no reimplementation of the protocol.** Build a small
Go host supervisor, `sbx-runner`, that treats the upstream `forgejo-runner
one-job` as a black box executed *inside* a Windows Sandbox.

Why this works: the guest runner talks to Forgejo directly over the network
(job fetch, live logs, results, cache). The host therefore needs **no job-level
IPC** — it only boots the sandbox, hands it a credential and a bootstrap, and
waits for it to disappear. This is the smallest design that satisfies R1–R5.

Rejected alternatives are in §9.

## 4. Architecture

```
┌──────────────────────────── Windows host ─────────────────────────────┐
│  sbx-runner (Go; Scheduled Task as dedicated local user, D2/D6)    │
│   ├─ config loader (sbx-runner.yml)                                   │
│   ├─ registrar    -> Forgejo API: mint ephemeral runner per cycle     │
│   ├─ sandbox mgr  -> wsb.exe start/share/exec/list/stop               │
│   ├─ supervisor   -> lifecycle loop, timeouts, cleanup, backoff       │
│   └─ obs          -> structured logs, health file, Windows event log  │
│                                                                       │
│   host folders (per cycle, under %ProgramData%\sbx-runner\runs\<id>): │
│     tools\   (RO, shared toolchain, git/node/pwsh/forgejo-runner)     │
│     in\      (RO, config.yml, token file, bootstrap.ps1)              │
│     out\     (RW, status.json, bootstrap log)   <- only RW mapping    │
│     cache\   (optional RW, persistent package/action cache)           │
└───────────────────────────────┬───────────────────────────────────────┘
                                │ wsb (Hyper-V isolated)
┌───────────────────────────────▼───────────────────────────────────────┐
│ Windows Sandbox (fresh, destroyed after job)                          │
│   bootstrap.ps1 -> forgejo-runner one-job --wait (labels: host)       │
│   job workdir on guest-local disk (C:\work), never on a share         │
│   forgejo-runner <──https──> Forgejo (logs, results, cache)           │
└───────────────────────────────────────────────────────────────────────┘
```

### 4.1 Cycle (state machine)

```
IDLE -> REGISTER -> BOOT -> WAIT_JOB/RUN -> TEARDOWN -> (back to IDLE)
                      \________ any failure -> TEARDOWN(force) -> BACKOFF
```

1. **REGISTER**: obtain a fresh single-use runner identity (§5).
2. **BOOT**: create run dir and **grant `SYSTEM` (S-1-5-18) access** to it
   (Read/Execute on `tools\`, `in\`; Modify on `out\`; see §14, F4), write
   `in\` files, render the config XML (restrictive; `MappedFolders` declared
   in it, see §14, F5), `wsb start --config <xml|file>`, wait for `wsb list`
   to show the id, then probe readiness with
   `wsb exec -r System -c "cmd /c exit 0"` (boot timeout 120 s; retry with
   backoff, because `vmcompute` may not be ready right after host boot, F3).
   **No `wsb connect` and no `-r ExistingLogin`** (D2).
3. **RUN**: the host runs a **single blocking** `wsb exec --id <id> -r System
   -d C:\sbx -c "powershell -ExecutionPolicy Bypass -File C:\sbx\in\bootstrap.ps1"`
   under a supervisor deadline. Bootstrap runs `forgejo-runner one-job --wait`
   and exits with its exit code; `wsb exec` returns it (F6). Between boot and
   job pick-up the sandbox is idle, registered and online in Forgejo. `wsb
   exec` does **not** stream stdout, so diagnostics go to `out\bootstrap.log`
   and `out\runner.log` and the host tails them; job logs stream to Forgejo
   directly over HTTPS as today.
4. **TEARDOWN**: when `wsb exec` returns (or the deadline/`max_idle` hits)
   the host always runs `wsb stop --id`, confirms `wsb list` is empty, reads
   `out\status.json` and the logs, then deletes the run dir. No in-guest
   `shutdown` is needed. Ephemeral runner is already deleted by Forgejo (the
   host deletes it via API if it is still present).
5. Loop immediately; next sandbox boots while the last result is already
   reported to Forgejo.

Runner shows **online** except for the boot gap between cycles (~20–60 s,
measure). Jobs queued in that gap wait; they are not lost.

### 4.2 Concurrency

Windows Sandbox allows **one instance per host**, so capacity is 1 job at a
time per host. This is a platform limit, not a design choice. Scale by adding
hosts, or move to the Hyper-V backend (§9, option C) behind the same
`SandboxDriver` interface (§6) if concurrency is required.

### 4.3 Idle behaviour

An idle sandbox that holds a registration is a live credential waiting for a
job. Cap idle lifetime (`max_idle: 30m`): on expiry, tear down and re-register.
This bounds credential exposure and avoids stale guests.
Because the host's `wsb exec` call blocks (§4.1 step 3), the supervisor
enforces two deadlines: `max_idle` until a job is picked up (detected via the
runner log in `out\\` or Forgejo's API), and `job_timeout` (match
`runner.timeout`, 3 h today) once it is. On either expiry it kills the
`wsb exec` process and runs the teardown (`wsb stop`).

## 5. Registration and credentials ("behave like registering a runner today")

Operator experience:

```
sbx-runner register --instance https://git.bit13.com --token <reg-token> \
                    --labels windows-latest,gpu --name <host>-sbx
sbx-runner install-task --user .\\sbx-runner   # Scheduled Task, §14 checklist (prompts for password)
sbx-runner run                  # or let the task start it
```

`register` stores a Forgejo **API token** (DPAPI-protected, machine scope) in
`%ProgramData%\sbx-runner\credentials\` and validates reachability, the Forgejo
version, and that the token can create and delete runners at the configured
scope (see [configuration.md](configuration.md)). It is an API token rather than
a registration token because the runner API takes one (§14.2).
Labels and name come from `sbx-runner.yml`, mirroring `runner.labels` in the
existing `config.yml` (labels are always `:host` *inside* the guest; the
user-facing label names are unchanged so workflows need no edits).

Per cycle, the host registers a **new ephemeral runner** with the Forgejo API
(`POST .../actions/runners` with `ephemeral: true`, which returns the runner's
id, uuid and token) and passes only the uuid and token into the sandbox.
Nothing on the host needs the `forgejo-runner` binary. Benefits:

- The long-lived API token **never enters the guest**.
- A job that exfiltrates the guest token can run at most the one job
  Forgejo already assigned; the runner is deleted after that job.
- No stale runners accumulate in the Forgejo UI.

Requirement: Forgejo >= 15 (confirmed: server is v17+, decision D1). No
long-lived-token fallback is planned.

Guest credential delivery: token file in `in\` (RO share), referenced by
`--token-url file:...` in the guest `config.yml`; nothing on the command line
or in environment variables.

## 6. Components (Go)

Single module, `cmd/sbx-runner`, internal packages:

| Package | Responsibility |
|---|---|
| `internal/config` | Load `sbx-runner.yml`; validate; defaults. |
| `internal/forgejo` | API client: version check, ephemeral runner creation and deletion (§14.2). |
| `internal/credential` | DPAPI machine-scope secret store for the API token. |
| `internal/winacl` | Host file permissions through `icacls`. |
| `internal/sandbox` | `SandboxDriver` interface + `wsb` implementation. |
| `internal/supervisor` | State machine in §4.1, timeouts, backoff, signals. |
| `internal/provision` | Build run dir, render guest `config.yml`, `bootstrap.ps1`, toolchain share layout, `tools.yml` manifest download + SHA-256 verify (§8.1). |
| `internal/doctor` | Host readiness checks behind `sbx-runner doctor`, plus the opt-in `--smoke` sandbox boot. |
| `internal/health` | Health file, Windows Event Log, optional local HTTP `/healthz`. |
| `cmd/sbx-runner` | CLI: `register`, `tools` (`init`, `edit`, `path`, `list`, `sync`, `update`, `diff`), `run`, `cleanup`, `doctor` (built); `schedule` and `service` (planned, §15), `status` (not built). |

```go
type SandboxDriver interface {
    Preflight(ctx context.Context) error                 // edition, build, feature, virt
    Start(ctx context.Context, spec Spec) (Handle, error) // boot + shares + logon + launch
    Alive(ctx context.Context, h Handle) (bool, error)
    Stop(ctx context.Context, h Handle) error            // idempotent, forceful
}
```

The driver wraps `wsb.exe` via `os/exec` with `--raw` JSON parsing; the `wsb`
sequence and timeouts are taken from sandbox-mcp's `core.js`. Keeping this
behind an interface isolates us from `wsb` quirks and enables a Hyper-V driver.

`sbx-runner doctor` checks: Windows build >= 26100 and edition, feature
`Containers-DisposableClientVM`, virtualization, `wsb.exe` present and runnable by the
service account, `wsb exec -r System` smoke test, toolchain share populated, Forgejo reachable and >= 15,
free disk on `Q:`.

## 7. Isolation and security model

| Concern | Control |
|---|---|
| Host FS | Only mapped folders. `tools\`, `in\` read-only; `out\` RW but contains only status/logs; **no job workspace on a share**. Mappings via `wsb share` with RO default. |
| Clipboard, printer, audio, video | Disabled in config XML (as sandbox-mcp does). |
| Host network | Guest is NAT'd behind a virtual switch and **can reach the host LAN by default** (F7). Default policy: bootstrap applies guest firewall rules **before** starting the runner, in this order: allow Forgejo (`git.bit13.com`, which may be an RFC1918 address) and cache/package endpoints, then block RFC1918, link-local and the NAT gateway/host. Setting is per-label/per-config (`network: nat | restricted`). Guest admin can undo guest firewall rules, so treat as defence-in-depth, not a boundary. |
| Credentials | Ephemeral runner token only (§5). Secrets from Forgejo are delivered to the job by Forgejo as today; same trust as any runner. |
| Persistence | None; guest disk discarded. Only the optional `cache\` share persists — treat as untrusted (key by repo, no executables auto-run from it). |
| Share abuse | Guest admin can read RO shares: nothing sensitive may be placed in `tools\`/`in\` besides the single-use token. |
| Platform | Windows Sandbox is a lightweight Hyper-V VM; Microsoft does not claim it as a hard security boundary for malware. Acceptable for CI of trusted-ish repos; **do not** use for untrusted fork PRs without further review. |
| Host service account | Runs as a dedicated local service account, no login session needed (D2); least privilege that lets `wsb` run (§13 item 4, spike 1/2). |

## 8. Guest environment and bootstrap

The sandbox starts as a clean Windows 11 image, so everything a workflow needs
must be provided:

- **Toolchain share** (`tools\`, RO, prepared by `sbx-runner tools sync`):
  `forgejo-runner.exe` (from the builder repo release, pinned + hash-checked),
  `git`, `pwsh`, Node LTS (needed by JS actions such as `actions/checkout`),
  plus job-specific SDKs per label set. Prefer portable/zip installs that run
  from the share or are copied to `C:\tools` at boot.
- `bootstrap.ps1` (rendered per cycle): copy tools to local disk, set PATH,
  apply firewall policy, install the CA cert for the internal Forgejo if
  needed (`git.bit13.com` TLS), write `C:\work`, run
  `forgejo-runner one-job --wait -c C:\sbx\in\config.yml`, write
  `out\status.json` (exit code, `bootstrap_seconds`) and exit with the
  runner's exit code; the host then stops the sandbox (§4.1).
- Guest `config.yml` (rendered from the existing one): `host.workdir_parent:
  C:\work`, `labels: [windows-latest:host, gpu:host]`, `cache.dir` on the cache
  share or local, `server.connections` with `token_url`, `shutdown_timeout`.
- **GPU label**: out of scope (decision D4); `gpu` stays on the existing
  non-sandboxed runner. Only `windows-latest` is registered here.
- No Docker, no container actions, no Windows Store apps in the guest.

### 8.1 Tool provisioning (two tiers)

Decision D5: the guest gets a **preset baseline** installed by bootstrap, and
workflows can **install anything else themselves** at job time. The preset
list is not defined yet, so the mechanism is data-driven: adding a tool is a
manifest edit, not a code change.

**Tier 1 — preset tools (host-managed, via manifest)**

- `tools.yml` on the host declares the baseline. Each entry has: `name`,
  `version`, `source` (URL or local file), `sha256`, `kind` (`zip` | `msi` |
  `exe` | `script`), `install` (args or a PowerShell snippet), `path_add`
  (directories to put on PATH), and `profiles` (which label profiles need it).
- `sbx-runner tools sync` downloads each source once, **verifies the
  SHA-256**, and stores it in a host `toolcache\` folder (never re-downloaded
  per job). That folder is mapped **read-only** into the guest as `tools\`.
- Bootstrap installs the baseline from `tools\` to local guest disk before
  starting the runner. Prefer `zip`/portable kinds (extract + PATH, seconds)
  over `msi`/`exe` (slow, reboots). Installs are idempotent and logged to
  `out\bootstrap.log`.
- **Profiles**: a profile is a named subset of the manifest (for example
  `base`, `dotnet`, `signing`). The label-to-profile mapping lives in
  `sbx-runner.yml`, so a lean `windows-latest` boots fast while heavier labels
  can pull more. Only labels registered on this runner are served; Forgejo
  routes by `runs-on`, so one sandbox serves one profile per cycle (the
  supervisor registers the profile's labels for that cycle).
- Minimum baseline we already know is needed: `forgejo-runner`, `git`,
  `pwsh`, Node LTS (JS actions such as `actions/checkout`). Everything else
  is TBD (Q6) and goes into `tools.yml` as decided.
- **Signing tools / secrets**: certificates and signing keys must **not** be
  baked into `tools\`. Deliver them as Forgejo secrets at job time (or an
  external signer); the guest share is readable by guest admin (§7).

- **Where the files come from (D8).** An entry names one source: a URL or path,
  a winget package id, or a GitHub repo for xget. winget and xget run on the
  **host** during `tools sync` and fill the same hash-verified cache; the guest
  never runs them (no winget in Windows Sandbox). The shipped defaults are
  embedded in the binary and pinned; `tools init` writes them, `tools update`
  re-pins winget/xget entries after confirmation, and `tools diff` shows how a
  file differs from a newer release's defaults. See [tools.md](tools.md).
  winget is a Windows 11 component and only checked for (`doctor`). xget is a
  **host tool** that sbx-runner pins and installs itself into `<data_dir>\bin`
  (archive and executable SHA-256 in the binary, re-verified before every run;
  `PATH` is ignored; `SBX_RUNNER_XGET` is the explicit override). It is never
  copied into a sandbox.

**Tier 2 — workflow-installed tools (job time)**

Workflows install what they need with normal means: `actions/setup-*`
actions, `choco`/`scoop` (bootstrapped as part of the baseline if wanted),
direct downloads, `pip`/`npm`/`dotnet tool`. Constraints and mitigations:

- Windows Sandbox has **no winget or Microsoft Store**; document this so
  workflow authors don't reach for them.
- Everything installed at job time is **lost with the sandbox**, so every job
  repeats the download. To keep that fast, map an optional persistent,
  host-side **download cache** (`cache\`, RW, §4) and point package managers
  and `actions/cache`-style tooling at it (`npm_config_cache`,
  `NUGET_PACKAGES`, `CHOCO_CACHE`, `PIP_CACHE_DIR`, `RUNNER_TOOL_CACHE`). Treat
  it as **untrusted** (a job can poison it): key by repo, never execute
  installers directly from it without re-verifying hashes, and allow
  `sbx-runner cleanup --cache` to wipe it.
- Installs requiring a **reboot** are not supported (a reboot ends the
  sandbox). Workflows needing that must move the tool into Tier 1.
- Guest user is an administrator in Windows Sandbox, so MSI/EXE installs work
  without elevation prompts. Needs egress to package sources; the network
  policy (§7) must allow-list them (`network: nat` default allows internet).
- Promotion path: when several workflows install the same tool at job time,
  move it into `tools.yml` (Tier 1) to cut per-job time.

**Boot-time budget**: the more Tier 1 tools, the longer the offline gap
(§4.1). Track `bootstrap_seconds` in `status.json` and set a target (initial
proposal: baseline bootstrap <= 60 s on top of sandbox boot). If it is
exceeded, the answer is more portable-zip tools or a Hyper-V golden image
(§9 option C), not slower jobs.

### 8.2 Consequences of running the guest as SYSTEM

`-r System` means `bootstrap.ps1`, `forgejo-runner` and therefore all `host`
backend steps run as `NT AUTHORITY\SYSTEM`, not as the auto-signed-in
`WDAGUtilityAccount`. Plan for it:

- **No user profile/HKCU/desktop.** `USERPROFILE`, `HOME`, `APPDATA`, `TEMP`
  resolve to the SYSTEM profile (`C:\Windows\System32\config\systemprofile`).
  Bootstrap sets `HOME`, `RUNNER_TOOL_CACHE`, `TEMP`, `npm_config_cache`, etc.
  explicitly to `C:\work\...` and the runner config sets
  `host.workdir_parent: C:\work`.
- **git `safe.directory`**: set `git config --system safe.directory '*'`
  in bootstrap (guest is single-use, so acceptable).
- **No GUI/UI automation, no per-user installers** (MSIX, user-scope
  installers, Store apps). Use machine-scope/portable installs. Tools that
  insist on a logged-in user need a Tier 1 workaround or are unsupported.
- **Services/drivers** can be installed (SYSTEM), which is a feature for
  signing/driver tests but a larger blast radius *inside* the guest; this is
  acceptable because the guest is destroyed, but reinforces Q7.
- Because it is not the interactive session, anything relying on the desktop
  (Smart App Control prompts, UAC) must be handled in bootstrap. If SAC hangs
  new executables, disable it in the guest as sandbox-mcp does (spike 6).

## 9. Alternatives considered

| Option | Description | Verdict |
|---|---|---|
| **A. Supervisor + upstream `one-job` in guest (this spec)** | See above. | **Chosen.** No fork, no protocol work, smallest surface. |
| B. Fork runner, add a `sandbox` backend (or gRPC *plugin* backend) | Daemon stays on host; each job's steps exec'd in sandbox via the `ExecutionsEnvironment` interface (~20 methods) or `act/plugin` gRPC. | Heavier: tracks upstream churn (runner is on v13 and moves fast), per-step guest IPC, Windows path/shell mapping. Revisit only if we need the runner permanently online during the boot gap or want one runner daemon to manage several sandboxes. The plugin route avoids a source fork and is the preferred way to do B. |
| C. Hyper-V VM + checkpoint revert (same supervisor, different driver) | Pre-baked golden image, differencing disks, can run N in parallel, headless, works as a service, includes pre-installed toolchains (faster start). | Best scalability path; costs image maintenance. Our `SandboxDriver` interface keeps this open. Recommended if spike 1 (§10, D2) shows Windows Sandbox is unworkable unattended. |
| D. Fully homegrown Go runner (connect-rpc + `actions-proto`, own step executor) | Reimplement the runner. | Rejected: reimplements `act` (expression eval, actions resolution, caching, logs) for no benefit. |

## 10. Risks / items to verify before building (Phase 0 spikes)

1. **Headless host operation (largest remaining risk).** Field notes (§14)
   say a Scheduled Task as a dedicated local user, "run whether user is
   logged on or not", can run `wsb start/exec/stop` with no login. Prove it
   on the real host: reboot, no one logged in, the task starts, sandbox boots,
   `wsb exec -r System` runs, `wsb stop` cleans up, and nothing hangs in
   Session 0. Test both launchers: Scheduled Task and a Windows service under
   the same dedicated user (D6). Also confirm `LocalSystem` really fails (F1)
   so we can document why. If it fails, fall back to option C (Hyper-V).
2. Rights the task account needs for `wsb.exe` (administrator vs Hyper-V
   Administrators vs plain user; "highest privileges" needed or not), and
   the **first-run initialization** (F2): after enabling the feature, log
   in once as the task account (or run `wsb start` once) and check for
   `sandbox_setup_incomplete`; document and, if possible, script it.
3. `one-job --wait` semantics: confirm it blocks until a job exists and
   exits with the job's result; confirm `--handle` use on Forgejo >= 15.
   *Answered from upstream source (§14.2): it does not exit with the job's
   result, and `--handle` is not needed.*
4. Boot-to-ready time and the offline gap between jobs; measure `wsb start`
   to runner-online.
5. `wsb exec` semantics: confirm it blocks until the guest process exits,
   returns that exit code, honours `-d` (working dir), and what happens on
   host-side timeout/kill; confirm `wsb stop` after exec leaves `wsb list`
   empty and a new `wsb start` works immediately (sandbox-mcp waits ~3 s).
   Also confirm whether `wsb start --config` takes a file path, an inline
   XML string (sandbox-mcp), or both, and whether `MappedFolders` in the
   config works headless versus `wsb share` (F5).
9. **SYSTEM ACL on shares** (F4): confirm the `0x80070005` failure without
   SYSTEM read access, and that per-run dirs inherit the right ACLs.
6. Windows Defender / Smart App Control in guest (sandbox-mcp disables Smart
   App Control when offline to avoid ~2 min hangs per new executable).
7. Large artifacts/caches: guest disk size, `cache\` share throughput
   (sandbox-mcp notes directory listing via shares is slow).
8. Forgejo server version (>= 15) and whether Forgejo exposes an API to mint
   ephemeral runners without shelling out to `forgejo-runner register`.
   *Answered (§14.2): v17.0.3, and yes, the API exists.*

## 11. Delivery plan

- **Phase 0 — Spikes** (1–2 days): items 1, 2, 3, 5, 9 above using hand-written
  PowerShell + `wsb`; go/no-go on Windows Sandbox vs Hyper-V.
- **Phase 1 — MVP**: `sandbox` driver, `provision`, supervisor loop, `register`
  and `run` commands, ephemeral registration, logs. One label, manual
  start.
- **Phase 2 — Production**: ephemeral registration, Scheduled Task install
  (`install-task`, §14 checklist, as the §13 account), `doctor`, health, cleanup of orphaned run dirs/sandboxes
  at startup, backoff, network policy, pinned toolchain provisioning, updating
  `install.ps1` and `config.yml` templates in this repo.
- **Phase 3 — Hardening/Scale**: cache share, metrics, Hyper-V driver.

Repo changes at Phase 2: replace `xget install shanselman/sandbox-mcp` (not
needed at runtime) in `install.ps1` with the `sbx-runner` binary; keep the
builder-repo runner binary as the pinned guest runner.

## 12. Decisions and open questions

Answered by the maintainer (2026-12-14):

- D1. Forgejo at `git.bit13.com` is **v17+**: ephemeral registration and
  `one-job --handle` are available. The long-lived-token fallback in §5 is
  **dropped** from scope.
- D2. **Use `wsb exec -r System`, never `-r ExistingLogin`/`wsb connect`.**
  The guest then runs headless with no interactive session, on the host too.
  If a specific host user is needed to launch `sbx-runner`, that is acceptable
  provided it is documented (§13). Consequence: bootstrap and the runner run
  as **SYSTEM** in the guest, not `WDAGUtilityAccount` (§8.2).
- D6. **Host launcher: Scheduled Task by default; a Windows service is a
  supported alternative.** Either way it must run as a dedicated local
  (non-SYSTEM, non-NetworkService) user. Task: "Run whether user is logged on
  or not", stored password (§14, F3). Service: "Log On As" the same user with
  the "Log on as a service" right. A `LocalSystem` service is reported to
  fail with `wsb start` (§14, F1). The task is the **simplest default**
  (no service wrapper code, built-in restart/trigger settings); the service
  option buys native service-control, recovery actions and event logging at
  the cost of Go service plumbing (`golang.org/x/sys/windows/svc`). The
  supervisor is written as a plain `run` loop with a thin launcher so both
  modes share all code; `install-task` ships first, `install-service` is a
  later add-on. Phase 0 spike 1 tests both modes so we can document the
  difference.
- D7. Directory: `forgejo/runner/windows/` stays separate from
  `forgejo/runners/windows-latest/` (no merge). The old runner continues to
  serve `gpu`.
- D3. **One concurrent job per host is acceptable.** Windows Sandbox's
  single-instance limit (§4.2) is therefore not a blocker.
- D4. **`gpu` jobs stay out of the sandbox.** The `gpu` label remains on the
  existing non-sandboxed runner; the sandboxed runner registers only
  `windows-latest`. Removes §8's GPU caveat from v1 scope.

- D5. Tooling: preset baseline via a data-driven manifest (Tier 1) plus
  workflow-installed tools at job time (Tier 2), see §8.1. The preset list is
  **not yet defined**; it will be filled into `tools.yml` incrementally.

Still open:

- Q6. Which tools go in the first preset baseline beyond `forgejo-runner`,
  `git`, `pwsh`, Node LTS? Not blocking; start with those four.
- Q7. **Untrusted code (fork PRs): undecided.** Until decided, the safe
  default is: the sandboxed runner is registered only at a scope (org/repo)
  where fork PRs from outside contributors are disabled or require manual
  approval in Forgejo. Treat the sandbox as protection against *accidents and
  compromised dependencies*, not against a determined attacker (§7, Platform
  row). If fork PRs are later required, revisit with the Hyper-V driver
  and a stricter network policy.

## 13. Host system requirements (to document at implementation time)

Collected so the system setup can be written up when this is built. Items
marked (verify) are not confirmed and are covered by Phase 0 spikes.

1. **OS**: Windows 11 Pro/Enterprise/Education, build >= 26100 (24H2) so the
   `wsb.exe` CLI exists. Not Home, not Server.
2. **Virtualization**: enabled in firmware; if the host is itself a VM,
   nested virtualization exposed (`Set-VMProcessor -ExposeVirtualizationExtensions $true`).
3. **Windows feature**: `Enable-WindowsOptionalFeature -Online -FeatureName
   Containers-DisposableClientVM -All`, then reboot. Open Windows Sandbox once
   so `wsb.exe` is installed (verify whether needed headless).
4. **Task account for `sbx-runner`** (D6): a dedicated **local user** (not
   `SYSTEM`, not `NetworkService`; not a domain admin). No interactive login
   needed afterwards, but see F2 for the one-time initialization. Needs the
   "Log on as a batch job" right, and whatever rights `wsb.exe` requires
   (verify: administrator or Hyper-V Administrators; spike 2). Its password
   is stored in the task, so manage/rotate it as a secret.
5. **Run mechanism** (D6): Scheduled Task per the §14 checklist (default), or
   a Windows service logging on as the same dedicated user. Replaces
   today's `S-1-5-20` task for the sandboxed runner only. `sbx-runner` itself loops (cycle per §4.1), so the
   task only needs to start it and keep exactly one instance; failures
   restart the task. `sbx-runner cleanup` on start stops orphaned sandboxes
   (single instance rule).
6. **Folders** (ACL'd to the service account only): `%ProgramData%\sbx-runner\`
   (config, DPAPI-protected registration token, `runs\`, `toolcache\`, `cache\`)
   and the existing working volume (`Q:\forgejo-runner\...` today). Registration
   token ACL must exclude other users (use machine-scope DPAPI plus ACL, since
   the task user is non-interactive). **Also grant `SYSTEM` read access** to
   every folder mapped into the sandbox (§14, F4).
7. **Network/firewall**: outbound from host to `git.bit13.com` (registration);
   guest egress via the sandbox NAT to Forgejo and package sources. Update
   `firewall-rules.ps1` for the `sbx-runner` binary instead of the old runner path.
8. **Binaries**: `sbx-runner.exe`, pinned `forgejo-runner.exe` (from the
   builder repo release), tool installers per `tools.yml`.
9. **One sandbox per host**: nothing else on the host may use Windows Sandbox
   concurrently (including a developer opening it manually).
10. **Forgejo**: v17+ (confirmed). Registration token with scope matching the
    chosen org/repo (see Q7).
11. **Host sizing**: sandbox RAM/CPU set in the config XML (`MemoryInMB`);
    reserve host headroom accordingly; disk for `toolcache\` and `cache\`.

## 14. `wsb` field notes (maintainer-supplied, unverified) and design impact

These notes were supplied by the maintainer from outside sources and have
**not** been verified by us. They drive the design but every item must be
confirmed in Phase 0 (§10). F-numbers are referenced above.

- **F1. Host context.** `wsb start` reportedly fails under `LocalSystem`
  (sessions are tied to a user security context). A Scheduled Task as a real
  local user, "run whether logged on or not", works headless via the Host
  Compute Service; the older `WindowsSandbox.exe` GUI would hang in Session 0,
  so we only ever use `wsb.exe`. -> D6, §13 items 4-5.
- **F2. First-run initialization.** The first sandbox start per user profile
  may perform base-image setup (`sandbox_setup_incomplete`). Log in once as
  the task account (or run `wsb start` once) before enabling the task.
  `doctor` must detect and report this state. -> spike 2.
- **F3. Task settings checklist** (also what `install-task` configures):
  - General: dedicated local user; **Run whether user is logged on or not**;
    **do not** tick "Do not store password"; "Run with highest privileges"
    if the account or `wsb` needs it (e.g. firewall, restricted dirs).
  - Trigger: **At startup, delayed 30 s** so `vmcompute` and networking are
    up; `sbx-runner` also retries `wsb start` with backoff.
  - Settings: **untick "Stop the task if it runs longer than 3 days"**;
    "If the task is already running" = **Do not start a new instance**.
- **F4. SYSTEM must read mapped folders.** Windows Sandbox mounts
  `MappedFolders` using the host `SYSTEM` account (S-1-5-18). Missing
  Read/Execute gives `0x80070005` at `wsb start`. Provisioning must set ACLs
  on `tools\`, `in\`, `out\`, `cache\` and every per-run dir.
  *Not reproduced in an interactive session; see [wsb-findings.md](wsb-findings.md).
  The provisioner sets the ACLs anyway.*
- **F5. Config form.** Field notes use a `.wsb` file path with
  `<MappedFolders>`, `<VGpu>Disable`, `<Networking>Enable`,
  `<ClipboardRedirection>Disable`, `<AudioInput>/<VideoInput>Disable`,
  `<MemoryInMB>`; sandbox-mcp instead passes inline XML and maps with
  `wsb share`. We render a **per-cycle restrictive config** (read-only maps
  except `out\` and `cache\`) and use `MappedFolders` in it if it works
  headless, else `wsb share`. Use the documented element casing (`VGpu`).
- **F6. `wsb exec`.** Returns the process exit code on completion; no
  stdout/stderr streaming; `-d` sets the working directory. We use it as the
  blocking "run the job" call (§4.1 step 3) and log to `out\`.
- **F7. Networking.** With networking enabled the guest sits behind a virtual
  NAT and can reach the LAN (including Forgejo); block private ranges via
  guest firewall rules in bootstrap, after allow-listing Forgejo. Guest admin
  can undo this: defence-in-depth only (§7).
- **F8. One-job mode.** The notes mention `one-job` or `daemon --once`;
  we verified `one-job` upstream, and `daemon --once` was not seen; use
  `one-job`.


### 14.1 Observed `wsb` behaviour

Verified on wsb 0.8.114.0 (2026-12-14). Full results, exit codes and open
questions are in [wsb-findings.md](wsb-findings.md). Summary: `wsb exec`
returns the guest exit code only in its JSON output, because `wsb.exe` itself
exits 0 whatever the guest returned; killing the host-side `exec` does not
stop the guest process; and `wsb start` takes an XML string.
`internal/sandbox/wsb.go` implements this.


### 14.2 Findings from the Forgejo API and upstream runner (verified 2026-12-15)

Read from `https://git.bit13.com/swagger.v1.json` (Forgejo 17.0.3) and from
the upstream runner source on `code.forgejo.org/forgejo/runner` (main).

- **Runners are created with an API token, not a registration token.**
  `POST /api/v1/admin/actions/runners`, `/orgs/{org}/actions/runners`,
  `/repos/{owner}/{repo}/actions/runners` and `/user/actions/runners` take
  `{"name", "description", "ephemeral"}` and return `{"id", "uuid", "token"}`.
  `DELETE` on `.../runners/{id}` removes one. The registration-token endpoints
  are deprecated since Forgejo 15. The same token therefore serves registration
  and cleanup, and the host does not need `forgejo-runner` at all. The cost is a
  more powerful credential than a registration token, which is why the scope
  (instance, org or repo) should be as narrow as the jobs allow.
- **`one-job` does not return the job's result.** After `--wait` fetches a task
  and runs it, `Poll()` returns nil, so the process exits 0 whether the job
  passed or failed (exit 2 only when there is no task and `--wait` is off).
  Success or failure is only visible in Forgejo. The supervisor therefore never
  treats the exit code as the job outcome.
- **Job pick-up is logged**: `single task poller successfully fetched one task
  from <url>`. Upstream log text is not a stable interface, so `bootstrap.ps1`
  is the only place that matches it, and it tells the host by creating
  `out\job-started`. If the wording changes, that one match changes.
- **Credentials**: `server.connections.<name>` takes `url`, `uuid` and either
  `token` or `token_url`. `token_url` supports `file:` URLs. The runner refuses
  a connection given both in the config file and on the command line, so the
  rendered `config.yml` carries the connection and `one-job` is run with only
  `-c`. The token path is written as `file:///C:/sbx/in/token`. The
  end-to-end test checks that the file is readable by the guest SYSTEM account
  but cannot run the real runner, so the URL form itself is **unverified**
  against upstream's file-URL parsing on Windows.
- `--handle` asks for a specific job attempt (Forgejo 15 and newer) and is not
  used: the sandbox takes whatever job Forgejo assigns it.
- **Labels are not set by registration, and `one-job` does not declare them**
  (verified 2026-12-15 against upstream `job.go`, and live). The API's create
  request has no labels field, and `daemon` is the only command that calls the
  runner protocol's `Declare`. An API-created runner therefore shows in Forgejo
  with **no labels** and no job's `runs-on` matches it. `sbx-runner` declares
  the configured labels itself, right after creating the runner, with a Connect
  JSON POST to `/api/actions/runner.v1.RunnerService/Declare` authenticated by
  the runner's own uuid and token (the API token is not sent). A failed declare
  deletes the runner and fails the cycle. Live check: the runner then reads
  `labels: ["windows-latest"]`, `status: idle`.
- **Runner online time.** Declaring labels makes the runner appear online at
  registration, but nothing polls for jobs until bootstrap has installed the
  tools and started `one-job`. With the default tools that was about 160 s, of
  which Node's MSI took 135 s; Node is now a zip (6.5 s) and a runner polls about 38 s after registering, inside the §8.1 60 s budget (docs/runner-flow.md). A job queued meanwhile waits.

## 15. Running unattended: `run` preflight, `schedule`, `service` (plan, not built)

Status: the `run` preflight (15.1) is built. 15.2 to 15.6 are a **plan for review**; nothing in them is
implemented, and 15.6 lists the decisions still open. They replace the `install-task` / `install-service`
commands named in §5, §11 and D6 (same behaviour, new names, one verb set for both launchers).

### 15.1 `run` preflight (built)

`run` checks its prerequisites in order and either fixes the problem itself or fails with the command to run:

| Check | Result when it fails |
| --- | --- |
| A config file was found (`./sbx-runner.yml` or the user config dir), or `forgejo.instance` came from a flag or environment variable | Fails: run `sbx-runner config init --forgejo.instance ...`. |
| A stored API token exists | Fails: run `sbx-runner register`. |
| `tools.yml` exists at `<data_dir>\tools.yml` | Writes the embedded defaults (the same code as `tools init`, no subprocess) and logs it. If `tools.manifest` names a path that is missing, it fails instead: the operator chose that path. |
| Forgejo is reachable and >= 15 | Fails with the Forgejo error. |
| Forgejo accepts the token for the configured scope | The check creates and deletes one runner. HTTP 401/403 fails: run `sbx-runner register` with a token that can manage runners. |

After the Forgejo checks, `run` fills the tool cache itself: it downloads every tool in the selected profiles that is missing or does not match its pinned hash (what `tools sync` does) and logs each download. A tool that cannot be fetched stops `run` and names `tools sync` to retry, because booting sandboxes without their tools would only fail every cycle. A complete cache costs only the hash check.
`sbx-runner help` lists the setup steps to reach `run`.

### 15.2 Commands

```
sbx-runner schedule register|unregister|start|stop    # Scheduled Task (the default launcher, D6)
sbx-runner service  register|unregister|start|stop    # Windows service (later, same verbs)
```

Both run `sbx-runner run --config <absolute path>` as a dedicated local user (decided: password prompted).
Both need an elevated shell. A `status` verb for each is proposed (registered? running? last result), not yet agreed.

### 15.3 Readiness gate

`register` and `start` first run the same checks as `sbx-runner doctor` (without `--smoke`) plus the 15.1
checks, and the tool cache check from `tools sync`. If any fails, nothing is registered or started and the
output lists every failed check with the command that fixes it (one list, not one error at a time). The
account is also checked: it exists, is not an administrator by accident of group membership we cannot
justify, and can log on as a batch job (task) or as a service (service); the fix is printed when it cannot.

### 15.4 Account and password

A dedicated local user (D2/D6, §13 item 4). The password is read from a no-echo prompt, or from standard
input with `--password-stdin` for automation. It is handed to the Task Scheduler or the Service Control
Manager and is **not** stored by sbx-runner, logged, or put on a command line. A `schedule`/`service` register
therefore cannot be replayed from a file; changing the password means registering again.

### 15.5 Scheduled Task settings, and one instance only

- Triggers: at system startup and at logon of the account (decided: both). Run whether the user is logged on or not.
- Settings: no execution time limit; start when available; restart on failure (3 times, 1 minute apart);
  multiple instances: do not start a new one.
- **One `run` per host.** Windows Sandbox allows one instance, and both triggers can fire. `run` takes a
  host-wide named mutex at startup; if it is already held it logs "already running" and exits 0 (decided:
  the second start just exits). This also covers the task and the service both being registered. Exiting 0
  matters: a non-zero exit would trigger the restart-on-failure setting. The mutex is taken before the
  startup cleanup, which would otherwise kill the running instance's sandbox.
- Stopping: `stop` signals `run`, which finishes the current teardown (Ctrl+C semantics), and waits for the
  teardown deadline before forcing the task or service down.

### 15.6 Open points before building

1. **Logging.** A task or service has no console. `run` needs a log destination: a rotating file under
   `<data_dir>\logs` (`--log-file`), the Windows Event Log, or both. Not decided.
2. **Spike 1 first.** Whether `wsb` works from a task or service with no logged-on session is unverified (§10).
   The register verbs should be built after a manual task proves it, and `doctor` should gain a check for it.
3. **Service plumbing.** `golang.org/x/sys/windows/svc` (the service must report Running quickly, map Stop to
   context cancel, and set a stop timeout longer than a teardown); recovery actions via SCM.
4. **Both registered.** Proposed: `register` refuses when the other launcher is already registered; the mutex is
   the backstop.
5. **`unregister`** stops the task or service, waits for teardown, then runs `cleanup`.
6. **Testability.** Put the scheduler and the SCM behind interfaces with fakes; tests must not touch the real ones.
