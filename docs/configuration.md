# Configuration

## Generating a config file

`sbx-runner config init` writes a commented `sbx-runner.yml` using the
defaults below plus any values passed as flags. It never prompts.

```powershell
sbx-runner config init --forgejo.instance https://forgejo.example
sbx-runner config init --forgejo.instance https://forgejo.example --sandbox.network restricted
sbx-runner config init --output C:\ProgramData\sbx-runner\sbx-runner.yml
```

The file is written to `~/.config/forgejo/sbx-runner.yml` (that literal path, under
`%USERPROFILE%` on Windows, not `%AppData%`) unless `--output` (`-o`) is given;
missing parent directories are created. An existing file is never replaced
unless `--force` is passed. Without `--forgejo.instance` the file is still
written, with that key commented out, and a note is printed; set it before
running commands that connect to Forgejo.

There is one flag per setting, named after its YAML path, with underscores
written as hyphens:

| Flag | YAML key |
| --- | --- |
| `--data-dir` | `data_dir` |
| `--forgejo.instance` | `forgejo.instance` |
| `--forgejo.name` | `forgejo.name` |
| `--forgejo.labels` (comma-separated or repeated) | `forgejo.labels` |
| `--forgejo.scope` | `forgejo.scope` |
| `--forgejo.owner` | `forgejo.owner` |
| `--forgejo.repo` | `forgejo.repo` |
| `--tools.manifest` | `tools.manifest` |
| `--tools.profiles` (comma-separated or repeated) | `tools.profiles` |
| `--sandbox.memory-in-mb` | `sandbox.memory_in_mb` |
| `--sandbox.network` | `sandbox.network` |
| `--sandbox.allow-hosts` | `sandbox.allow_hosts` |
| `--log.file` | `log.file` |
| `--log.max-size-mb` | `log.max_size_mb` |
| `--log.max-files` | `log.max_files` |
| `--health.listen` | `health.listen` |
| `--metrics.listen` | `metrics.listen` |
| `--timeouts.boot` | `timeouts.boot` |
| `--timeouts.max-idle` | `timeouts.max_idle` |
| `--timeouts.job` | `timeouts.job` |

Values are validated before anything is written. `config init` does not read
an existing config file or environment variables.

## Loading

`sbx-runner` reads `sbx-runner.yml` from the current directory, then from
`~/.config/forgejo/`, then `~/.config/sbx-runner/`. Use `--config` to select a specific
file. Environment variables use the `SBX_RUNNER_` prefix, with nested keys
separated by underscores (for example, `SBX_RUNNER_FORGEJO_INSTANCE`).
Command-line flags take precedence over environment variables and the file.

Example:

```yaml
data_dir: C:\ProgramData\sbx-runner

forgejo:
  instance: https://forgejo.example/
  name: windows-sbx
  labels:
    - windows-latest
  scope: instance    # instance (the default), org or repo
  # owner: acme      # organization, or repository owner (scope org or repo)
  # repo: widgets    # repository name (scope repo)

tools:
  # manifest: C:\ProgramData\sbx-runner\tools.yml   # default: <data_dir>\tools.yml
  profiles:
    - base

sandbox:
  # Windows Sandbox defaults to its platform memory allocation when omitted.
  # memory_in_mb: 8192
  network: nat # nat or restricted
  # With network: restricted the guest can reach the public internet and the Forgejo instance,
  # but not private addresses. List anything else it needs on a private network.
  # allow_hosts:
  #   - packages.internal.example
  #   - 10.20.0.0/24

timeouts:
  boot: 120s
  max_idle: 30m
  job: 3h

log:
  # Also write the log to this file, rotated. `schedule register` and `service register`
  # pass --log-file <data_dir>\logs\sbx-runner.log (or this path) because a task or service
  # has no console.
  # file: C:\ProgramData\sbx-runner\logs\sbx-runner.log
  max_size_mb: 10
  max_files: 5

health:
  # Serve GET /healthz on a loopback address while `run` is active. Off when omitted.
  # listen: 127.0.0.1:8099
```

Defaults use `%ProgramData%\sbx-runner` for host data, `windows-sbx` for the
runner name, `windows-latest` for its label, `nat` networking, a 120-second
sandbox boot timeout, a 30-minute idle limit, a 3-hour job timeout, and the
`base` tool profile, and `instance` for `forgejo.scope`. `forgejo.instance` is required by
commands that connect to Forgejo; they may be omitted for commands that do not
need a connection.

## Restricted network

By default (`sandbox.network: nat`) the sandbox sits behind a virtual NAT and can
reach everything the host can, **including other machines on your LAN**. On the
development host a default sandbox could open SSH, SMB and HTTP connections to
LAN machines.

`sandbox.network: restricted` makes `bootstrap.ps1` apply guest firewall rules
before it installs any tool or starts the runner:

- Allowed: the public internet (everything outside the ranges below), DNS to the
  guest's resolvers, the Forgejo instance (always, by host name or address), and
  every entry in `sandbox.allow_hosts`.
- Blocked: private and local address ranges: `10.0.0.0/8`, `172.16.0.0/12`,
  `192.168.0.0/16`, `169.254.0.0/16` (link-local), `100.64.0.0/10` (CGNAT, which
  includes Tailscale), IPv6 outside `2000::/3`, and multicast. The NAT gateway,
  which is the host, is inside `172.16.0.0/12`, so the guest cannot reach host
  services either, except DNS on port 53.

```yaml
forgejo:
  instance: https://git.corp.example   # always allowed, even if it is 10.x
sandbox:
  network: restricted
  allow_hosts:
    - packages.corp.example            # a name: resolved in the guest when the cycle starts
    - 10.20.30.40                      # an address
    - 10.50.0.0/24                     # a range
```

Each entry is a host name, an IP address or a CIDR range: no URLs, ports or
wildcards (the file is refused with the entry's position if one is malformed).
All ports on an allowed address are open. Names are resolved once per cycle, so
a name whose address changes mid-job is not followed; this only matters for
private destinations, since public addresses are already allowed. `allow_hosts`
is ignored with `nat`.

If a name in the list does not resolve, or the firewall cannot be configured,
the cycle fails (exit code 70 in `status.json`, with the name in the error)
instead of running unrestricted.

This is **defence in depth, not a boundary**: a job runs as an administrator in
the guest and can remove the rules. It stops accidental and opportunistic
access to the LAN, not a job written to defeat it. It adds roughly 5-6 seconds
to each cycle's bootstrap. Verified in a real Windows Sandbox on one host (see
[wsb-findings.md](wsb-findings.md)); not yet run under the service account.

## Forgejo access

Each job runs on a new single-use (ephemeral) runner that the host creates
through the Forgejo API and deletes afterwards. This needs an **API token**,
not a runner registration token, because the runner endpoints
(`POST /api/v1/.../actions/runners` and `DELETE .../runners/{id}`) take an API
token. Forgejo 15 or newer is required.

`forgejo.scope` decides where the runners are created, and so which API
endpoints are used and which jobs they can pick up:

| `scope` | Endpoint prefix | Also needs |
| --- | --- | --- |
| `instance` | `/api/v1/admin/actions/runners` | an administrator's token |
| `org` | `/api/v1/orgs/{owner}/actions/runners` | `forgejo.owner` |
| `repo` | `/api/v1/repos/{owner}/{repo}/actions/runners` | `forgejo.owner`, `forgejo.repo` |

Prefer the narrowest scope that serves your jobs. A token that can manage
runners is a powerful credential; the sandbox never receives it, only the
single-use runner token for the job at hand.

```powershell
sbx-runner register --token-file C:\secure\forgejo-token.txt
Get-Content token.txt | sbx-runner register --token-stdin
```

`register` checks that Forgejo is reachable and recent enough, then creates and
immediately deletes a test runner to prove the token can do both at the
configured scope (skip this with `--skip-verify`). Only then is the token
stored, encrypted with DPAPI at machine scope, under
`<data_dir>\credentials`. The folder is limited to the account that ran
`register` and SYSTEM. The token is read from a file or standard input and is
deliberately not accepted as a flag, so it does not appear in process listings
or shell history. Run `register` as the same account that runs the supervisor.

## Logging and health

`run` always logs to standard error. `run --log-file <path>` (or `log.file`) also writes the log to a file that is
rotated when it reaches `log.max_size_mb` megabytes: the old file becomes `<file>.1`, `.1` becomes `.2`, and so on,
and `log.max_files` rotated files are kept (default 10 MB and 5 files). A Scheduled Task or service has no console, so
`schedule register` and `service register` pass `--log-file` (`log.file` if set, otherwise
`<data_dir>\logs\sbx-runner.log`); under the Service Control Manager the log goes to the file only. The log
contains no tokens, but it does contain the guest's output.

While `run` is active it keeps `<data_dir>\health.json` current, and `sbx-runner health` reads it and exits non-zero
unless the runner is healthy. `health.listen` additionally serves `GET /healthz` from the running process: 200 when
healthy, 503 otherwise, with the report as JSON. The address must be a loopback address (`127.0.0.1`, `[::1]` or
`localhost`) because the endpoint has no authentication, and a port that is already taken stops `run` at startup.

## Metrics

`metrics.listen` (off by default) serves Prometheus metrics at `GET /metrics` from the running process. Like
`health.listen` it must be a loopback address (no authentication), must differ from `health.listen`, and a port that is
taken stops `run` at startup.

```yaml
metrics:
  listen: 127.0.0.1:9099
```

Prometheus scrape config (the scraper must run on this host, or use a local forwarder; not yet tested on a real host):

```yaml
scrape_configs:
  - job_name: sbx-runner
    static_configs:
      - targets: ["127.0.0.1:9099"]
```

| Metric | Type | Meaning |
| --- | --- | --- |
| `sbx_runner_build_info{version}` | gauge | always 1 |
| `sbx_runner_start_time_seconds` | gauge | when this process started |
| `sbx_runner_state{state}` | gauge | 1 for the current state (`registering`, `booting`, `waiting-for-job`, `running-job`, `tearing-down`, `backing-off`, `stopped`) |
| `sbx_runner_state_duration_seconds{state}` | histogram | time per visit to a state; `running-job` is the job duration, `waiting-for-job` includes the tool installs and the wait for a job |
| `sbx_runner_cycles_total{outcome}` | counter | finished cycles: `job`, `idle-timeout`, `job-timeout`, `failed`, `canceled`. A cycle is **not** a job: most cycles end in `idle-timeout` or `failed` without running one |
| `sbx_runner_jobs_handled_total` | counter | jobs this runner picked up, whatever their result (Forgejo has the result). Use this for "how many jobs did this host run" |
| `sbx_runner_bootstrap_seconds` | gauge | guest bootstrap time (tool installs) of the latest cycle that reported it; 0 until one has |
| `sbx_runner_bootstrap_duration_seconds` | histogram | the same, per cycle. A cycle whose bootstrap never finished reports nothing and is not counted. DESIGN.md §8.1 budgets 60 s |
| `sbx_runner_consecutive_failures` | gauge | cycles in a row that could not run a job or failed teardown (what `health` calls `failing` at 3) |
| `sbx_runner_teardown_failures_total` | counter | cycles whose teardown left something behind |
| `sbx_runner_last_success_timestamp_seconds` | gauge | last cycle that did not fail; 0 if none |

Go runtime and process metrics (`go_*`, `process_*`) are included.

**Every series carries two labels** so one dashboard can cover several hosts: `runner` (the `forgejo.name` value) and
`runner_labels` (the `forgejo.labels` joined by commas, for example `windows-latest,gpu`). The labels are one string, so
filter with a regular expression, anchored on the commas so that `gpu` does not match `gpu-large`:

```promql
sbx_runner_jobs_handled_total{runner_labels=~"(.*,)?gpu(,.*)?"}
sum by (runner) (increase(sbx_runner_jobs_handled_total[1d]))
histogram_quantile(0.9, sum by (le) (rate(sbx_runner_bootstrap_duration_seconds_bucket{runner="host-a"}[1h])))
```

Give each host a different `forgejo.name`, or their series are indistinguishable.
 A cycle whose job fails in Forgejo is still
`outcome="job"`: the exit code is not the job's result (DESIGN.md §14.2). Example alerts:

```yaml
- alert: SbxRunnerFailing
  expr: sbx_runner_consecutive_failures >= 3
  for: 5m
- alert: SbxRunnerDown
  expr: absent(sbx_runner_build_info)
  for: 5m
```

## Tools

Each sandbox starts from a clean Windows image. `tools.yml` lists what to
install into it; see [tools.md](tools.md). `sbx-runner tools sync`
downloads and verifies those tools into `<data_dir>\toolcache`, which is shared
read-only with every sandbox.
