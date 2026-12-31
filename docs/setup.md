# Host setup

This guide takes a Windows host from a clean install to a sandboxed Forgejo
runner. Work through the steps in order. Each step says what to check before
moving on.

## The runner needs a logged-on session

**Windows Sandbox (`wsb`) does not start without an interactive session.** The
account that runs `sbx-runner` must be logged on to Windows for as long as the
runner is in service. This means:

- The host cannot run jobs with nobody logged on. After a reboot, nothing runs
  until the account logs on.
- Signing the account out stops the runner and kills a running sandbox.
- There is no Windows service, and the Scheduled Task runs only while the account
  is logged on.

See [wsb-findings.md](wsb-findings.md#no-interactive-session-no-sandbox) for
what was observed, and [Keep the account logged on](#keep-the-account-logged-on)
for the options.

## What works today

Not every step in this guide is available yet. The status of each command:

| Command | Status | Used in |
| --- | --- | --- |
| `sbx-runner config init` | available | step 7 |
| `sbx-runner tools init`, `edit`, `path`, `list`, `sync`, `update`, `diff` | available (`provision-tools` is the old name of `tools sync`) | step 8 |
| `sbx-runner register` | available | step 9 |
| `sbx-runner run` | available, **not yet tested on a real host** | step 10 |
| `sbx-runner cleanup` | available | step 10 |
| `sbx-runner doctor` | available | step 11 |
| `sbx-runner schedule register`, `unregister`, `start`, `stop`, `status` | available, **not yet tested on a real host** | step 10 |
| `sbx-runner health` | available | step 12 |

Steps 1–9, 11 and 12 can be completed and verified now. Step 10 registers the runner
to start unattended; that has been tested only with fakes. On one host,
`doctor --smoke` passed from a temporary task that ran only while the account was
logged on, but the task that `schedule register` creates has not been run for
real.

## Before you start

You need:

- A Windows 11 Pro, Enterprise or Education machine (not Home, not Server),
  build 26100 (version 24H2) or newer. Run `winver` to check.
- Hardware virtualization enabled in firmware. If the host is itself a virtual
  machine, nested virtualization must be exposed to it.
- Administrator rights on the host, for steps 2–4, the directory part of step 7,
  and the permissions section.
- A Forgejo instance running version 15 or newer. Version 17 is the tested
  version.
- Network access from the host to the Forgejo instance over HTTPS.
- Free disk space for the tool cache and the per-job sandbox disks. Size the
  sandbox memory for your jobs (see step 7).
- A Forgejo account that can manage runners at the scope you choose (step 5).

Only one sandbox can run on a host at a time. Nothing else on the host may use
Windows Sandbox while the runner is in service, including a developer opening
it by hand.

## Steps

### 1. Check the Windows edition and build

```powershell
winver
```

Confirm the edition is Pro, Enterprise or Education, and the version is 24H2
(build 26100) or later. Stop here if it is not.

### 2. Enable virtualization

Check that virtualization is on:

```powershell
(Get-CimInstance Win32_Processor).VirtualizationFirmwareEnabled
```

The result should be `True`. If it is `False`, enable Intel VT-x or AMD-V in the
firmware settings and reboot. For a virtual machine host, expose nested
virtualization from the hypervisor (for Hyper-V, run
`Set-VMProcessor -VMName <name> -ExposeVirtualizationExtensions $true` with the
VM powered off).

### 3. Enable Windows Sandbox

As an administrator:

```powershell
Enable-WindowsOptionalFeature -Online -FeatureName Containers-DisposableClientVM -All
Restart-Computer
```

After the reboot, confirm the command-line tool is present and responds:

```powershell
wsb list --raw
```

The expected output is JSON with an empty list:

```json
{
  "WindowsSandboxEnvironments": []
}
```

If `wsb` is not found, open Windows Sandbox once from the Start menu so it
installs, then run the check again. Whether this is required on a headless host
has not been tested.

### 4. Create the runner account

The runner must run as a dedicated local user. Do not use `SYSTEM`,
`NetworkService`, or a domain administrator account.

```powershell
$password = Read-Host -AsSecureString "Password for sbx-runner"
New-LocalUser -Name sbx-runner -Password $password -PasswordNeverExpires -Description "sbx-runner account"
```

Keep the password somewhere safe. You need it to log the account on; the
Scheduled Task does not ask for it or store it. A standard user can log on locally
by default, so no extra logon right is needed ("Log on as a batch job" and "Log
on as a service" are not used).

The rights `wsb.exe` needs for a standard user are not yet fully verified (the
design's spike 2). Check that the account can use `wsb` in step 6.

### 5. Create the Forgejo API token

sbx-runner creates one ephemeral runner per job through the Forgejo API. That
needs an **API token** on the Forgejo account. A runner registration token will
not work.

Choose the scope first. It decides where runners are registered, and so which
jobs this host can pick up:

| Scope | Runners are registered for | The token's account needs |
| --- | --- | --- |
| `repo` | one repository | permission to manage that repository's Actions runners |
| `org` | one organization | permission to manage that organization's Actions runners |
| `instance` | every repository on the instance | site administrator rights |

Forgejo itself decides who may manage runners at each level. If the verification
in step 9 fails with an authorization error, check the account's permissions.

Use the narrowest scope that serves your jobs. A token that manages runners can
register runners that pick up any job at its scope, so treat it as a powerful
credential.

Create the token in Forgejo:

1. Sign in to Forgejo as the account that will own the token.
2. Open **Settings → Applications** (the label may differ slightly by version).
3. Under **Generate New Token**, enter a name such as `sbx-runner <hostname>`.
4. Select the permissions that let the token manage Actions runners at your
   scope. The spec for this Forgejo version does not list the exact scope
   names, so confirm them on your instance. Choose only what is needed.
5. Generate the token and copy it immediately. Forgejo shows it once.

Keep the token in your clipboard or a password manager. You will paste it in
step 9. Do not paste it into a shell command or save it in a shared location.

### 6. Prepare the runner account

Sign in to Windows as `sbx-runner` (at the console or over RDP). This creates the
account's profile, lets the Windows Sandbox first-run setup complete, and is the
kind of session the runner needs. `runas` from another account's session is not
verified to work.

In a normal (not elevated) PowerShell in that session, check that `wsb` works:

```powershell
wsb list --raw
```

The output should be the same JSON as in step 3. If you see an access error or
a message about sandbox setup being incomplete, run this once from the same
shell, which starts a sandbox with networking disabled and then stops it:

```powershell
$id = (wsb start --raw --config "<Configuration><Networking>Disable</Networking></Configuration>" | ConvertFrom-Json).Id
wsb stop --raw --id $id
```

The first-run behaviour has not been tested with a new account.

Every setup command in steps 7–9 should run as `sbx-runner`. The credential store
and the tool cache are readable only by the account that wrote them, so a
command run as another user would leave the runner unable to read them. If you
cannot run them as `sbx-runner`, run `register` and `tools sync` from your own
(administrator) account with `--user .\sbx-runner`: that also grants the runner
account access. `--user` is optional, but recommended in that case; without it
you will have to run the commands again as `sbx-runner`.

### 7. Create the configuration file

The data directory defaults to `C:\ProgramData\sbx-runner`. Create it from an
administrator shell, and let the runner account write to it:

```powershell
New-Item -ItemType Directory -Force C:\ProgramData\sbx-runner | Out-Null
icacls C:\ProgramData\sbx-runner /grant "sbx-runner:(OI)(CI)M"
```

Then, in the `sbx-runner` shell from step 6, create the configuration file:

```powershell
sbx-runner config init `
  --forgejo.instance https://forgejo.example `
  --forgejo.scope repo `
  --forgejo.owner acme `
  --forgejo.repo widgets `
  --forgejo.labels windows-latest `
  --output C:\ProgramData\sbx-runner\sbx-runner.yml
```

Use `--forgejo.scope instance` (no owner or repo) or `--forgejo.scope org`
(with `--forgejo.owner` only) to match step 5.

Review the file before continuing. Check these values:

- `forgejo.instance`: the base URL of your Forgejo, with `https://`.
- `forgejo.labels`: the labels workflows use in `runs-on`. The sandbox serves
  only these labels. Jobs that need a GPU stay on a different runner.
- `sandbox.network`: `nat` lets the sandbox reach your LAN. `restricted` blocks
  private addresses except the Forgejo instance and `sandbox.allow_hosts`
  (see [Restricted network](configuration.md#restricted-network)).
- `sandbox.memory_in_mb`: optional. Leave it unset to use the platform default.
  Set it if jobs need more memory than that default.
- `timeouts.job`, `timeouts.max_idle`, `timeouts.boot`: the defaults are 3
  hours, 30 minutes and 2 minutes.

Every later command reads this file with `--config`, so keep it in a fixed
location:

```powershell
sbx-runner --config C:\ProgramData\sbx-runner\sbx-runner.yml version
```

If you do not pass `--config`, the command looks in the current directory and
then in `~/.config/forgejo/` and `~/.config/sbx-runner/` of the account running it, which differs
between accounts.

### 8. Provision the tools

Each sandbox starts from a clean Windows image. Everything a job needs must be
listed in `tools.yml`. sbx-runner ships a default list, pinned to checked
versions and hashes:

| Tool | From | Why |
| --- | --- | --- |
| `forgejo-runner` | xget, `Crown0815/Forgejo-runner-windows-builder` | the runner itself |
| `git` | PortableGit from github.com/git-for-windows (pinned URL and hash) | checkouts, and `bash` for `shell: bash` steps |
| `node` | nodejs.org zip (pinned URL and hash) | JavaScript actions such as `actions/checkout` |
| `curl` | curl.se Windows zip (pinned URL and hash) | HTTP transfers in steps |
| `wget` | eternallybored.org zip (pinned URL and hash) | HTTP transfers in steps |
| `unzip`, `zip` | MSYS2 packages (pinned URLs and hashes), unpacked into the git directory | archives in `shell: bash` steps |
| `yq` | winget, `MikeFarah.yq` | YAML processing |
| `jq` | xget, `jqlang/jq` | JSON processing |

Write the defaults, look at them, and add anything else your workflows need:

```powershell
sbx-runner --config C:\ProgramData\sbx-runner\sbx-runner.yml tools init
sbx-runner --config C:\ProgramData\sbx-runner\sbx-runner.yml tools edit
```

`tools init` refuses to overwrite an existing file (`--force` does). `tools edit`
opens the file in `$VISUAL`, `$EDITOR` or notepad and validates it when you
close it. `tools path` prints where the file is.

Then download and verify the tools into the cache, as `sbx-runner`. This runs
`winget` and `xget` on the host (the guest needs neither). winget comes with
Windows 11. xget needs no installation: on first use sbx-runner downloads the
xget release it is pinned to into `<data_dir>\bin`, checks its SHA-256 before
extracting it, and checks it again before every use. A host that cannot reach
GitHub can point `SBX_RUNNER_XGET` at an xget executable it trusts instead.
`doctor` reports both.

```powershell
sbx-runner --config C:\ProgramData\sbx-runner\sbx-runner.yml tools sync
```

From another account, add `--user .\sbx-runner` so the runner account can read
the cache and `bin\`.

Run it again whenever you change `tools.yml`. Files that already match their
hash are not downloaded again. A hash mismatch stops the command and leaves
nothing in the cache for that tool. `tools list` shows what is cached.

To move to newer versions later, `tools update` looks up the newest version of
each winget and xget tool, downloads it to compute the hash, shows the change
and, after you confirm, re-pins `tools.yml`. After upgrading sbx-runner itself,
`tools diff` shows how your file differs from the defaults of the new release.
The format, kinds, profiles and the update rules are in [tools.md](tools.md).

### 9. Register the token

In the `sbx-runner` shell, write the token to a temporary file in that account's
profile, which other standard users cannot read by default. Paste the token where the
placeholder is:

```powershell
Set-Content -Path "$env:USERPROFILE\forgejo-token.txt" -Value "<paste token here>" -NoNewline
```

Then check the Forgejo connection, verify the token, and store it:

```powershell
sbx-runner --config C:\ProgramData\sbx-runner\sbx-runner.yml register --token-file "$env:USERPROFILE\forgejo-token.txt"
```

The command:

1. Checks that Forgejo is reachable and version 15 or newer.
2. Creates a test runner and deletes it again. This proves the token can manage
   runners at the scope you chose. It leaves nothing behind when it succeeds.
3. Stores the token, encrypted with DPAPI, under
   `C:\ProgramData\sbx-runner\credentials`.

From another account, add `--user .\sbx-runner` so the runner account can read
the stored token.

A successful run prints `Verified` and `Stored`. Then delete the plain-text
token file immediately:

```powershell
Remove-Item "$env:USERPROFILE\forgejo-token.txt"
```

If step 2 fails, read the message before you retry. A rejected token usually
means the scope is wrong or the account cannot manage runners at that scope.
If the message says a runner was left behind, it gives the runner's id. Delete
that runner in Forgejo's Actions runner settings for your scope (repository,
organization, or site administration).

### 10. Run the runner

Start it by hand first, as `sbx-runner`, to confirm the loop works:

```powershell
sbx-runner run
```

It creates one ephemeral runner in Forgejo per job, boots a sandbox for it, and
destroys the sandbox afterwards. Before it starts, `run` checks the config file, the stored API
token (it also asks Forgejo to accept it) and `tools.yml`: it says which command to run when the
config or token is missing or rejected, and writes the default `tools.yml` when there is none. It
also downloads any tool missing from the tool cache (`tools sync` does the same ahead of time). It logs to standard error (`--log-level debug`
for more) and stops cleanly on Ctrl+C, after tearing down the current sandbox.

What you will see, per cycle:

- `registered ephemeral runner`, `booting sandbox`, `sandbox ready`: the stages.
- `guest source=bootstrap line=...`: the sandbox's own progress as it installs
  each tool, and `guest source=runner line=...`: the forgejo-runner's output.
- `still waiting for a job` (or `still running a job`) every 30 seconds, with the
  last guest line, so a quiet period is distinguishable from a stuck one.
- `job picked up`, then `cycle finished` when the sandbox is gone.

Check which other runners carry the same label. If an older, non-sandboxed
runner also has `windows-latest`, Forgejo can send a job to it instead of the
sandbox. Give the sandboxed runner its own label in `forgejo.labels` while you
test, or take the label off the old runner.

The runner appears in Forgejo with its labels as soon as it is registered, but
nothing polls for jobs until the tools are installed and the runner has started
inside the sandbox. With the default tools that is a couple of minutes, mostly
Node's MSI installer; a job queued in that time waits for it.

At startup `run` stops any sandbox left over from a crash and deletes leftover
run directories. Windows Sandbox allows one instance per host, so this includes a
sandbox someone started by hand. Pass `--no-cleanup` to make `run` refuse
instead. Run `sbx-runner cleanup` (add `--dry-run` to preview) to do the same
without starting the loop; do not run it while `run` is active. Both also delete runners a crash left in Forgejo (ephemeral,
named `forgejo.name`, created by sbx-runner), so give every host its own `forgejo.name`. `cleanup` needs the stored token, so run
it as `sbx-runner`; `--skip-forgejo` cleans only the host.

```powershell
sbx-runner cleanup --dry-run
# Would remove sandbox 3f2c...
# Would delete Forgejo runner 11 (u-11, offline, created as "windows-sbx")
```

(Sample output; the Forgejo part has not been run against a real Forgejo.)

Only one `run` is allowed per host. A second one logs that another is already active and
exits with code 0, so it never kills the first one's sandbox.

To run it unattended, register it as a Scheduled Task from an **elevated** prompt,
once the manual run works:

```powershell
sbx-runner --config C:\ProgramData\sbx-runner\sbx-runner.yml schedule register --user .\sbx-runner
sbx-runner --config C:\ProgramData\sbx-runner\sbx-runner.yml schedule start
```

Without `--user`, the task runs as the account running `schedule register`.
`register` first prints a list of checks (the host, the account, the data directory)
and registers nothing if one fails. It asks for no password. The task:

- runs `sbx-runner --config <this file> run --log-file <data_dir>\logs\sbx-runner.log` as the account,
  with logon type **Interactive** ("Run only when user is logged on") and limited privileges;
- starts 30 seconds after that account logs on, has no time limit, restarts 3 times a
  minute apart if it fails, and never starts a second instance. There is no startup trigger.

`schedule start` waits to see the task running and fails if it is not, for example because
the account is not logged on. The runner runs in a console window on that account's desktop;
closing the window ends it without cleaning up (`sbx-runner cleanup` removes what is left).

If an earlier version of sbx-runner registered the task (with a stored password), run
`schedule unregister` and `register` again: `status` and `start` point this out. If it
registered a Windows service, delete it with `sc.exe delete sbx-runner` from an elevated prompt.

`register` and `start` need an elevated prompt, and `wsb` has been seen to fail from one (`wsb list` returned
`Cancelled`; it worked from a normal prompt), so they do not run it. They check only that `wsb.exe` is installed.
Check `wsb` itself with `sbx-runner doctor --smoke` from a normal prompt, as `sbx-runner`.

The checks that read the API token, the tool cache and the pinned xget run only when you
register as the account itself, because those belong to it and another account cannot read
them. Otherwise `register` says they were not checked: run `sbx-runner doctor` as `sbx-runner`.

Control the task with:

```powershell
sbx-runner schedule status        # registered? running? how the last run ended (no elevation needed)
sbx-runner schedule stop          # finish the current teardown, then stop (waits up to 4 minutes)
sbx-runner schedule unregister    # stop, then remove
```

`stop` asks `run` to stop the way Ctrl+C does, so the sandbox and the Forgejo runner are
cleaned up. Only if that takes longer than `--timeout` is the task terminated; then run
`sbx-runner cleanup` as the `sbx-runner` account if a sandbox is left. The log is
`<data_dir>\logs\sbx-runner.log`, rotated at 10 MB.

#### Keep the account logged on

Choose how the host keeps the account logged on. sbx-runner configures neither option, and
**neither is yet tested with the runner**.

| Option | How | Trade-off |
| --- | --- | --- |
| Automatic logon | Sysinternals [Autologon](https://learn.microsoft.com/sysinternals/downloads/autologon) for the runner account, so it logs on at boot | recovers from reboots; the host stores the password, and anyone at the console has the account's desktop |
| Sign in and stay signed in | log on at the console or over RDP, then lock or disconnect; do **not** sign out | stores no password; after every reboot someone has to log on again |

Whether a sandbox starts and survives while the session is locked or an RDP session is
disconnected is **not yet verified**. Test it on your host before relying on it: lock or
disconnect, push a job, and check `sbx-runner health`.

### 11. Check the host

```powershell
sbx-runner doctor
```

It checks the Windows edition and build, virtualization, the Windows Sandbox
feature, `wsb.exe`, the stored API token, Forgejo access and version, the tool
cache, and free disk space. Each line is `OK`, `WARN` or `FAIL`, with what to do
about it, and the exit code is non-zero if anything fails. Notes:

- The feature check needs an elevated prompt; without one it warns.
- The Forgejo check creates and deletes one throwaway runner, as `register` does.
- A running sandbox is a warning, which is expected while `run` is active.
- `sbx-runner doctor --smoke` also boots a real sandbox, runs a command in it as
  SYSTEM and stops it. Use it as `sbx-runner`, with no other sandbox running; it
  is the way to find first-run setup problems (DESIGN.md §14, F2).

### 12. Check that it is running well

```powershell
sbx-runner health
```

`run` keeps `<data_dir>\health.json` current. `health` reads it and prints the status, the
current state, the cycle counts and the last cycle, and exits non-zero unless the status is `ok`:

| Status | Meaning | What to do |
| --- | --- | --- |
| `ok` | running; recent cycles did not fail | nothing |
| `failing` | 3 or more cycles in a row could not run a job | read the log; the last error is shown (Forgejo down, sandbox did not boot, tools) |
| `stale` | the file was not updated for 2 minutes (`--stale-after`) | the process has died or is hung, or the account was signed out: `schedule status`, then the log |
| `stopped` | `run` stopped cleanly | `schedule start`, if that is not what you wanted |

A job that fails in Forgejo is not a failing runner; the exit code `health` shows is the sandbox's, not
the job's result. Add `--json` for a machine-readable report. To let a monitor poll the running process
instead, set `health.listen: 127.0.0.1:8099` in the config file: `GET /healthz` then answers 200 when
healthy and 503 otherwise.

## Permissions to check

sbx-runner restricts the folders it creates itself:

- `credentials\` allows only the account that ran `register`, SYSTEM and the
  `--user` account, if given.
- `toolcache\` allows only the account that ran `tools sync`, the `--user`
  account if given, and SYSTEM (read-only for SYSTEM).
- `bin\` (the pinned xget) has the same restriction as `toolcache\`.
- Each run directory under `runs\` allows only the same account and SYSTEM.

`C:\ProgramData\sbx-runner` itself is not restricted yet. Restrict it by hand
to the runner account, SYSTEM and Administrators, so that other users cannot
list or read it:

```powershell
$dir = "C:\ProgramData\sbx-runner"
icacls $dir /inheritance:r /grant:r "*S-1-5-18:(OI)(CI)F" "*S-1-5-32-544:(OI)(CI)F" "sbx-runner:(OI)(CI)F"
```

Then check that the sandbox still starts after the change. SYSTEM needs read
access to every folder mapped into the sandbox.

Do not put signing keys, certificates or other secrets in the tool cache or the
data directory. The sandbox can read them, and so can anyone running as
administrator in the guest.

## Troubleshooting

| Message | Cause | Fix |
| --- | --- | --- |
| `forgejo.scope is required` | the configuration file has no scope | set `forgejo.scope` (step 7) |
| `Forgejo ... is too old` | Forgejo is older than version 15 | upgrade Forgejo to 15 or newer |
| `verify the API token` (401 or 403) | the token lacks permission at this scope | create a token with the needed permissions (step 5) |
| `left behind` | the test runner was created but not deleted | `sbx-runner cleanup` deletes it, or delete the runner id shown in the message (step 9) |
| `not in the tool cache` | the cache was deleted or changed while `run` was going | restart `run`, which refills it, or run `tools sync` (step 8) |
| `winget is not installed` | a winget tool needs `tools sync` or `tools update` on this host | install App Installer from the Microsoft Store, or use a `source:` URL for that tool |
| `install xget ...` fails | no route to GitHub, or the download does not match the pinned hash | fix network access, or set `SBX_RUNNER_XGET` to an xget you trust |
| `sha256 mismatch` | the file differs from the hash in `tools.yml` | re-download from the publisher, check the checksum, and correct the hash |
| `0x80070002` when starting the sandbox | a mapped folder does not exist | create the folder, or remove the mapping |
| `wsb start` fails with `0x80070005` (E_ACCESSDENIED) even though `wsb list` works | a leftover `WindowsSandboxServer.exe` of that account from an earlier sandbox that died | the runner ends that account's `WindowsSandboxServer.exe` processes and retries once by itself (observed on one host; see docs/wsb-findings.md). An idle server with no sandbox is normal and is left alone |
| `CO_E_APPSINGLEUSE` (exit 246) | another sandbox is running | run `sbx-runner cleanup` (or `wsb list --raw` and `wsb stop --id <id>`) |
| `this needs an elevated prompt` | `schedule` was run without elevation | start the terminal with "Run as administrator" |
| `schedule start` says the task is not running | the task's account is not logged on, or `run` exited at once | log the account on; then read the log |
| `the task has logon type Password` | the task was registered by an earlier version | `schedule unregister`, then `schedule register` |
| `wsb start` fails with `0x80070005` on every cycle | `run` is in a session without an interactive logon (a batch or service logon) | start it from the Scheduled Task or a logged-on session |
| `[WARN] api-token-file` or `tool-cache-files` in the `register` or `start` output | you are in an administrator shell, which cannot decrypt another account's token or check its tool cache | run `sbx-runner doctor` as the runner account, or `sbx-runner doctor --user .\sbx-runner` |
| `run failed ... read credential: ... Access is denied` or `cannot write the health file ... Access is denied` | `register` or `tools sync` was run as another account without `--user`, so the runner account cannot read `credentials\`, `toolcache\` or `bin\` | run `register --user .\sbx-runner` and `tools sync --user .\sbx-runner` again from the account that ran them (or as `sbx-runner`) |
| `another sbx-runner run is already active` | a second `run` was started while one is running | expected; `health` and `schedule status` show the first one |
| `listen for health checks on ...` | `health.listen` is already in use | choose another port |
| `bootstrap failed: network policy: could not resolve '<name>'` in the run output | a name in `sandbox.allow_hosts` (or the Forgejo host) does not resolve inside the sandbox | fix the name, use its IP address, or remove it |
| `network policy: rule '<name>' still allows all outbound traffic` | the sandbox image has an outbound allow-all rule the policy does not know to disable | report it; the cycle fails rather than run unrestricted |
| jobs cannot reach an internal package server with `network: restricted` | its private address is not allowed | add it to `sandbox.allow_hosts` |

## Checklist

- [ ] Windows edition and build confirmed (step 1)
- [ ] Virtualization enabled (step 2)
- [ ] Windows Sandbox feature enabled and `wsb list --raw` works (step 3)
- [ ] Runner account `sbx-runner` created (step 4)
- [ ] Forgejo API token created at the chosen scope (step 5)
- [ ] `wsb list --raw` works as `sbx-runner` (step 6)
- [ ] `sbx-runner.yml` created and reviewed (step 7)
- [ ] `tools init` run, `tools.yml` reviewed, and `tools sync` succeeds (step 8)
- [ ] `register` prints `Verified` and `Stored`, and the plain-text token file is deleted (step 9)
- [ ] `C:\ProgramData\sbx-runner` restricted (permissions section)
- [ ] `run` picks up a test job, and the Scheduled Task is registered and started (step 10)
- [ ] The account stays logged on, and a job still runs after a reboot or with the session locked (step 10)
- [ ] `doctor` passes (step 11)
- [ ] `health` says `ok` once the runner has been up for a few minutes (step 12)
