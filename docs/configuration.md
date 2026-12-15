# Configuration

## Generating a config file

`sbx-runner config init` writes a commented `sbx-runner.yml` using the
defaults below plus any values passed as flags. It never prompts.

```powershell
sbx-runner config init --forgejo.instance https://forgejo.example
sbx-runner config init --forgejo.instance https://forgejo.example --sandbox.network restricted
sbx-runner config init --output C:\ProgramData\sbx-runner\sbx-runner.yml
```

The file is written to `./sbx-runner.yml` unless `--output` (`-o`) is given;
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
| `--timeouts.boot` | `timeouts.boot` |
| `--timeouts.max-idle` | `timeouts.max_idle` |
| `--timeouts.job` | `timeouts.job` |

Values are validated before anything is written. `config init` does not read
an existing config file or environment variables.

## Loading

`sbx-runner` reads `sbx-runner.yml` from the current directory, then from
`<user config directory>/sbx-runner/`. Use `--config` to select a specific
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

timeouts:
  boot: 120s
  max_idle: 30m
  job: 3h
```

Defaults use `%ProgramData%\sbx-runner` for host data, `windows-sbx` for the
runner name, `windows-latest` for its label, `nat` networking, a 120-second
sandbox boot timeout, a 30-minute idle limit, a 3-hour job timeout, and the
`base` tool profile, and `instance` for `forgejo.scope`. `forgejo.instance` is required by
commands that connect to Forgejo; they may be omitted for commands that do not
need a connection.

`sandbox.network: restricted` is accepted by the file format but not
implemented yet: the provisioner refuses it rather than silently running with
full network access. Use `nat`.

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

## Tools

Each sandbox starts from a clean Windows image. `tools.yml` lists what to
install into it; see [tools.md](tools.md). `sbx-runner tools sync`
downloads and verifies those tools into `<data_dir>\toolcache`, which is shared
read-only with every sandbox.
