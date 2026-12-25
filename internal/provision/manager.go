package provision

import (
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/camalot/forgejo-sbx-runner/internal/config"
	"github.com/camalot/forgejo-sbx-runner/internal/forgejo"
	"github.com/camalot/forgejo-sbx-runner/internal/sandbox"
	"github.com/camalot/forgejo-sbx-runner/internal/winacl"
)

//go:embed bootstrap.ps1
var bootstrapScript []byte

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

const (
	jobStartedMarker = "job-started"
	maxLogRead       = 64 << 10 // the guest controls out\, so cap what the host reads
	logTailLines     = 15
	logTailBytes     = 2 << 10 // and what it reports, however long the lines are
)

// Permissions sets host file permissions. The default uses icacls; tests
// replace it.
type Permissions interface {
	UserSID() (string, error)
	Reset(path string, isDir bool, grants ...winacl.Grant) error
}

type icaclsPermissions struct{}

func (icaclsPermissions) UserSID() (string, error) { return winacl.CurrentUserSID() }
func (icaclsPermissions) Reset(path string, isDir bool, g ...winacl.Grant) error {
	return winacl.Reset(path, isDir, g...)
}

// Manager implements Provisioner on the host file system.
type Manager struct {
	cfg   config.Config
	perms Permissions
	now   func() time.Time
	arch  string // architecture of the host and its sandboxes; default HostArch()
}

var _ Provisioner = (*Manager)(nil)

// Option customizes a Manager.
type Option func(*Manager)

// WithPermissions replaces the icacls-based permission setter.
func WithPermissions(p Permissions) Option { return func(m *Manager) { m.perms = p } }

// WithArch overrides the host architecture, for tests.
func WithArch(arch string) Option { return func(m *Manager) { m.arch = arch } }

// NewManager returns a Provisioner for cfg, which must be runnable.
func NewManager(cfg config.Config, opts ...Option) (*Manager, error) {
	if err := cfg.ValidateForRun(); err != nil {
		return nil, err
	}
	for _, l := range cfg.Forgejo.Labels {
		if strings.Contains(l, ":") {
			return nil, fmt.Errorf("forgejo.labels: %q must be a plain label name; sbx-runner adds the :host suffix", l)
		}
	}
	m := &Manager{cfg: cfg, perms: icaclsPermissions{}, now: time.Now, arch: HostArch()}
	for _, o := range opts {
		o(m)
	}
	return m, nil
}

// Prepare implements Provisioner.
func (m *Manager) Prepare(_ context.Context, runner forgejo.Runner) (run Run, err error) {
	manifest, err := LoadManifest(m.cfg.ToolsManifestPath())
	if err != nil {
		return Run{}, err
	}
	tools, err := manifest.SelectFor(m.arch, m.cfg.Tools.Profiles)
	if err != nil {
		return Run{}, err
	}
	for _, t := range tools {
		if fi, err := os.Stat(t.CachePath(m.cfg.ToolCacheDir())); err != nil || fi.Size() == 0 {
			return Run{}, fmt.Errorf("tool %s %s is not in the tool cache; run `sbx-runner tools sync`", t.Name, t.Version)
		}
	}

	id, err := m.newID()
	if err != nil {
		return Run{}, err
	}
	dir := filepath.Join(m.cfg.RunsDir(), id)
	inDir, outDir := filepath.Join(dir, "in"), filepath.Join(dir, "out")

	// Whatever fails below, leave nothing behind: the token may already be on disk.
	defer func() {
		if err != nil {
			_ = os.RemoveAll(dir)
		}
	}()

	for _, d := range []string{inDir, outDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return Run{}, fmt.Errorf("create run directory: %w", err)
		}
	}
	if err := m.restrict(dir, outDir); err != nil {
		return Run{}, err
	}

	guestConfig, err := guestRunnerConfig(m.cfg, m.cfg.Forgejo.Instance, runner.UUID)
	if err != nil {
		return Run{}, err
	}
	plan, err := renderPlan(tools, networkPlan(m.cfg))
	if err != nil {
		return Run{}, err
	}
	for name, data := range map[string][]byte{
		"token":         []byte(runner.Token),
		"config.yml":    guestConfig,
		"plan.json":     plan,
		"bootstrap.ps1": bootstrapScript,
	} {
		if err := os.WriteFile(filepath.Join(inDir, name), data, 0o600); err != nil {
			return Run{}, fmt.Errorf("write %s: %w", name, err)
		}
	}

	maps := []mapping{
		{Host: inDir, Guest: guestIn, ReadOnly: true},
		{Host: outDir, Guest: guestOut},
	}
	if len(tools) > 0 {
		// A missing host folder makes `wsb start` fail, so only map what is used.
		maps = append(maps, mapping{Host: m.cfg.ToolCacheDir(), Guest: guestTools, ReadOnly: true})
	}
	xml, err := sandboxConfigXML(maps, m.cfg.Sandbox.MemoryInMB)
	if err != nil {
		return Run{}, err
	}

	return Run{
		ID:        id,
		Dir:       dir,
		ConfigXML: xml,
		Command: sandbox.Command{
			Line:    `powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -File ` + guestIn + `\bootstrap.ps1`,
			WorkDir: guestRoot,
		},
	}, nil
}

// restrict limits the run directory to this account and SYSTEM. Windows
// Sandbox maps folders using SYSTEM (DESIGN §14, F4), so SYSTEM gets read
// access everywhere and write access only to out\.
func (m *Manager) restrict(dir, outDir string) error {
	me, err := m.perms.UserSID()
	if err != nil {
		return fmt.Errorf("find current user: %w", err)
	}
	if err := m.perms.Reset(dir, true,
		winacl.Grant{SID: me, Rights: winacl.Full},
		winacl.Grant{SID: winacl.SIDSystem, Rights: winacl.ReadExecute},
	); err != nil {
		return fmt.Errorf("restrict run directory: %w", err)
	}
	if err := m.perms.Reset(outDir, true,
		winacl.Grant{SID: me, Rights: winacl.Full},
		winacl.Grant{SID: winacl.SIDSystem, Rights: winacl.Modify},
	); err != nil {
		return fmt.Errorf("restrict out directory: %w", err)
	}
	return nil
}

func (m *Manager) newID() (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate run id: %w", err)
	}
	return m.now().UTC().Format("20060102-150405") + "-" + hex.EncodeToString(b[:]), nil
}

// JobPickedUp implements Provisioner: the guest creates out\job-started when the
// runner logs that it fetched a task.
func (m *Manager) JobPickedUp(_ context.Context, run Run) (bool, error) {
	fi, err := os.Lstat(filepath.Join(run.Dir, "out", jobStartedMarker))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return fi.Mode().IsRegular(), nil
}

// guestStatus is out\status.json as written by bootstrap.ps1.
type guestStatus struct {
	ExitCode         *int     `json:"exit_code"`
	JobStarted       bool     `json:"job_started"`
	BootstrapSeconds *float64 `json:"bootstrap_seconds"`
	TotalSeconds     *float64 `json:"total_seconds"`
	Error            string   `json:"error"`
}

// Finish implements Provisioner. Everything in out\ was written by code running
// in the guest, so it is untrusted: only regular files are read, reads are
// capped, and output is stripped of control characters.
func (m *Manager) Finish(_ context.Context, run Run) (Report, error) {
	if !m.underRunsDir(run.Dir) {
		return Report{}, fmt.Errorf("refusing to remove %q: not inside the runs directory", run.Dir)
	}
	summary, bootstrap := m.summarize(filepath.Join(run.Dir, "out"))
	report := Report{Summary: summary, BootstrapSeconds: bootstrap}
	if err := removeAll(run.Dir); err != nil {
		return report, fmt.Errorf("remove run directory: %w", err)
	}
	return report, nil
}

func (m *Manager) underRunsDir(dir string) bool {
	rel, err := filepath.Rel(m.cfg.RunsDir(), dir)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func (m *Manager) summarize(outDir string) (string, *float64) {
	var parts []string
	var bootstrap *float64

	if data, err := readRegular(filepath.Join(outDir, "status.json")); err != nil {
		parts = append(parts, "no status.json from the guest (bootstrap did not finish)")
	} else {
		var st guestStatus
		if err := json.Unmarshal(bytes.TrimPrefix(data, utf8BOM), &st); err != nil {
			parts = append(parts, "status.json is not valid JSON")
		} else {
			if st.BootstrapSeconds != nil && *st.BootstrapSeconds >= 0 {
				bootstrap = st.BootstrapSeconds
			}
			s := fmt.Sprintf("job_started=%t", st.JobStarted)
			if st.ExitCode != nil {
				s += fmt.Sprintf(" exit_code=%d", *st.ExitCode)
			}
			if st.BootstrapSeconds != nil {
				s += fmt.Sprintf(" bootstrap_seconds=%.1f", *st.BootstrapSeconds)
			}
			if st.TotalSeconds != nil {
				s += fmt.Sprintf(" total_seconds=%.1f", *st.TotalSeconds)
			}
			if st.Error != "" {
				s += " error=" + sanitize(st.Error, 300)
			}
			parts = append(parts, s)
		}
	}

	for _, name := range []string{"bootstrap.log", "runner.log"} {
		if data, err := readRegular(filepath.Join(outDir, name)); err == nil {
			if tail := sanitize(tailLines(sanitize(string(data), maxLogRead), logTailLines), logTailBytes); tail != "" {
				parts = append(parts, name+":\n"+tail)
			}
		}
	}
	return strings.Join(parts, "\n"), bootstrap
}

// readRegular reads the end of a regular file, refusing symlinks and
// junctions so the guest cannot point the host at another file.
func readRegular(path string) ([]byte, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", filepath.Base(path))
	}
	f, err := os.Open(path) //nolint:gosec // G304: path is a fixed name inside a run directory the supervisor created
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if fi.Size() > maxLogRead {
		if _, err := f.Seek(fi.Size()-maxLogRead, io.SeekStart); err != nil {
			return nil, err
		}
	}
	return io.ReadAll(io.LimitReader(f, maxLogRead))
}

// sanitize drops control characters other than newline and tab, and caps the length.
func sanitize(s string, limit int) string {
	s = strings.Map(func(r rune) rune {
		if r == '\uFEFF' { // byte-order mark from a Windows PowerShell log
			return -1
		}
		if r == '\n' || r == '\t' || !unicode.IsControl(r) {
			return r
		}
		return -1
	}, s)
	if len(s) > limit {
		s = s[len(s)-limit:]
	}
	return strings.TrimSpace(s)
}

func tailLines(s string, n int) string {
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// removeAll deletes dir, retrying briefly because Windows keeps files locked for
// a moment after the sandbox that mapped them has stopped.
func removeAll(dir string) error {
	var err error
	for attempt := 0; attempt < 10; attempt++ {
		if err = os.RemoveAll(dir); err == nil {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return err
}

// ProtectToolCache limits the tool cache to this account (full control) and
// SYSTEM (read), so other local users cannot plant files the guest would
// install. Pass nil to use icacls.
func ProtectToolCache(dir string, p Permissions, extra ...winacl.Grant) error {
	if p == nil {
		p = icaclsPermissions{}
	}
	me, err := p.UserSID()
	if err != nil {
		return fmt.Errorf("find current user: %w", err)
	}
	grants := append([]winacl.Grant{
		{SID: me, Rights: winacl.Full},
		{SID: winacl.SIDSystem, Rights: winacl.ReadExecute},
	}, extra...)
	if err := p.Reset(dir, true, grants...); err != nil {
		return fmt.Errorf("restrict tool cache: %w", err)
	}
	return nil
}
