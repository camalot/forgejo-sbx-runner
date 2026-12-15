# forgejo-sbx-runner Agent Guide

## Layout

- Single Go module. Entrypoint is `cmd/sbx-runner/main.go`; cobra/viper wiring stays thin in `internal/cli/`.
- Package responsibilities are defined in `docs/DESIGN.md` (config, forgejo, sandbox, supervisor, provision, health).
- `.reference/` holds the pre-existing manual setup scripts; it is reference material, not built code.

## Development Commands

- `go build ./...` and `go test ./... -coverprofile=coverage.out` (or `task test`).
- `task fmt:check`, `task lint`, `task vet`, `task tidy:check` are the routine CI subset; `task ci` runs everything.
- `task build-snapshot` runs GoReleaser; `task release:dry-run` renders the scoop manifest into `dist/`.
- Windows is the only supported target (Windows Sandbox). Linux CI jobs cross-compile/lint/vet with `GOOS=windows`; tests run on `windows-latest`. Other sandbox backends (OpenSandbox, Docker Sandbox) are out of scope for now.

## Expectations

- New code includes passing tests; commits follow Conventional Commits (drives `cliff.toml` changelog).
