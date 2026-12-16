# How a runner lives and dies

`sbx-runner run` repeats one cycle for the life of the process: register a new
ephemeral runner in Forgejo, boot a Windows Sandbox for it, wait for one job,
then destroy the sandbox. Nothing from a job survives into the next one.

## The cycle

```mermaid
flowchart TD
    A([run starts]) --> P[Preflight: config, API token, tools.yml, Forgejo version and token]
    P --> C[Startup cleanup: stop leftover sandboxes, delete old run dirs]
    C --> R

    subgraph cycle [One cycle, repeated until Ctrl+C]
        R[REGISTER: create ephemeral runner in Forgejo<br/>declare its labels from the host] --> B[BOOT: write run dir, start sandbox with wsb]
        B -->|ready within boot timeout| G[GUEST BOOTSTRAP: install tools from the read-only cache,<br/>start forgejo-runner one-job --wait]
        B -.->|boot timeout| F
        G --> W{WAIT: runner polls Forgejo every 2 s}
        W -->|job fetched| J[RUN: the job executes in the sandbox]
        W -.->|max_idle exceeded| F
        J -->|runner exits| T
        J -.->|job timeout| F
        F[Force stop] --> T
        T[TEARDOWN: read guest report, stop sandbox,<br/>delete the runner in Forgejo, delete run dir] --> R
    end

    T -.->|Ctrl+C or SIGTERM: finish this teardown first| Z([stopped])
```

Dotted lines are the failure and shutdown paths. A cycle that fails backs off
before the next one so a broken host does not spin.

## Who does what

```mermaid
sequenceDiagram
    participant H as Host (sbx-runner)
    participant F as Forgejo
    participant S as Sandbox (guest)
    H->>F: create ephemeral runner (API token)
    F-->>H: id, uuid, runner token
    H->>F: Declare labels (runner token)
    H->>S: wsb start, share run dir (in: token and plan, out: logs and status)
    S-->>H: ready
    H->>S: wsb exec bootstrap.ps1 (as SYSTEM)
    S->>S: install tools from C:\sbx\tools
    S->>F: forgejo-runner one-job --wait, poll for a task
    F-->>S: task (when a workflow is queued)
    S->>S: run the job
    S-->>H: exit code, status.json, logs (streamed live to the host log)
    H->>S: wsb stop
    H->>F: delete runner
```

The host does everything that needs credentials or the network: winget and xget
run on the host only, the API token never enters the sandbox, and the guest only
sees the one-job runner token.

## How long it takes

Measured on the development host with the default tools (two consecutive cycles,
2026-12-15). Guest times come from `bootstrap.log`; the job was a trivial sample
workflow, so **the job step is not representative**.

| Stage | Time | Notes |
| --- | --- | --- |
| Register runner, declare labels | about 0.5 s | Forgejo API calls from the host |
| Boot sandbox | 3.5 to 3.7 s | `wsb start` until the sandbox is ready |
| Guest starts bootstrap | about 5.5 s | from "sandbox ready" to the first guest log line |
| Install tools | 28.3 to 28.4 s | forgejo-runner 0.1 s (curl and wget were added after this measurement), **git 19.9 s (Git installer; now PortableGit, not yet re-timed in the sandbox)**, node (zip) 6.5 s, yq and jq under 0.1 s |
| Runner starts and declares | about 1 s | |
| **Runner online, polling for a job** | **about 38 s** from registering | this is the startup cost of every ephemeral runner |
| Job | varies | about 4 s for the sample workflow (fetched at 17:26:41, exited 17:26:46) |
| Teardown | about 2 s | runner exit to sandbox stopped and reported |
| Next cycle registers | about 0.5 s later | so a new runner is created right after the old one ends |

```mermaid
gantt
    title One cycle, seconds from registering the runner (sample job)
    dateFormat  HH:mm:ss
    axisFormat  %M:%S
    section Host
    Register and declare labels   :a1, 00:00:00, 1s
    Boot sandbox                  :a2, after a1, 4s
    section Guest
    Guest starts bootstrap        :b1, after a2, 5s
    Install git (PortableGit)             :b2, after b1, 20s
    Install node (zip)            :b3, after b2, 7s
    Install yq, jq, start runner  :b4, after b3, 2s
    Waiting for a job (varies)    :crit, b5, after b4, 30s
    Job (sample workflow)         :active, b6, after b5, 4s
    section Host
    Teardown                      :a3, after b6, 2s
```

The wait bar is arbitrary: it is however long it takes for a job to be queued.
With a job already queued, a runner picks it up about 38 s after it registers.

### What this means for queued jobs

- A runner appears online in Forgejo only after the tools are installed (about
  38 s), because nothing polls before then. Between jobs there is a gap of about
  40 s (2 s teardown plus the next startup) in which no runner is polling; a job
  queued in that gap waits for it.
- Git is the largest part of the startup: 19.9 s with the Git installer (measured above). Git is now PortableGit, which took 19.5 s to extract on the dev host (not yet timed in a sandbox), so expect about the same. Node dropped from
  about 135 s to 6.5 s when it moved from the MSI to a pinned zip.
- Your numbers will differ with the tool list, disk and antivirus. Run
  `sbx-runner run` and read the `bootstrap finished in ...` line.

## Where the pieces are

| Stage | Code |
| --- | --- |
| Preflight | `internal/cli/preflight.go`, `internal/cli/run.go` |
| Cycle loop, timeouts, backoff | `internal/supervisor` |
| Run directory, tool cache, `bootstrap.ps1`, guest logs | `internal/provision` |
| `wsb` start, exec, stop | `internal/sandbox` |
| Runner create, labels, delete | `internal/forgejo` |

See [DESIGN.md](DESIGN.md) for the decisions behind this and
[setup.md](setup.md) for what the log lines mean.
