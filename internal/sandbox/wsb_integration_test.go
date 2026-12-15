package sandbox

import (
	"context"
	"os"
	"testing"
	"time"
)

// TestWSBIntegration boots a real Windows Sandbox. It is skipped unless
// SBX_WSB_INTEGRATION=1 because it needs Windows Sandbox, takes about a
// minute, and uses several GB of RAM. It refuses to run if a sandbox is
// already running, and only ever stops the one it started.
func TestWSBIntegration(t *testing.T) {
	if os.Getenv("SBX_WSB_INTEGRATION") != "1" {
		t.Skip("set SBX_WSB_INTEGRATION=1 to boot a real Windows Sandbox")
	}

	d := NewWSB(WSBOptions{})
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	if err := d.Preflight(ctx); err != nil {
		t.Fatalf("Preflight: %v", err)
	}

	const config = `<Configuration><VGpu>Disable</VGpu><Networking>Disable</Networking>` +
		`<ClipboardRedirection>Disable</ClipboardRedirection><AudioInput>Disable</AudioInput>` +
		`<VideoInput>Disable</VideoInput><PrinterRedirection>Disable</PrinterRedirection></Configuration>`

	bootCtx, bootCancel := context.WithTimeout(ctx, 120*time.Second)
	defer bootCancel()
	h, err := d.Start(bootCtx, Spec{ConfigXML: config})
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), time.Minute)
		defer stopCancel()
		if err := d.Stop(stopCtx, h); err != nil {
			t.Errorf("Stop: %v", err)
		}
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if h.ID == "" {
		t.Fatal("Start returned no handle")
	}

	tests := []struct {
		name string
		cmd  Command
		want int
	}{
		{"exit zero", Command{Line: "cmd /c exit 0"}, 0},
		{"exit code is returned", Command{Line: "cmd /c exit 7"}, 7},
		{"working directory", Command{
			Line:    `powershell -NoProfile -Command "if ((Get-Location).Path -eq 'C:\Windows') { exit 5 } else { exit 6 }"`,
			WorkDir: `C:\Windows`,
		}, 5},
		{"quoted arguments survive", Command{
			Line: `powershell -NoProfile -Command "if ('a b' -eq 'a b') { exit 3 } else { exit 4 }"`,
		}, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := d.Exec(ctx, h, tt.cmd)
			if err != nil || got != tt.want {
				t.Fatalf("Exec = %d, %v; want %d", got, err, tt.want)
			}
		})
	}

	if _, err := d.Exec(ctx, h, Command{Line: `C:\does-not-exist.exe`}); err == nil {
		t.Error("Exec of a missing executable should be an error")
	}

	if err := d.Stop(ctx, h); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := d.Stop(ctx, h); err != nil {
		t.Fatalf("second Stop must be idempotent: %v", err)
	}
	if err := d.Preflight(ctx); err != nil {
		t.Fatalf("host not clean after Stop: %v", err)
	}
}
