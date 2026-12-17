# `wsb.exe` findings

Observed on the maintainer's host, `wsb` version 0.8.114.0, 2026-12-14. Each
result comes from a live command run from an interactive session, not from
documentation. The driver in `internal/sandbox/wsb.go` is built on these
results.

Not covered here: headless operation from a Scheduled Task (DESIGN.md §10
spike 1), SYSTEM ACLs on mapped folders (spike 9), and `one-job --wait`
(spike 3).

## Start

- `wsb start --raw --config "<xml>"` takes the configuration as an XML string,
  not a file path.
- Output: `{"Id": "<guid>"}`.
- Took about 12 seconds to return. The guest accepted `wsb exec -r System`
  immediately afterwards.
- Unknown XML elements are silently ignored. A config with a typo in it still
  boots a sandbox.
- A second `wsb start` while one is running exits **246** with
  `Application cannot be run more than once (0x800401F6 (CO_E_APPSINGLEUSE))`.
  This is the one-instance limit from DESIGN.md §4.2.

## Exec

- Output with `--raw`: `{"ExitCode": N}` on stdout.
- **`wsb.exe` exits 0 whatever the guest returned.** With `--raw`, the guest's
  exit code is only in the JSON.
- Without `--raw`, stdout is the text `Process exited with code: N`, and
  `wsb.exe` still exits 0. Checked with `cmd /c exit 3`: host exit 0.
- So the host exit code cannot carry the guest result, with or without
  `--raw`. A caller has to parse stdout. This contradicts the earlier
  maintainer note that `$LASTEXITCODE` / `%ERRORLEVEL%` reflect the guest exit
  code. Recheck this on other `wsb` versions before relying on either way.
- `wsb.exe` exits non-zero only when it cannot run the command:
  - **2**: the guest executable is not found
    (`Failed to start process in Windows Sandbox environment: ... (0x80070002)`).
  - **13**: the sandbox id is unknown
    (`The  Windows Sandbox ID provided was not found.`).
- `-d <dir>` sets the working directory. Checked with `Get-Location` in
  PowerShell.
- Killing the host-side `wsb exec` process **does not stop the guest
  process**. The `ping` I started kept running after the kill. Teardown must
  stop the sandbox itself.

## Stop and list

- `wsb stop --raw --id <id>` prints nothing, exits 0, and takes about 1 second.
  `wsb list` was empty straight afterwards.
- Stopping an id that was just stopped exits 0.
- Stopping an id wsb has never seen exits **13**, with the same
  "not found" message as Exec.
- `wsb list --raw` prints `{"WindowsSandboxEnvironments": [{"Id": "<guid>"}]}`,
  with an empty array when nothing is running.

## Elevation (observed 2026-12-16, one host)

`wsb list --raw` works from a normal (non-elevated) prompt. From an **elevated** prompt (Run as administrator) as the
same administrator account it failed:

```
wsb list failed (exit 2148734208): Status(StatusCode="Cancelled", Detail="", DebugException="System.OperationCanceledException: The operation was canceled.")
```

Cause not established: the working theory is that the Windows Sandbox service is per-token and an elevated client cannot
use it, but only the two outcomes above were seen. Consequences, all unverified beyond them: `wsb` should be run from a
non-elevated prompt, `schedule register --highest-privileges` (run level Highest) probably makes the task fail the same
way, and `register`/`start`, which need elevation, cannot check `wsb` themselves. To confirm, run `wsb list --raw` from
both kinds of prompt, then register a task without `--highest-privileges` and see whether it can start a sandbox.

## Mapped folders

Checked with `<MappedFolders>` in the `wsb start --config` XML, from an
interactive session.

- Each `<MappedFolder>` takes `<HostFolder>`, `<SandboxFolder>` and
  `<ReadOnly>`. The guest saw the folder and its files straight away, and the
  guest-side parent folder (`C:\sbx`) was created as needed, so
  `wsb exec -d C:\sbx` works.
- Read-only is enforced: a write from the guest failed and no file appeared on
  the host.
- A read-write folder works both ways: a file the guest wrote was readable on
  the host immediately.
- A host folder that does not exist makes `wsb start` fail with
  `0x80070002` (exit code `-2147024894`) and **no sandbox is created**. Only
  map folders that exist.
- **F4 was not reproduced.** The design expects `0x80070005` when `SYSTEM` has
  no access to a mapped folder. With SYSTEM's access removed from the folder
  (`icacls /inheritance:r`, current user only), `wsb start` still succeeded and
  the guest could read the files. This was an interactive session as the folder's
  owner; whether the same holds for a non-interactive Scheduled Task account is
  still open (DESIGN.md §10 spike 1). The provisioner grants SYSTEM access
  anyway, since that costs nothing.
- `start` took about 2 s with a warm host, against about 12 s the first time.

## Summary of exit codes

| Command | Condition | `wsb.exe` exit | Output |
| --- | --- | --- | --- |
| `start` | success | 0 | `{"Id": ...}` |
| `start` | sandbox already running | 246 | error text on stderr |
| `start` | bad config | 0 (booted anyway) | `{"Id": ...}` |
| `start` | `HostFolder` does not exist | -2147024894 (`0x80070002`) | error text on stderr |
| `exec` | guest command ran | 0 | `{"ExitCode": N}` |
| `exec` | guest executable not found | 2 | error text on stderr |
| `exec` | unknown sandbox id | 13 | error text on stderr |
| `stop` | success | 0 | none |
| `stop` | unknown sandbox id | 13 | error text on stderr |

## Open questions

- Whether the host exit code of `wsb exec` ever reflects the guest's, on
  another `wsb` build.
- Whether a new `wsb start` works immediately after `wsb stop`. We saw `list`
  empty right away, but did not test a restart. sandbox-mcp waits about 3
  seconds.
- What `wsb list` reports while a sandbox is still shutting down.
- Whether the `Networking` value `Default` (used by the provisioner, per
  Microsoft's configuration docs) behaves as the design's `Enable`. The tests so
  far ran with networking disabled.

Resolved since the first version of this file: Go's argument quoting does
survive `wsb.exe`. The integration test runs commands with spaces and nested
quotes, and the full
`powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -File ...`
bootstrap command line, through the driver.

## Reproduce

Two opt-in tests boot a real sandbox. `TestWSBIntegration` (package `sandbox`)
checks exit codes, the working directory, quoting, and idempotent stop.
`TestSandboxEndToEnd` (package `provision`) runs the whole provisioning path
against a stub `forgejo-runner.exe`: tool cache, `Prepare`, mapped folders,
`bootstrap.ps1` as SYSTEM, job pick-up detection and `Finish`.

```
SBX_WSB_INTEGRATION=1 go test -p 1 ./internal/sandbox/ ./internal/provision/ -run "TestWSBIntegration|TestSandboxEndToEnd" -v
```

**Use `-p 1`.** Windows Sandbox allows one instance, and without it Go runs the
two packages at once, so the second test fails to start. Each test takes
under a minute and needs several GB of free RAM.
