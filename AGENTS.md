# forgejo-sbx-runner Agent Guide

## Layout

- Start with `docs/HANDOFF.md` for the current state and next steps.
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
- **Tests come with the change, not after it.** A new feature or behaviour change adds or updates tests in the
  same change, and a bug fix adds a test that fails without the fix. Use fakes behind the existing interfaces
  (`sandbox.Driver`, `forgejo.Registrar`, `provision.Provisioner`, the `app` seams in `internal/cli`) so tests
  do not need Windows Sandbox or a real Forgejo. Run `go build ./... && go vet ./... && go test ./...` and
  `golangci-lint run ./...` before saying a change is done, and report failures as they are.
- **Docs are updated in the same change as the code.** Touching behaviour means checking and updating, as
  applicable: `docs/setup.md` (operator steps and the command status table), `docs/configuration.md` (any
  config key), `docs/DESIGN.md` (decisions, the package and command tables, verified-vs-unverified notes),
  `docs/wsb-findings.md` (anything learned about `wsb`), and `README.md` (the command list). Do not describe
  something as working unless it was verified; say "not yet tested on a real host" where that is true.
- **Keep `docs/HANDOFF.md` current.** It is the ongoing handoff. At the end of every session, and whenever a
  decision, blocker or next step changes, update its status table, next steps, decisions, and known gaps, and
  its "Last updated" date. Read it first when starting work.
