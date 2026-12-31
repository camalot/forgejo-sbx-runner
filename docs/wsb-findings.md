# `wsb.exe` findings

Observed on the maintainer's host, `wsb` version 0.8.114.0, 2026-12-14. Each
result comes from a live command run from an interactive session, not from
documentation. The driver in `internal/sandbox/wsb.go` is built on these
results.

**`wsb` needs an interactive session.** See
[No interactive session, no sandbox](#no-interactive-session-no-sandbox).

Not covered here: SYSTEM ACLs on mapped folders (spike 9), and `one-job --wait`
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
non-elevated prompt, the Scheduled Task runs with run level Limited (the `--highest-privileges` option was removed on
2026-12-29), and `schedule register`/`start`, which need elevation, cannot check `wsb` themselves. To confirm, run
`wsb list --raw` from both kinds of prompt.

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

## Guest networking (observed 2026-12-20, one host)

Checked with `<Networking>Default</Networking>`, the value the provisioner
writes. It behaves as enabled: the guest got an address and reached the
internet, so the open question about `Default` is resolved.

- Layout: one Hyper-V NIC on the host's "Default Switch" NAT. The guest was
  `172.29.212.x/20`; the host was the default gateway, the DHCP server and the
  only DNS server (`172.29.208.1`), plus three `fec0:` IPv6 DNS addresses. The
  subnet is random per boot of the Default Switch, and is inside `172.16.0.0/12`.
- **With no policy the guest reaches the host's LAN.** From a default sandbox,
  TCP connects succeeded to LAN machines (`192.168.2.x`) on ports 22, 53, 80, 443
  and 445. It could not reach host services on the NAT gateway address, because
  the host's own firewall rejected them; that is the host's doing, not the
  sandbox's.
- **The image has an allow-all outbound firewall rule.** `Container: allow
  outbound` (interface-scoped, enabled, profile Any, no program, no remote
  restriction) exists next to `Container: allow inbound` and two ICMP echo rules.
  The firewall profiles' `DefaultOutboundAction` is `NotConfigured`. Setting the
  default to `Block` alone changed nothing: every private target stayed
  reachable until that rule was disabled. After disabling it, the default block
  worked.
- Block rules beat allow rules in Windows Firewall, so "allow Forgejo, then block
  RFC1918" cannot be written as rules. The policy is a default-deny with allow
  rules instead (DESIGN.md §16.7).
- `Get-NetFirewallRule | Get-NetFirewallAddressFilter` per rule is slow (about
  0.35 s a rule, 35 s for the policy). `Get-NetFirewallAddressFilter -All`, and
  the port, application and service equivalents, each take about 0.1 s and join
  on `InstanceID` = the rule `Name`.
- **A file added to a read-only mapped folder after boot was not visible in the
  guest** (`dir C:\sbx\in` listed only the file present at start), while a file
  added to a read-write folder was. The provisioner writes `in\` before boot, so
  it is unaffected, but test scripts must be present before `wsb start`.
- `wsb exec ... -c "powershell ... -File x.ps1 -Allow a,b"` passes `a,b` as one
  string; split it in the script.

## Rights and file visibility (observed 2026-12-20, one host)

- `secedit /export /cfg <file> /areas USER_RIGHTS` from a **non-elevated** prompt exits non-zero and writes no file, so a
  rights check must treat that as "could not read", not as "no rights". Run elevated (two hosts), it succeeds and writes a
  UTF-16 file with a byte-order mark: `[Privilege Rights]` lines like `SeBatchLogonRight = *S-1-5-32-544,*S-1-5-32-551`,
  SIDs prefixed with `*`, some principals by bare name (`rconr`, `Guest`), and no line for a right nobody holds.
- **A default install grants "Log on as a batch job" only to Administrators (S-1-5-32-544), Backup Operators (-551),
  Performance Log Users (-559) and IIS_IUSRS (-568).** A new standard local user has neither it nor "Log on as a
  service", so the operator must grant it (setup.md step 4).
- `os.Stat` (Go) on a file whose ACL denies the caller read-attributes and read-control still succeeded and gave the
  size, because it reads the directory entry. A missing file gave `ErrNotExist`. So "exists" is visible even where the
  contents are not.

## No interactive session, no sandbox

**Determined 2026-12-29 (owner): `wsb` cannot be used without an interactive session.** `sbx-runner`
is built on that:

- the Scheduled Task uses logon type Interactive and triggers at logon only (DESIGN.md §15.5);
- there is no Windows service, because a service runs in session 0 with a service logon;
- the account has to stay logged on (setup.md step 10).

The evidence is the 2026-12-24 observations below, from one host. A service logon was never tried
directly; it is excluded because it is not an interactive session.

## Run from a Scheduled Task as a service account (observed 2026-12-24, one host)

Two separate problems showed up on the first real host, with the Scheduled Task running as the local account
`sbx-runner`. The task used logon type Password with least privilege, which is a **batch logon (type 4) in
session 0**. Everything below was seen on one host (Windows 11 Pro, build 26320, Windows Sandbox package
0.8.114.0) and has not been reproduced elsewhere.

### Timeline

- **4:56:52 PM:** a task cycle booted a sandbox in 1.8 s and the bootstrap started installing tools. This is the
  only `wsb start` from the batch logon that ever worked. The account had an open RDP session at the time; why this
  one worked is not explained.
- **4:57:10 PM:** the sandbox died mid-bootstrap (Hyper-V VmSwitch NIC disconnect; `wsb exec` failed with a gRPC
  "response ended prematurely"; `wsb stop` then said the ID was not found). The operator signed the account out on
  purpose (event 4647 at 4:57:15), so the death is consistent with the logoff. Whether the sandbox was tied to that
  interactive session even though the task started it is not established.
- **Afterwards,** every `wsb start` from the task failed, first with `0x8000401A` ("the configured identity is
  incorrect"), then `0x80070005` (E_ACCESSDENIED), including with a new RDP session of the account open (session
  5, active from 5:04 PM).
- `wsb.exe` is an app execution alias under the account's profile. It was "not found in %PATH%" until that account
  had signed in once.

### Problem 1: a stale `WindowsSandboxServer.exe` blocks `wsb start`

A `WindowsSandboxServer.exe` owned by `sbx-runner` was left running in session 0 after the 4:57 teardown. While it
was alive, `wsb start` failed with `0x80070005` from the task **and** from an interactive `doctor --smoke`. Each
failed start from the task left another server behind, so killing one while the task kept retrying changed nothing.
With the task stopped and the leftover server killed, the interactive `doctor --smoke` passed at once ("booted a
sandbox, ran a command as SYSTEM and stopped it in 2s"), with no reboot, group change or DCOM change.

An **idle** server with no sandbox is normal: one was running right after a successful smoke test, and a start
works with it present. So a server's presence does not mean it is stale; only a refused start does. The runner
therefore ends the account's servers only after a refused `wsb start` that happens with an empty `wsb list`, then
retries once (`internal/sandbox`).

### Problem 2: `wsb start` fails from a batch logon even with no stale server

With the reaper deployed, the task (batch logon) failed every cycle with `0x80070005` although each refused start
was followed by ending the server and retrying (a new server appeared and was ended each time, and the retry still
failed). The same account's interactive `doctor --smoke` passed in the same minutes, and an RDP session of that
account (session 5) was active the whole time.

A temporary Scheduled Task, run as `ZANNAH\sbx-runner` with logon type **Interactive** ("run only when the user is
logged on", no password), executed `doctor --smoke` once and **passed** ("booted a sandbox, ran a command as SYSTEM
and stopped it in 2s"). The temporary task was deleted afterwards.

So on this host the logon type decides it: interactive logon works, batch logon fails with E_ACCESSDENIED. This is
the most likely explanation but is **not proven**: the batch logon was only tested through the real task, not in
isolation, and the one early success from a batch logon is unexplained. The DCOM 10016 entries for
`Windows.Internal.Security.Isolation.VMOptions` (Local Activation denied, logged on each failed attempt) fit a
batch-session activation failure but were not shown to be the cause.

**Consequence:** this contradicts D2 in DESIGN.md ("no login session needed"). The runner now runs
only in the account's logged-on session (see above).

### Open

- Whether a sandbox starts and survives with the session locked or an RDP session disconnected, as opposed to
  logged off. This matters for how a host keeps the account logged on.
- Why the 4:56:52 start worked from the batch logon.
- Whether a stale server can be told apart from an idle one without a refused start.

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

`TestSandboxNetworkPolicy` (package `provision`) runs the real `bootstrap.ps1`
twice, with `nat` and with `restricted`, and probes three private `host:port`
targets and the internet from inside the guest. Give it addresses on your LAN
that the guest can reach: the Forgejo stand-in, one listed in
`sandbox.allow_hosts`, and one that must be blocked.

```
SBX_WSB_INTEGRATION=1 SBX_TEST_NET_FORGEJO=192.168.2.4:80 SBX_TEST_NET_EXTRA=192.168.2.7:80 SBX_TEST_NET_BLOCKED=192.168.2.3:445 go test -p 1 ./internal/provision/ -run TestSandboxNetworkPolicy -v
```

**Use `-p 1`.** Windows Sandbox allows one instance, and without it Go runs the
two packages at once, so the second test fails to start. Each test takes
under a minute and needs several GB of free RAM.
