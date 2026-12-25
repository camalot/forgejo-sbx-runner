# Design Spec: Sandboxed Forgejo Runner on Windows (`sbx-runner`)

Status: Draft v0.5 — 2026-12-20 (remaining work and user documentation plan added, see §16)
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
(`windows/amd64|386|arm64`; this is the upstream runner, not our build) and publishes GitHub releases. Binaries are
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
sbx-runner schedule register --user .\\sbx-runner   # Scheduled Task, §14 checklist (prompts for password)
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
| `internal/doctor` | Host readiness checks behind `sbx-runner doctor`, plus the opt-in `--smoke` sandbox boot, and the account checks used by `schedule`/`service` (§15.3). |
| `internal/health` | The health file `run` keeps current, the verdict on it (`ok`, `failing`, `stale`, `stopped`), and the optional loopback `/healthz` endpoint (§15.7). The Windows Event Log is out of scope. |
| `internal/metrics` | Prometheus exporter: a `supervisor.Observer` that derives its metrics from state changes and finished cycles, and the `/metrics` handler (§16.5). |
| `internal/logfile` | Size-rotated log file for unattended runs (§15.6). |
| `internal/instance` | The host-wide "one `run`" lock and the stop event, as named kernel objects (§15.5). |
| `internal/launcher` | Scheduled Task and Windows service backends behind one interface, and the service handler (§15). |
| `cmd/sbx-runner` | CLI: `register`, `tools` (`init`, `edit`, `path`, `list`, `sync`, `update`, `diff`), `run`, `cleanup`, `doctor`, `health`, `schedule` and `service` (`register`, `unregister`, `start`, `stop`, `status`) (built; the launchers are **not yet tested on a real host**, §15). |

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
| Host network | Guest is NAT'd behind a virtual switch and **can reach the host LAN by default** (F7). Opt-in policy (`sandbox.network: restricted`, built, §16.7): bootstrap applies guest firewall rules **before** installing tools or starting the runner. Windows Firewall lets a block rule beat an allow rule, so the policy is a default-deny: allow the public ranges, DNS to the resolvers, Forgejo (which may be an RFC1918 address) and `sandbox.allow_hosts`; everything else, including RFC1918, link-local and the NAT gateway/host, falls to the block default. Setting is per-config (`network: nat | restricted`). Guest admin can undo guest firewall rules, so treat as defence-in-depth, not a boundary. |
| Credentials | Ephemeral runner token only (§5). Secrets from Forgejo are delivered to the job by Forgejo as today; same trust as any runner. |
| Persistence | None; guest disk discarded. Only the optional `cache\` share persists — treat as untrusted (key by repo, no executables auto-run from it). |
| Share abuse | Guest admin can read RO shares: nothing sensitive may be placed in `tools\`/`in\` besides the single-use token. |
| Platform | Windows Sandbox is a lightweight Hyper-V VM; Microsoft does not claim it as a hard security boundary for malware. Acceptable for CI of trusted-ish repos; **do not** use for untrusted fork PRs without further review. |
| Host service account | Runs as a dedicated local service account, no login session needed (D2; **contradicted on the first real host**, where a batch logon failed and an interactive one worked, see wsb-findings.md); least privilege that lets `wsb` run (§13 item 4, spike 1/2). |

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
  An optional `arm64:` block overrides `source`, `sha256`, `file`, `install` and
  `path_add` on arm64 hosts (the guest has the host's architecture; `arch:` lists
  architectures the base values also serve). A selected tool with no build for the host
  fails with the tool's name. Per-architecture values are not yet tested on a real arm64 host. Releases are built for amd64 only (arm64 is shelved: `.goreleaser.yaml` lists only `amd64`).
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
- **Phase 3 — Hardening/Scale**: cache share, Prometheus metrics. (The Hyper-V driver and the Event Log were dropped from scope on 2026-12-20.)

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
  can undo this: defence-in-depth only (§7). Built and verified in a real
  sandbox (§16.7): the image's `Container: allow outbound` rule must be
  disabled first, or the policy does nothing.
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

## 15. Running unattended: `run` preflight, `schedule`, `service`, `health`

Status: built and unit-tested with fakes. **Not yet run against a real Task Scheduler or Service Control Manager with
the dedicated account**, and spike 1 (does `wsb` work headless from either) is still open. What was verified on the dev
machine: the PowerShell the task is built from (the objects construct and the parameter set is valid), a password
passed to `powershell.exe` on standard input, a read-only SCM query, `schedule status` and `service status` against
the real hosts, and the named kernel objects within one process. What was **not**: registering, starting or stopping
anything for real, and the lock and stop event between two different accounts.

### 15.1 `run` preflight (built)

`run` checks its prerequisites in order and either fixes the problem itself or fails with the command to run:

| Check | Result when it fails |
| --- | --- |
| A config file was found (`./sbx-runner.yml`, `~/.config/forgejo/sbx-runner.yml` or `~/.config/sbx-runner/sbx-runner.yml`), or `forgejo.instance` came from a flag or environment variable | Fails: run `sbx-runner config init --forgejo.instance ...`. |
| A stored API token exists | Fails: run `sbx-runner register`. |
| `tools.yml` exists at `<data_dir>\tools.yml` | Writes the embedded defaults (the same code as `tools init`, no subprocess) and logs it. If `tools.manifest` names a path that is missing, it fails instead: the operator chose that path. |
| Forgejo is reachable and >= 15 | Fails with the Forgejo error. |
| Forgejo accepts the token for the configured scope | The check creates and deletes one runner. HTTP 401/403 fails: run `sbx-runner register` with a token that can manage runners. |

After the Forgejo checks, `run` fills the tool cache itself: it downloads every tool in the selected profiles that is missing or does not match its pinned hash (what `tools sync` does) and logs each download. A tool that cannot be fetched stops `run` and names `tools sync` to retry, because booting sandboxes without their tools would only fail every cycle. A complete cache costs only the hash check.
`sbx-runner help` lists the setup steps to reach `run`.

### 15.2 Commands

```
sbx-runner schedule register|unregister|start|stop|status    # Scheduled Task (the default launcher, D6)
sbx-runner service  register|unregister|start|stop|status    # Windows service (same verbs)
sbx-runner health [--json] [--stale-after 2m]                # reads <data_dir>\health.json
```

Both launchers run `sbx-runner --config <absolute path> run --log-file <path>` as a dedicated local user (`--user`,
required, no default; the password is prompted). Every verb except `status` needs an elevated shell. `status` only
reads and needs none (the service is opened with query rights). A launcher that is not registered is reported by
`status`, not an error. The task and the service share one command builder (`internal/cli/launch.go`). These replace
the `install-task` / `install-service` names used in §5, §11 and D6.

### 15.3 Readiness gate

`register` and `start` print one list of checks and, if any is a FAIL, register or start nothing; every failure is in
that one list. The checks are the `doctor` checks plus the account checks below. **Only warnings are added by the
rights and cross-account checks: they never FAIL**, because what they cannot see is not proof of a problem, and a wrong
FAIL would block a working setup.

- `account`: the account exists and is a user (FAIL otherwise).
- `account-rights`: WARN if it is a local administrator (D6 wants a standard user, but `wsb` may need more, spike 2).
  Nested group membership is not checked.
- `data-dir`: FAIL if `data_dir` does not exist, WARN if the account is not named in its ACL.

**`wsb` is not run by the gate.** `register` and `start` need an elevated prompt, and on the dev host `wsb list` returned
`Cancelled` from an elevated prompt while working from a normal one ([wsb-findings.md](wsb-findings.md), Elevation). The
gate therefore only checks that `wsb.exe` is installed (`wsb-installed`) and tells the operator to run
`sbx-runner doctor --smoke` from a normal prompt as the account. `doctor` itself adds a hint to the `wsb` failure when it
sees `Cancelled`.

**Run as a different account (built 2026-12-20, C3).** The API token, the tool cache and the pinned xget belong to
the account that wrote them (`credentials\` and `toolcache\` are ACL'd to it and SYSTEM), so an administrator running
`schedule register` cannot decrypt or hash them. The gate runs the full `doctor` set (token, Forgejo, tool cache, xget)
**only when the command is run as the target account**. Otherwise it runs the account-independent host checks and two
metadata-only checks, both WARN at worst, that say what could and could not be seen:

- `api-token-file`: OK if a token file exists (size only; "not decrypted or tried against Forgejo from this account"),
  WARN if it is missing or cannot be seen, with the `register` command to run as the account.
- `tool-cache-files`: the manifest's selected tools are looked up in the cache by file size; WARN names what is missing
  or hidden and says to run `tools sync` and `doctor` as the account. Hashes are not re-checked.

Observed on Windows: Go's `os.Stat` reports a file's existence and size from its directory entry even when the file's
own ACL denies the caller, so from an administrator shell the common result is "exists", which is accurate.

**`logon-right` (built 2026-12-20, C3).** WARN-only. `register` and `start` ask whether the account holds "Log on as a
batch job" (Scheduled Task) or "Log on as a service" (service), by launcher kind. The script exports the effective
policy with `secedit /export /areas USER_RIGHTS` (needs the elevated prompt these commands already require), lists the
local groups the account is a direct member of, and counts a grant to the account's SID or name, to one of those
groups, or to Everyone / Authenticated Users. A matching `SeDeny...LogonRight` entry is reported as a deny, which
overrides any grant. A WARN gives the symptom (0x8007052E / 0x80070569 for the task, error 1069 for the service) and the
`secpol.msc` path. Limits: only local groups and direct membership are resolved, so a right granted through a domain
group or a nested group is not seen (the warning says so); `secedit` failing (not elevated) is a WARN. **The parser was
tested against real elevated `secedit` output from two Windows 11 hosts** (excerpt in `internal/doctor/rights_test.go`):
spaces around `=`, `*`-prefixed SIDs, some principals by bare name, absent lines for rights nobody holds. On both, the
batch right goes only to Administrators, Backup Operators, Performance Log Users and IIS_IUSRS, so a new standard
service account will normally get this warning until the right is granted (setup.md step 4).

### 15.4 Account and password

A dedicated local user (D2/D6, §13 item 4). The password is read from a no-echo console prompt, or from standard input
with `--password-stdin` for automation. For the task it reaches `powershell.exe` on standard input, never on a command
line or in the script text, and it is scrubbed from any error text. For the service it goes to the Service Control
Manager in `CreateService`. sbx-runner does **not** store or log it, so a `register` cannot be replayed from a file;
changing the password means unregistering and registering again.

### 15.5 Scheduled Task settings, and one instance only

- Triggers: at system startup (delayed 30 s, F3) and at logon of the account. Run whether the user is logged on or not
  (`-User` with `-Password`). `--highest-privileges` sets the run level to Highest; the default is Limited because
  whether `wsb` needs more is unverified, and `wsb` appears not to work from an elevated prompt at all (15.3), so Highest
  may break the task.
- Settings: no execution time limit; start when available; restart on failure (3 times, 1 minute apart); multiple
  instances: do not start a new one; runs on batteries.
- Service: automatic (delayed start), logs on as the account, recovery action "restart after 1 minute" three times with a
  1-day reset, and "also for non-crash failures" so a `run` that exits with an error is restarted.
- **One `run` per host.** Windows Sandbox allows one instance. `run` takes the host-wide mutex
  `Global\sbx-runner-run` before anything else, and in particular before the startup cleanup, which would kill the
  running instance's sandbox. If it is held, `run` logs "already active" and **exits 0**, so the restart settings do
  not fire. The mutex is held by keeping its handle open, rather than by thread ownership. It has a DACL for SYSTEM,
  Administrators and the creator, and `ACCESS_DENIED` when opening it is read as "held". The second instance does not
  touch the first one's health file.
- **Stopping.** A Scheduled Task's own "end" terminates the process, which would leave a sandbox and a Forgejo runner
  behind. So `schedule stop` first sets the named event `Global\sbx-runner-stop`; `run` watches it and cancels its
  context as Ctrl+C does, so the current cycle is torn down. It waits up to `--timeout` (default 4 minutes; the
  supervisor's teardown bound is 2) and only then terminates the task, saying so. If the event does not exist, `run` has
  not reached its stop watcher and has no sandbox, so the task is terminated at once. A service handles the Stop
  control itself: it cancels the context and reports StopPending, with a rising checkpoint, until the teardown ends.
- `unregister` stops as above, then deletes. It does **not** run `cleanup`: a sandbox belongs to the account that
  started it, and `cleanup` run by the administrator may not see it.
- `register` refuses while the **other** launcher is registered (the mutex is the backstop). This was proposed in the
  plan and not discussed further; it is easy to relax.

### 15.6 Logging (decided: rotating file)

`run --log-file <path>` (or `log.file`) writes the log to a size-rotated file as well as standard error
(`log.max_size_mb`, default 10; `log.max_files`, default 5 rotated files, named `x.log.1` to `x.log.5`).
`schedule register` and `service register` always pass `--log-file`: `log.file` if set, otherwise
`<data_dir>\logs\sbx-runner.log`. A service has no usable standard error, so under the Service Control Manager the log
goes to the file only, and falls back to that default path. While a file is in use, the error that ends `run` is also
written to it. A rotation that fails (another program has the file open) is skipped and logging continues.
**The Windows Event Log was not chosen and is not built.**

### 15.7 Health (decided: file, `health` command and `/healthz`)

While `run` is active a recorder keeps `<data_dir>\health.json` current: the state (`registering`, `booting`,
`waiting-for-job`, `running-job`, `tearing-down`, `backing-off`, `stopped`), pid and times, the cycle count, consecutive
failures, the last cycle and the last success. The supervisor reports to it through an `Observer` hook. The file is
rewritten atomically on every change and every 15 seconds, so a file that stops changing means the process is gone.

`sbx-runner health` judges it:

- `ok`;
- `failing`: 3 or more cycles in a row that could not run a job, or whose teardown failed;
- `stale`: not refreshed within `--stale-after` (default 2 minutes); this wins over everything else;
- `stopped`.

Only `ok` exits 0. A job whose guest exit code is non-zero is **not** a failure (the exit code is not the job's result,
§14.2), and a cycle cancelled by a stop counts as neither. The refresh runs on its own goroutine, so a supervisor stuck
in a call is not seen as stale; every call it makes is bounded by a timeout instead.

`health.listen` (a loopback `host:port`; anything else is rejected, because the endpoint has no authentication) serves
`GET /healthz`: 200 with the report as JSON when `ok`, 503 otherwise. It is bound before the first cycle, so a port that
is taken stops `run` with an error instead of quietly running without it. It reads the live state, not the file.

### 15.8 Still open

1. **Spike 1:** whether `wsb` works headless from a task or service with the dedicated account, and whether the account
   needs the batch/service logon right. `--highest-privileges` is probably harmful (`wsb` failed when elevated). The gate now warns when the right is not found (15.3).
2. ~~The logon-right check and the token and tool-cache checks from an administrator shell~~: built as WARN-only (15.3); run it once from an elevated prompt (V3).
3. The lock and the stop event across two different accounts (the DACL is written to allow it; not tested).
4. ~~Windows Event Log entries~~: out of scope.
5. If Forgejo is down for longer than the three restarts cover, the task or service stays failed until started again.

## 16. Remaining work (reviewed 2026-12-20)

Phase 1 (MVP) and most of Phase 2 are built and unit-tested. What is left falls into four groups. The ordering and the
day-to-day tracking live in [HANDOFF.md](HANDOFF.md); this section is the scope. Nothing here is described as working
until it has been run on a real host.

### 16.1 Verification (no new code expected, but results may force fixes)

| # | Item | Answers | Where recorded |
| --- | --- | --- | --- |
| V1 | A queued workflow runs to a **passing** result in a sandbox (the first job exited 0, its steps were not checked). Include a `actions/checkout` step and a `shell: bash` step. | R1, R2, `file:///C:/sbx/in/token` URL form, job pick-up log line | wsb-findings.md, §14.2 |
| V2 | `schedule register/start/stop/unregister` for real, as the dedicated account, with no one logged on, across a reboot (spike 1). Then the same for `service`. | D6, F1, F2, F3, F4, §15.8 items 1 and 5 | wsb-findings.md, §15 |
| V3 | Rights the account needs for `wsb` (batch/service logon right, group membership; spike 2) and the first-run setup (F2). | §13 item 4 | setup.md steps 4 and 6 |
| V4 | `Global\sbx-runner-run` and `Global\sbx-runner-stop` between an administrator and the `sbx-runner` account. | §15.5, §15.8 item 3 | §15.5 |
| V5 | PortableGit extraction time inside a sandbox; boot-to-polling against the 60 s budget (§8.1). | spike 4 | runner-flow.md |
| V6 | Label clash with the old runner (`windows-latest` on both) and a distinct test label. | D4 | setup.md step 10 |

### 16.2 Code still to write

| # | Item | Notes |
| --- | --- | --- |
| C1 | `sandbox.network: restricted` (F7): guest firewall policy in `bootstrap.ps1`. | **Built** 2026-12-20 (§16.7). Verified in a real sandbox on one host. |
| C2 | Forgejo runners orphaned by a supervisor crash. | **Built** 2026-12-20 (§16.6). |
| C3 | Readiness gate: logon-right check, and token and tool-cache checks from an administrator shell (§15.3). | **Built** 2026-12-20, warnings only (owner's decision: hint, never fail). The elevated `secedit` output was not observed. |
| C4 | Label-to-profile mapping (§8.1): `tools.profiles` selects profiles for the whole runner today; per-label profiles are not built. | Only needed once there is more than one label. |
| C5 | PowerShell 7 in the guest (HANDOFF decision: winget serves an MSIX the guest cannot install). Source from an MSI or zip, or document the Windows PowerShell fallback as final. | Also decides Q6. |
| C6 | `tools update` downloads each tool once to hash it and `tools sync` again. Share the download. | Minor. |
| C7 | ~~Windows Event Log~~ | **Out of scope** (2026-12-20). The log file and `health` cover the need; re-add if a use case appears. |
| C8 | `cache\` share and `cleanup --cache` (§8.1 Tier 2, Phase 3). | Untrusted share; key by repo. |
| C9 | **Prometheus-compatible metrics exporter** (`GET /metrics`) | **Built** 2026-12-20 (§16.5); not yet scraped by a real Prometheus. The Hyper-V driver is **out of scope**: Windows Sandbox works for the use cases; re-add if concurrency is needed. |
| C10 | ~~Update `.reference/` scripts~~ | **Out of scope** (2026-12-20): `.reference/` is reference material, not part of the project. |
| C11 | Release: confirm GoReleaser and the scoop bucket publish a tag end to end (`task release:dry-run` only renders the manifest). | Needed before the install docs can be true. |

### 16.3 Decisions still open

- Q6: the baseline tools beyond the shipped defaults (follows C5).
- Q7: fork PRs and untrusted code. Until decided, the documentation states the safe default (§12) prominently.
- Whether `register` keeps refusing while the other launcher is registered (§15.5), and whether C3 is built.

### 16.4 User documentation to write (with examples)

The existing docs are written for the maintainer and for first-time host setup. Missing is documentation for the people
who use the runner and the people who keep it running. Every example must be run, or marked "not yet tested on a real
host" (AGENTS.md). Examples are the point of this group: each page below shows real commands with their expected output,
and each workflow snippet is one that was pushed to a real Forgejo and passed.

| # | Document | Audience | Contents, with examples |
| --- | --- | --- | --- |
| D1 | `README.md` quick start | anyone arriving | What it is in three sentences, install (scoop, release zip), the shortest path from nothing to a passing job: `config init`, `register`, `tools sync`, `run`, a 10-line workflow. A diagram link to runner-flow.md. |
| D2 | `docs/workflows.md` workflow author guide | people writing `.forgejo/workflows` | `runs-on` label usage; what is in the guest (tools, shells, user is SYSTEM, `C:\work`); installing more at job time (`choco`, direct download, `actions/setup-*`) and what is lost afterwards; no Docker, no reboots, no winget or Store; secrets; `shell: bash` and `shell: pwsh` fallbacks; timeouts (`timeouts.job`, `timeouts.max_idle`); the startup gap (jobs wait about 40 s between cycles); **worked workflows**: hello world, checkout and build a Go and a Node project, upload artifacts, a job that needs an extra tool, and a job that fails on purpose to show the log. |
| D3 | `docs/commands.md` CLI reference | operators | Every command and flag, one example each, with sample output: `config init/show`, `register`, `tools *`, `run`, `cleanup --dry-run`, `doctor [--smoke]`, `health [--json]`, `schedule *`, `service *`, `version`. Exit codes. Which commands need elevation and which account to run as. |
| D4 | `docs/operations.md` runbook | operators | Day 2: start, stop and restart; reading `sbx-runner.log` and `health`; a monitor polling `/healthz`; upgrading sbx-runner and re-pinning tools (`tools update`, `tools diff`); rotating the API token and the account password (unregister and register again); moving to a new host; removing a runner completely; what to do after a crash or a power loss (`cleanup`, orphaned runners in Forgejo); log and disk housekeeping. |
| D5 | `docs/troubleshooting.md` | everyone | Symptom-first: "job stays queued", "runner is offline in Forgejo", "job went to the old runner", "sandbox does not boot", "tool install failed", "health says stale". Each with the exact log line to look for and the fix. Absorbs and extends the table in setup.md. |
| D6 | `docs/security.md` | operators and reviewers | The threat model in plain language: what the sandbox protects against and what it does not (§7), choosing the scope, why fork PRs are unsafe by default (Q7), what lives in `tools\` and `in\`, the account's rights, the `restricted` network policy once C1 exists. Example: a safe Forgejo repository setting for fork PRs. |
| D7 | `docs/configuration.md` additions | operators | A complete annotated `sbx-runner.yml` for each scope (instance, org, repo), the environment-variable and flag forms of each key, and a "which keys to change first" list. |
| D8 | `docs/setup.md` cleanup | operators | Drop the "not yet tested" notes as V1 to V4 pass, fold the permissions section into a script or command, keep the checklist. Add the success output after each step. |
| D9 | `docs/tools.md` examples | operators | Adding a tool from a URL, from winget and from xget, a profile for a heavier label, and the failure when a hash does not match. |
| D10 | `docs/FAQ.md` | everyone | Why one job at a time; why not Docker; why SYSTEM in the guest; how it differs from a normal runner; can it run on Windows Server (no); how much RAM and disk. |

Order: D1 and D2 first (they need only V1), then D3 and D4 (after V2), D5 and D6 (after V2 and C1), and D7 to D10 as the
related behaviour is confirmed. The `sbx-runner help` text and the README command list are updated in the same change as
any command they mention.

### 16.5 Metrics exporter (C9, built 2026-12-20)

`internal/metrics` holds a `Collector` that is a `supervisor.Observer` (fanned out with `supervisor.Observers` next to the
health recorder) and serves `GET /metrics` in the Prometheus text format, using `prometheus/client_golang` with a private
registry. It is served on `metrics.listen`, a separate loopback address from `health.listen` (decided with the owner):
off by default, no authentication, must differ from `health.listen`, bound before the first cycle so a taken port stops
`run`. Metrics and meanings are in [configuration.md](configuration.md#metrics). Durations come from the time between
state changes, so no supervisor change was needed and `bootstrap_seconds` comes from the guest's `status.json`: `provision.Report` carries it
and `supervisor.CycleResult.BootstrapSeconds` hands it to the observer. `jobs_handled_total` counts cycles where a job was
picked up (a cycle is not a job). Every series carries `runner` and `runner_labels` constant labels. Unit-tested, and tested through `run` with fakes; **not yet scraped by a real Prometheus**.

### 16.6 Orphaned Forgejo runners (C2, built 2026-12-20)

Forgejo deletes an ephemeral runner only after it has run a job, so a runner whose supervisor crashed before teardown
stays. `forgejo.Client.List` pages through `GET <scope>/actions/runners` (the runners the scope owns, not those it merely
sees) and `Orphans` keeps those that are **ephemeral, named `forgejo.name` and described `sbx-runner ephemeral runner`**
(`forgejo.RunnerDescription`, which `Register` sets). The name alone is not enough because it is not unique in Forgejo.
`supervisor.CleanupRunners` deletes them, continuing past a failed delete and joining the errors.

- `cleanup` runs it after the host cleanup, as the account that holds the token. `--dry-run` lists, `--skip-forgejo`
  skips it. With no token, no `forgejo.instance` or an invalid scope it says "Forgejo runners not checked" and does not
  fail; a listing or delete error does fail.
- `run` does the same at startup (not with `--no-cleanup`). It holds the host-wide lock, so no live supervisor on this host
  can own a runner of that name. A failure is a warning: the cycle loop still starts.
- **Assumption to keep true:** every host at one scope has its own `forgejo.name`. Two hosts with the same name delete each
  other's live runners. `doctor` does not check this. An `active` runner is deleted like any other.
- Tested with a fake Forgejo (paging, filtering, the CLI and `run`); **not yet run against a real Forgejo** (the list
  response shape was read from the Forgejo swagger, not observed).

### 16.7 Restricted network policy (built)

Decision (owner, 2026-12-20): with `restricted` the guest may reach the Forgejo
instance and a configurable list (`sandbox.allow_hosts`: names, IPs or CIDRs),
and private ranges are blocked.

How it works (`Set-NetworkPolicy` in `bootstrap.ps1`, driven by `network` in
`plan.json`, which `provision.networkPlan` derives from the config; the Forgejo
host is always added and entries are de-duplicated):

1. Resolve every allow-list name. A failure throws before the firewall is touched.
2. Add outbound allow rules in the group `sbx-network`: public IPv4 as explicit
   ranges (the complement of 0/8, 10/8, 100.64/10, 127/8, 169.254/16, 172.16/12,
   192.168/16, multicast and reserved), IPv6 `2000::/3`, DNS (UDP and TCP 53) to the
   guest's resolvers, and the resolved allow list.
3. Disable the image's `Container: allow outbound` rule and set the default
   outbound action to Block on all profiles.
4. Fail closed: throw if any other unowned outbound allow rule is still fully
   wide, or if any profile did not take the block default.

Findings from the real sandbox (also in [wsb-findings.md](wsb-findings.md)):

- Without step 3 the default block has no effect. The sandbox image has an
  interface-scoped, enabled `Container: allow outbound` rule that allows
  everything. A first test seemed to show private hosts blocked only because
  they were unreachable even without a policy; the integration test now runs a
  `nat` baseline first for that reason.
- Asking for each rule's filters one at a time took about 35 s; reading each
  filter type in bulk and joining on the rule name takes about 0.5 s. The policy
  adds about 5-6 s to bootstrap.
- The guest's DNS server is the NAT gateway (the host), a private address, so
  DNS is allowed explicitly and only on port 53.

Limits and assumptions, not yet resolved:

- Defence in depth only: a job runs as an administrator and can remove the rules.
- Names are resolved once per cycle; a private destination whose address changes
  during a job is not followed.
- All ports are open to allowed addresses. Inbound rules (including the image's
  `Container: allow inbound`) are not changed.
- Not yet run under the dedicated service account, or on more than one host.
- `doctor` does not check the policy. The opt-in `TestSandboxNetworkPolicy`
  (see wsb-findings.md, Reproduce) does, in a real sandbox.
