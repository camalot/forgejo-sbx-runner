# forgejo-sbx-runner Agent Guide

## Layout

- Single Go module. Entrypoint is `cmd/sbx-runner/main.go`; cobra/viper wiring stays thin in `internal/cli/`.
- Package responsibilities are defined in `docs/DESIGN.md` (config, forgejo, sandbox, supervisor, provision, health).
- `.reference/` holds the pre-existing manual setup scripts; it is reference material, not built code.

## Development Commands

- `go build ./...` and `go test ./... -coverprofile=coverage.out` (or `task test`).
- `task fmt:check`, `task lint`, `task vet`, `task tidy:check` are the routine CI subset; `task ci` runs everything.
- `task build-snapshot` runs GoReleaser; `task release:dry-run` renders the scoop manifest into `dist/`.
- OS-specific code uses Go filename suffixes (`*_windows.go`, `*_other.go`); CI tests on Windows and Ubuntu.

## Expectations

- New code includes passing tests; commits follow Conventional Commits (drives `cliff.toml` changelog).
