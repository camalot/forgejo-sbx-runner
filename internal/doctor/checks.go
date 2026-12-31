package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/camalot/forgejo-sbx-runner/internal/config"
	"github.com/camalot/forgejo-sbx-runner/internal/credential"
	"github.com/camalot/forgejo-sbx-runner/internal/provision"
	"github.com/camalot/forgejo-sbx-runner/internal/sandbox"
)

// MinBuild is the first Windows 11 build that ships the wsb.exe CLI (24H2).
const MinBuild = 26100

// Free-space thresholds for the volume holding data_dir. Each sandbox cycle
// writes a run directory, and the tool cache can be large.
const (
	warnFreeBytes = 20 << 30
	failFreeBytes = 5 << 30
)

// ForgejoChecker is the part of the Forgejo client the checks use.
type ForgejoChecker interface {
	CheckVersion(ctx context.Context) (string, error)
	VerifyAccess(ctx context.Context) error
}

// Env is everything the checks touch outside this process. Tests replace it.
type Env struct {
	Config config.Config

	// PowerShell runs a script and returns its standard output. The default
	// uses Windows PowerShell, which every supported host has.
	PowerShell func(ctx context.Context, script string) (string, error)
	// LookPath finds an executable on PATH. The default is exec.LookPath.
	LookPath func(name string) (string, error)

	// Sandbox lists running sandboxes. Nil skips the wsb checks.
	Sandbox sandbox.Lister
	// Token loads the stored API token.
	Token func() (string, error)
	// XGet locates the pinned xget. Nil skips the xget check.
	XGet *provision.XGetProvider
	// Forgejo builds a client for the token. Nil skips the Forgejo checks.
	Forgejo func(token string) (ForgejoChecker, error)
	// Stat reads file metadata. The default is os.Stat; tests replace it.
	Stat func(path string) (os.FileInfo, error)
}

func (e *Env) stat(path string) (os.FileInfo, error) {
	if e.Stat != nil {
		return e.Stat(path)
	}
	return os.Stat(path)
}

func (e *Env) ps(ctx context.Context, script string) (string, error) {
	if e.PowerShell != nil {
		return e.PowerShell(ctx, script)
	}
	return runPowerShell(ctx, script)
}

func (e *Env) lookPath(name string) (string, error) {
	if e.LookPath != nil {
		return e.LookPath(name)
	}
	return exec.LookPath(name)
}

func runPowerShell(ctx context.Context, script string) (string, error) {
	// The script is built by this package from fixed text and a drive root, never from user input.
	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script) //nolint:gosec // G204: see above
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			// PowerShell errors run to many lines; the first says what happened.
			first, _, _ := strings.Cut(strings.TrimSpace(string(ee.Stderr)), "\n")
			return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(first))
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// Checks returns the standard checks, in the order they should run.
func Checks(e Env) []Check {
	checks := []Check{
		{"windows", e.checkWindows},
		{"virtualization", e.checkVirtualization},
		{"sandbox-feature", e.checkFeature},
		{"wsb", e.checkWSB},
		{"api-token", e.checkToken},
		{"forgejo", e.checkForgejo},
		{"tools", e.checkTools},
		{"xget", e.checkXGet},
		{"winget", e.checkWinget},
		{"disk", e.checkDisk},
	}
	return checks
}

// Smoke returns a check that boots a real sandbox, runs a command in it as
// SYSTEM and stops it. It is slow and needs the host to be free, so it is
// opt-in. It is also the only way to see first-run setup problems (F2).
func Smoke(drv sandbox.Driver, boot time.Duration) Check {
	return Check{Name: "sandbox-smoke", Run: func(ctx context.Context) (Status, string) {
		ctx, cancel := context.WithTimeout(ctx, boot)
		defer cancel()
		start := time.Now()

		// Start probes `wsb exec -r System` until the guest answers, so a
		// successful Start already proves the System exec path.
		h, err := drv.Start(ctx, sandbox.Spec{ConfigXML: smokeConfig})
		// Stop needs its own context: ctx may have just expired.
		stopCtx, stopCancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer stopCancel()
		stopErr := drv.Stop(stopCtx, h)

		switch {
		case err != nil:
			detail := "could not boot a sandbox: " + err.Error()
			if strings.Contains(err.Error(), "sandbox_setup_incomplete") {
				detail += " (first-run setup: start Windows Sandbox once as the account sbx-runner runs as, then retry)"
			}
			if stopErr != nil {
				detail += "; and stopping it failed: " + stopErr.Error()
			}
			return Fail, detail
		case stopErr != nil:
			return Fail, "booted a sandbox but could not stop it: " + stopErr.Error()
		}
		return OK, fmt.Sprintf("booted a sandbox, ran a command as SYSTEM and stopped it in %.0fs", time.Since(start).Seconds())
	}}
}

// smokeConfig is a locked-down sandbox with no shared folders.
const smokeConfig = `<Configuration>` +
	`<VGpu>Disable</VGpu><Networking>Disable</Networking>` +
	`<ClipboardRedirection>Disable</ClipboardRedirection><PrinterRedirection>Disable</PrinterRedirection>` +
	`<AudioInput>Disable</AudioInput><VideoInput>Disable</VideoInput>` +
	`</Configuration>`

type osInfo struct {
	EditionID string `json:"EditionID"`
	Build     string `json:"CurrentBuildNumber"`
}

func (e *Env) checkWindows(ctx context.Context) (Status, string) {
	out, err := e.ps(ctx, `Get-ItemProperty 'HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion' | Select-Object EditionID,CurrentBuildNumber | ConvertTo-Json -Compress`)
	if err != nil {
		return Warn, "could not read the Windows edition and build: " + err.Error()
	}
	var info osInfo
	if err := json.Unmarshal([]byte(out), &info); err != nil {
		return Warn, fmt.Sprintf("could not parse the Windows edition and build from %q", out)
	}
	return judgeWindows(info)
}

func judgeWindows(info osInfo) (Status, string) {
	build, err := strconv.Atoi(info.Build)
	if err != nil {
		return Warn, fmt.Sprintf("unreadable build number %q (edition %s)", info.Build, info.EditionID)
	}
	desc := fmt.Sprintf("%s, build %d", info.EditionID, build)
	if !editionHasSandbox(info.EditionID) {
		return Fail, desc + ": Windows Sandbox needs Pro, Enterprise or Education (not Home, not Server)"
	}
	if build < MinBuild {
		return Fail, fmt.Sprintf("%s: wsb.exe needs build %d (24H2) or newer", desc, MinBuild)
	}
	return OK, desc
}

// editionHasSandbox reports whether the edition can run Windows Sandbox:
// Pro, Pro for Workstations, Pro Education, Enterprise, Education.
func editionHasSandbox(id string) bool {
	for _, p := range []string{"Professional", "Enterprise", "Education"} {
		if strings.HasPrefix(id, p) {
			return true
		}
	}
	return false
}

func (e *Env) checkVirtualization(ctx context.Context) (Status, string) {
	out, err := e.ps(ctx, `$h=(Get-CimInstance Win32_ComputerSystem).HypervisorPresent; $f=(Get-CimInstance Win32_Processor | Select-Object -First 1).VirtualizationFirmwareEnabled; "$h $f"`)
	if err != nil {
		return Warn, "could not query virtualization: " + err.Error()
	}
	f := strings.Fields(out)
	if len(f) != 2 {
		return Warn, fmt.Sprintf("unexpected virtualization output %q", out)
	}
	hypervisor, firmware := strings.EqualFold(f[0], "True"), strings.EqualFold(f[1], "True")
	switch {
	case firmware:
		return OK, "enabled in firmware"
	case hypervisor:
		// With a hypervisor running, Windows hides the firmware flag.
		return OK, "a hypervisor is running, so virtualization is on"
	default:
		return Fail, "virtualization is off: enable it in firmware (and nested virtualization if this host is a VM)"
	}
}

func (e *Env) checkFeature(ctx context.Context) (Status, string) {
	out, err := e.ps(ctx, `(Get-WindowsOptionalFeature -Online -FeatureName Containers-DisposableClientVM -ErrorAction Stop).State`)
	if err != nil {
		return Warn, "could not read the feature state (this needs an elevated prompt): " + err.Error()
	}
	if strings.EqualFold(out, "Enabled") {
		return OK, "Containers-DisposableClientVM is enabled"
	}
	return Fail, fmt.Sprintf("Containers-DisposableClientVM is %q: run `Enable-WindowsOptionalFeature -Online -FeatureName Containers-DisposableClientVM -All` and reboot", out)
}

func (e *Env) checkWSB(ctx context.Context) (Status, string) {
	if e.Sandbox == nil {
		return Warn, "not checked"
	}
	path, err := e.lookPath("wsb.exe")
	if err != nil {
		return Fail, "wsb.exe is not on PATH: enable the Windows Sandbox feature and open Windows Sandbox once"
	}
	running, err := e.Sandbox.List(ctx)
	if err != nil {
		detail := fmt.Sprintf("%s did not run: %v", path, err)
		if strings.Contains(err.Error(), "Cancelled") {
			// Seen 2026-12-16: `wsb list` returned Cancelled from an elevated prompt and worked from a normal one.
			detail += ". If this prompt is elevated (Run as administrator), try again from a normal prompt: wsb appears not to work elevated"
		}
		return Fail, detail
	}
	if len(running) > 0 {
		ids := make([]string, len(running))
		for i, h := range running {
			ids[i] = h.ID
		}
		return Warn, fmt.Sprintf("%s works, but a sandbox is running (%s): expected while `sbx-runner run` is active, otherwise run `sbx-runner cleanup`", path, strings.Join(ids, ", "))
	}
	return OK, path + " works and no sandbox is running"
}

func (e *Env) checkToken(context.Context) (Status, string) {
	if e.Token == nil {
		return Warn, "not checked"
	}
	if _, err := e.Token(); err != nil {
		if errors.Is(err, credential.ErrNotFound) {
			return Fail, "no API token is stored: run `sbx-runner register`"
		}
		return Fail, "the stored API token could not be read (was it saved by a different account?): " + err.Error()
	}
	return OK, "an API token is stored"
}

func (e *Env) checkForgejo(ctx context.Context) (Status, string) {
	if e.Forgejo == nil || e.Token == nil {
		return Warn, "not checked"
	}
	cfg := e.Config
	if err := cfg.ValidateForRun(); err != nil {
		return Fail, err.Error()
	}
	token, err := e.Token()
	if err != nil {
		return Fail, "no usable API token, so Forgejo access was not checked"
	}
	client, err := e.Forgejo(token)
	if err != nil {
		return Fail, err.Error()
	}
	version, err := client.CheckVersion(ctx)
	if err != nil {
		return Fail, fmt.Sprintf("%s: %v", cfg.Forgejo.Instance, err)
	}
	// This creates and deletes a throwaway runner, the same test `register` does.
	if err := client.VerifyAccess(ctx); err != nil {
		return Fail, fmt.Sprintf("Forgejo %s is reachable, but the token cannot manage runners at scope %s: %v", version, cfg.Forgejo.Scope, err)
	}
	return OK, fmt.Sprintf("Forgejo %s at %s; the token can create and delete runners", version, cfg.Forgejo.Instance)
}

func (e *Env) checkTools(context.Context) (Status, string) {
	cfg := e.Config
	manifest, err := provision.LoadManifest(cfg.ToolsManifestPath())
	if err != nil {
		return Fail, err.Error()
	}
	tools, err := manifest.SelectFor(provision.HostArch(), cfg.Tools.Profiles)
	if err != nil {
		return Fail, err.Error()
	}
	if len(tools) == 0 {
		return Fail, fmt.Sprintf("no tools in profiles %v in %s", cfg.Tools.Profiles, cfg.ToolsManifestPath())
	}
	var missing []string
	for _, t := range tools {
		if fi, err := os.Stat(t.CachePath(cfg.ToolCacheDir())); err != nil || fi.Size() == 0 {
			missing = append(missing, t.Name+" "+t.Version)
		}
	}
	if len(missing) > 0 {
		return Fail, "not in the tool cache: " + strings.Join(missing, ", ") + ": run `sbx-runner tools sync`"
	}
	return OK, fmt.Sprintf("%d tools cached for profiles %v", len(tools), cfg.Tools.Profiles)
}

func (e *Env) checkDisk(ctx context.Context) (Status, string) {
	dir := e.Config.DataDir
	// The volume must exist to be measured; use the nearest existing parent.
	probe := dir
	for {
		if _, err := os.Stat(probe); err == nil {
			break
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			break
		}
		probe = parent
	}
	root := filepath.VolumeName(probe) + `\`
	out, err := e.ps(ctx, fmt.Sprintf(`[System.IO.DriveInfo]::new('%s').AvailableFreeSpace`, strings.ReplaceAll(root, "'", "''")))
	if err != nil {
		return Warn, "could not read free space: " + err.Error()
	}
	free, err := strconv.ParseUint(out, 10, 64)
	if err != nil {
		return Warn, fmt.Sprintf("unexpected free-space output %q", out)
	}
	gib := float64(free) / (1 << 30)
	switch {
	case free < failFreeBytes:
		return Fail, fmt.Sprintf("%.1f GiB free on %s; at least %d GiB is needed", gib, root, failFreeBytes>>30)
	case free < warnFreeBytes:
		return Warn, fmt.Sprintf("%.1f GiB free on %s; %d GiB or more is recommended", gib, root, warnFreeBytes>>30)
	}
	return OK, fmt.Sprintf("%.1f GiB free on %s", gib, root)
}

func (e *Env) checkXGet(context.Context) (Status, string) {
	if e.XGet == nil {
		return Warn, "not checked"
	}
	state, path := e.XGet.Status()
	switch state {
	case provision.XGetReady:
		return OK, fmt.Sprintf("pinned xget %s at %s", e.XGet.Pin.Version, path)
	case provision.XGetOverride:
		return Warn, fmt.Sprintf("using %s=%s, which is not the pinned version %s and is not verified", provision.XGetEnv, path, e.XGet.Pin.Version)
	}
	return Warn, fmt.Sprintf("pinned xget %s is not installed yet; `sbx-runner tools sync` downloads it to %s and checks its SHA-256", e.XGet.Pin.Version, path)
}

// checkWinget matters only when the manifest has winget tools. A cache that is
// already complete does not need it, so a missing winget is a warning.
func (e *Env) checkWinget(context.Context) (Status, string) {
	cfg := e.Config
	manifest, err := provision.LoadManifest(cfg.ToolsManifestPath())
	if err != nil {
		return Warn, "not checked: the tools manifest could not be read (see the tools check)"
	}
	uses := false
	selected, _ := manifest.SelectFor(provision.HostArch(), cfg.Tools.Profiles) // a missing build is the tools check's to report
	for _, t := range selected {
		uses = uses || t.Winget != ""
	}
	if !uses {
		return OK, "not needed: no selected tool comes from winget"
	}
	path, err := e.lookPath("winget.exe")
	if err != nil {
		return Warn, "winget is not on PATH but tools come from it: `tools sync` and `tools update` need it on this host (the sandbox does not)"
	}
	return OK, path
}
