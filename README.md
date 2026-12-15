# forgejo-sbx-runner

`sbx-runner` is a Windows host supervisor that runs each Forgejo Actions job inside a disposable
Windows Sandbox. See [docs/DESIGN.md](docs/DESIGN.md) for the design.

See [docs/configuration.md](docs/configuration.md) for the configuration file format and defaults.

## Development

Requires Go (see `go.mod`) and [go-task](https://taskfile.dev).

```sh
task build      # bin/sbx-runner.exe
task test       # build + tests with coverage
task ci         # everything ci.yml runs (needs xget for tool installs)
```
