# forgejo-sbx-runner

`sbx-runner` is a Windows host supervisor that runs each Forgejo Actions job inside a disposable
Windows Sandbox. See [docs/DESIGN.md](docs/DESIGN.md) for the design.

Commands: `config init`, `register`, `tools`, `run`, `cleanup`, `doctor`, `health`, `schedule`, `version`. `sbx-runner help` lists the setup steps from a fresh host to `run`.
`schedule` (`register`, `unregister`, `start`, `stop`, `status`) runs it unattended as a Scheduled Task (not yet tested on a real host); `health` says whether it is running well.

**The runner needs a logged-on session.** Windows Sandbox does not start without one, so the account that runs `sbx-runner` has to stay logged on, and there is no Windows service.

 [docs/runner-flow.md](docs/runner-flow.md) shows the life of a runner, with startup timings. See [docs/setup.md](docs/setup.md) to set up a host and
[docs/HANDOFF.md](docs/HANDOFF.md) for the current state of the work.

See [docs/configuration.md](docs/configuration.md) for the configuration file format and defaults, including the optional Prometheus metrics endpoint (`metrics.listen`) and the `restricted` sandbox network policy that keeps jobs off your LAN.

## Development

Requires Go (see `go.mod`) and [go-task](https://taskfile.dev).

```sh
task build      # bin/sbx-runner.exe
task test       # build + tests with coverage
task ci         # everything ci.yml runs (needs xget for tool installs)
```
