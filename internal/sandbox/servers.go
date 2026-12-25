package sandbox

import "context"

// serverExe is the per-account process that hosts Windows Sandbox. wsb.exe
// starts one on demand. After a sandbox dies abnormally one can stay behind,
// and while it does every `wsb start` fails with E_ACCESSDENIED (0x80070005),
// even from an interactive session. Each failed start from another session can
// leave one more. See docs/wsb-findings.md.
const serverExe = "WindowsSandboxServer.exe"

// ServerReaper finds and ends leftover Windows Sandbox server processes that
// belong to the current account. It never touches another account's processes.
type ServerReaper interface {
	// Servers returns the process ids of the current account's server processes.
	Servers(ctx context.Context) ([]int, error)
	// Kill ends one of them.
	Kill(ctx context.Context, pid int) error
}
