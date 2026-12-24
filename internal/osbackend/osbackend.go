// Package osbackend detects the host's package backend (Arch pacman or
// Debian/Ubuntu apt) and performs read-only update, service, and health checks.
package osbackend

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/grunclepug/rig/flock"

	"github.com/grunclepug/tend/internal/config"
	"github.com/grunclepug/tend/internal/report"
)

const (
	BackendPacman  = "pacman"
	BackendApt     = "apt"
	BackendUnknown = "unknown"
)

// maxDriftFiles caps how many configuration files one drift scan lists.
const maxDriftFiles = 64

// Suffixes of the pending or saved configuration files each package manager
// leaves behind. pacman numbers older .pacsave backups (.pacsave.1).
var (
	pacmanDriftRe = regexp.MustCompile(`\.(pacnew|pacsave(\.[0-9]+)?)$`)
	aptDriftRe    = regexp.MustCompile(`\.(dpkg-dist|dpkg-new|ucf-dist)$`)
)

// AdvisoryOpts configures which read-only advisories CheckAdvisories runs.
type AdvisoryOpts struct {
	IncludeOSChecks   bool
	ConfigDriftRoot   string // defaults to /etc
	IncludeArcus      bool   // run `arcus doctor` + `arcus update -n` (post-checks during run; omitted in `tend check`)
	ArcusEnabled      bool   // whether arcus is enabled in config (for rebuild hints)
	AURHelper         string
	Services          []config.Service
	DualBinaryWarn    string
	StateDir          string      // tend state dir for rebuild-cache.json (optional)
	SkipLiveRebuild   bool        // skip live checkrebuild when tend.lock is already held
	SkipLiveRebuildFn func() bool // optional live re-check of tend.lock before/after waiting on rebuild-scan.lock
	ForceRescan       bool        // bypass rebuild-cache.json and force a fresh checkrebuild scan
}

// Detect identifies the host package manager and whether it is Proxmox VE.
func Detect() (backend string, proxmox bool) {
	if fi, err := os.Stat("/etc/pve"); err == nil && fi.IsDir() {
		proxmox = true
	} else if _, err := exec.LookPath("dpkg-query"); err == nil {
		out, err := exec.Command("dpkg-query", "-W", "-f=${Status}", "pve-manager").Output()
		if err == nil && strings.Contains(string(out), "install ok installed") {
			proxmox = true
		}
	}
	if _, err := exec.LookPath("pacman"); err == nil {
		return BackendPacman, proxmox
	}
	if _, err := exec.LookPath("apt-get"); err == nil {
		return BackendApt, proxmox
	}
	return BackendUnknown, proxmox
}

func isMajorPackage(backend, name string) bool {
	if backend == BackendPacman {
		switch name {
		case "linux", "linux-lts", "linux-zen", "linux-hardened", "systemd", "glibc", "mesa", "nvidia", "nvidia-open", "nvidia-dkms", "nvidia-open-dkms", "linux-firmware", "docker":
			return true
		}
		return strings.HasPrefix(name, "linux-") && !strings.HasSuffix(name, "-docs")
	}
	for _, pfx := range []string{"linux-image", "systemd", "libc6", "nvidia-", "docker", "openssh-server"} {
		if strings.HasPrefix(name, pfx) {
			return true
		}
	}
	return false
}

// CheckPackages performs a rootless read-only check of pending OS repo updates.
// On Arch it runs `checkupdates` (never `pacman -Sy`), using stateDir for a
// private CHECKUPDATES_DB serialized by flock so overlapping tend check
// processes never collide on /tmp/checkup-db-$UID; on Debian/Ubuntu it runs
// `apt-get -s upgrade --with-new-pkgs` so phased updates aren't false positives.
func CheckPackages(ctx context.Context, backend, stateDir string) ([]report.PackageUpdate, error) {
	switch backend {
	case BackendPacman:
		return checkPacmanUpdates(ctx, stateDir)
	case BackendApt:
		return checkAptUpdates(ctx)
	default:
		return nil, nil
	}
}

func checkPacmanUpdates(ctx context.Context, stateDir string) ([]report.PackageUpdate, error) {
	if _, err := exec.LookPath("checkupdates"); err != nil {
		return nil, errors.New("checkupdates not installed (install pacman-contrib)")
	}
	extraEnv := []string{"LC_ALL=C"}
	if stateDir != "" {
		lk, err := flock.AcquireContext(ctx, filepath.Join(stateDir, "checkupdates.lock"))
		if err != nil {
			return nil, fmt.Errorf("checkupdates lock: %w", err)
		}
		dbDir := filepath.Join(stateDir, "checkupdates-db")
		dbLock := filepath.Join(dbDir, "db.lck")
		// Clear any stale private db.lck left behind by a SIGKILL/crash or
		// unquoted CHECKUPDATES_DB cleanup trap before and after running checkupdates.
		_ = os.Remove(dbLock)
		defer func() {
			_ = os.Remove(dbLock)
			_ = lk.Close()
		}()
		extraEnv = append(extraEnv, "CHECKUPDATES_DB="+dbDir)
	}
	stdout, stderr, err := runBoundedOutput(ctx, "checkupdates", nil, extraEnv, nil)
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 2 && len(stdout) == 0 {
			return nil, nil
		}
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = err.Error()
		}
		return nil, errors.New(msg)
	}
	var updates []report.PackageUpdate
	sc := bufio.NewScanner(strings.NewReader(stdout))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) >= 4 && f[2] == "->" {
			updates = append(updates, report.PackageUpdate{
				Name:   f[0],
				OldVer: f[1],
				NewVer: f[3],
				Major:  isMajorPackage(BackendPacman, f[0]),
			})
		}
	}
	return updates, sc.Err()
}

var aptInstRe = regexp.MustCompile(`^Inst\s+(\S+)\s+(?:\[(\S+)\]\s+)?\((\S+)`)

func checkAptUpdates(ctx context.Context) ([]report.PackageUpdate, error) {
	stdout, stderr, err := runBoundedOutput(ctx, "apt-get", []string{"-s", "upgrade", "--with-new-pkgs"}, []string{"LC_ALL=C", "DEBIAN_FRONTEND=noninteractive"}, nil)
	if err != nil {
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = err.Error()
		}
		return nil, errors.New(msg)
	}
	var updates []report.PackageUpdate
	sc := bufio.NewScanner(strings.NewReader(stdout))
	for sc.Scan() {
		m := aptInstRe.FindStringSubmatch(sc.Text())
		if m == nil {
			continue
		}
		updates = append(updates, report.PackageUpdate{
			Name:   m[1],
			OldVer: m[2],
			NewVer: m[3],
			Major:  isMajorPackage(BackendApt, m[1]),
		})
	}
	return updates, sc.Err()
}

// PacmanQuHasUpdates reports whether the local pacman sync DB shows pending
// upgrades (used as a cheap Arch partial-upgrade guard under --skip packages
// or standalone approve-aur --install).
func PacmanQuHasUpdates(ctx context.Context) (bool, error) {
	if _, err := exec.LookPath("pacman"); err != nil {
		return false, nil
	}
	cmd := exec.CommandContext(ctx, "pacman", "-Qu")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 &&
			len(bytes.TrimSpace(stdout.Bytes())) == 0 && len(bytes.TrimSpace(stderr.Bytes())) == 0 {
			return false, nil
		}
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return false, fmt.Errorf("%w: %s", err, msg)
		}
		return false, err
	}
	return len(bytes.TrimSpace(stdout.Bytes())) > 0, nil
}

// CheckAdvisories collects non-fatal post-check health advisories, running
// independent read-only collectors concurrently while keeping user service
// check scripts serial among themselves.
func CheckAdvisories(ctx context.Context, backend string, opts AdvisoryOpts) report.Advisories {
	var (
		doctorIssues     int
		doctorOutput     string
		arcusUpdateAvail string
		pacnewFiles      []string
		pacnewPartial    bool
		rebuildRes       rebuildResult
		rebootRequired   bool
		rebootReason     string
		servicesPending  []report.ServicePending
	)

	var wg sync.WaitGroup

	// 1. Optional arcus doctor + arcus release availability (during `tend run` when arcus = true).
	if opts.IncludeArcus && opts.ArcusEnabled {
		if _, err := exec.LookPath("arcus"); err == nil {
			wg.Add(1)
			go func() {
				defer wg.Done()
				out, errOut, err := runBoundedOutput(ctx, "arcus", []string{"doctor"}, nil, nil)
				txt := strings.TrimSpace(out + "\n" + errOut)
				if txt != "" {
					doctorOutput = txt
				}
				if err != nil {
					doctorIssues = countDoctorIssues(txt)
					if doctorIssues == 0 {
						doctorIssues = 1
					}
				}
				updCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				uOut, uErr, _ := runBoundedOutput(updCtx, "arcus", []string{"update", "-n"}, nil, nil)
				cancel()
				for line := range strings.Lines(uOut + "\n" + uErr) {
					t := strings.TrimSpace(line)
					if strings.HasPrefix(t, "Update ") {
						arcusUpdateAvail = t
						break
					}
				}
			}()
		}
	}

	// 2. OS-specific config drift, rebuild, and reboot checks.
	if opts.IncludeOSChecks {
		root := cmp.Or(opts.ConfigDriftRoot, "/etc")
		switch backend {
		case BackendPacman:
			wg.Add(2)
			go func() {
				defer wg.Done()
				pacnewFiles, pacnewPartial = scanConfigDrift(ctx, root, pacmanDriftRe)
				rebootRequired, rebootReason = checkArchKernelReboot(ctx)
			}()
			go func() {
				defer wg.Done()
				rebuildRes = checkRebuildArch(ctx, opts)
			}()
		case BackendApt:
			wg.Add(1)
			go func() {
				defer wg.Done()
				pacnewFiles, pacnewPartial = scanConfigDrift(ctx, root, aptDriftRe)
				if _, err := os.Stat("/var/run/reboot-required"); err == nil {
					rebootRequired = true
					rebootReason = "/var/run/reboot-required present"
				}
			}()
		}
	}

	// 3. Configured watched-service drift checks (serial among themselves).
	if len(opts.Services) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			servicesPending = CheckServices(ctx, opts.Services)
		}()
	}

	wg.Wait()

	return report.Advisories{
		DoctorIssues:      doctorIssues,
		DoctorOutput:      doctorOutput,
		ArcusUpdateAvail:  arcusUpdateAvail,
		PacnewFiles:       pacnewFiles,
		PacnewPartial:     pacnewPartial,
		RebuildPackages:   rebuildRes.Items,
		RebuildStale:      rebuildRes.Stale,
		RebuildSkipped:    rebuildRes.Skipped,
		RebuildError:      rebuildRes.Error,
		RebootRequired:    rebootRequired,
		RebootReason:      rebootReason,
		ServicesPending:   servicesPending,
		DualBinaryWarning: opts.DualBinaryWarn,
	}
}

// CheckServices runs each configured service's read-only check argv under a
// short timeout. Exit 0 means current; exit 1 means restart pending (optional
// first stdout line parsed as "have -> want" or stored as reason); any other
// exit code or spawn failure is ignored so transient errors never trigger false
// restart prompts.
func CheckServices(ctx context.Context, services []config.Service) []report.ServicePending {
	var pending []report.ServicePending
	for _, svc := range services {
		if len(svc.Check) == 0 {
			continue
		}
		if _, err := exec.LookPath(svc.Check[0]); err != nil {
			continue
		}
		cCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		cmd := exec.CommandContext(cCtx, svc.Check[0], svc.Check[1:]...)
		cmd.Stdin = nil
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		cmd.WaitDelay = 2 * time.Second
		cmd.Cancel = func() error {
			if cmd.Process != nil {
				if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM); err == nil {
					return nil
				}
				return cmd.Process.Kill()
			}
			return nil
		}
		var stdout limitedBuffer
		stdout.max = 4096
		cmd.Stdout = &stdout
		err := cmd.Run()
		timedOut := cCtx.Err() != nil
		cancel()
		if err == nil || timedOut {
			continue
		}
		if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil {
			if cmd.ProcessState.ExitCode() != 1 {
				continue
			}
		} else {
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
				continue
			}
		}
		item := report.ServicePending{
			Name: svc.Name,
			Unit: svc.Unit,
		}
		firstLine := ""
		for line := range strings.Lines(stdout.buf.String()) {
			t := report.SanitizeSummary(line, 160)
			if t != "" {
				firstLine = t
				break
			}
		}
		if have, want, ok := strings.Cut(firstLine, " -> "); ok {
			item.HaveVersion = strings.TrimSpace(have)
			item.WantVersion = strings.TrimSpace(want)
		} else if firstLine != "" {
			item.Reason = firstLine
		} else {
			item.Reason = "restart pending"
		}
		pending = append(pending, item)
	}
	return pending
}

type limitedBuffer struct {
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	rem := l.max - l.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			l.buf.Write(p[:rem])
			l.truncated = true
		} else {
			l.buf.Write(p)
		}
	} else if len(p) > 0 {
		l.truncated = true
	}
	return len(p), nil
}

func countDoctorIssues(out string) int {
	n := 0
	for line := range strings.Lines(out) {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "[warn]") || strings.HasPrefix(t, "[err]") || strings.HasPrefix(t, "!") || strings.HasPrefix(t, "✗") {
			n++
		}
	}
	return n
}

// scanConfigDrift lists up to maxDriftFiles files under root with a drift
// suffix. partial means it stopped early, at one match past the limit or on a
// canceled ctx. Directories the user cannot read are skipped without setting
// partial: every /etc has some, so the flag would always be on.
func scanConfigDrift(ctx context.Context, root string, suffix *regexp.Regexp) (found []string, partial bool) {
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			partial = true
			return fs.SkipAll
		}
		if err != nil || d.IsDir() || !suffix.MatchString(d.Name()) {
			return nil
		}
		if len(found) == maxDriftFiles {
			partial = true
			return fs.SkipAll
		}
		found = append(found, p)
		return nil
	})
	slices.Sort(found)
	return found, partial
}

// DriftSuffix returns the whole suffix of a path listed by the drift scan, such
// as .pacnew or .pacsave.1, or "" for any other path.
func DriftSuffix(path string) string {
	return cmp.Or(pacmanDriftRe.FindString(path), aptDriftRe.FindString(path))
}

func checkArchKernelReboot(ctx context.Context) (bool, string) {
	out, _, err := runBoundedOutput(ctx, "uname", []string{"-r"}, nil, nil)
	if err != nil {
		return false, ""
	}
	running := strings.TrimSpace(out)
	if running == "" {
		return false, ""
	}
	if _, err := os.Stat(filepath.Join("/usr/lib/modules", running)); errors.Is(err, fs.ErrNotExist) {
		return true, "running kernel " + running + " replaced on disk"
	}
	return false, ""
}

type boundedOutput struct {
	Stdout          string
	Stderr          string
	StdoutTruncated bool
	WaitDelay       bool
	Err             error
}

// runBoundedOutput executes a read-only subprocess in its own process group
// (Setsid) with empty stdin (/dev/null), bounded output buffers, SIGTERM
// group cancellation (allowing cleanup traps like checkupdates' db.lck removal
// to run), and WaitDelay so grandchildren holding pipes can never hang the caller.
func runBoundedOutput(ctx context.Context, name string, args []string, extraEnv, dropEnv []string) (string, string, error) {
	res := runBoundedOutputInDir(ctx, "", name, args, extraEnv, dropEnv)
	return res.Stdout, res.Stderr, res.Err
}

func runBoundedOutputInDir(ctx context.Context, dir, name string, args []string, extraEnv, dropEnv []string) boundedOutput {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.WaitDelay = 3 * time.Second
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM); err == nil {
				return nil
			}
			return cmd.Process.Kill()
		}
		return nil
	}
	if len(extraEnv) > 0 || len(dropEnv) > 0 {
		drop := make(map[string]bool, len(dropEnv))
		for _, k := range dropEnv {
			drop[k] = true
		}
		var env []string
		for _, kv := range os.Environ() {
			if k, _, ok := strings.Cut(kv, "="); ok && drop[k] {
				continue
			}
			env = append(env, kv)
		}
		cmd.Env = append(env, extraEnv...)
	}
	stdout := &limitedBuffer{max: 4 << 20}
	stderr := &limitedBuffer{max: 4 << 20}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	waitDelay := errors.Is(err, exec.ErrWaitDelay)
	if waitDelay && cmd.ProcessState != nil && cmd.ProcessState.Success() {
		err = nil
	}
	return boundedOutput{
		Stdout:          stdout.buf.String(),
		Stderr:          stderr.buf.String(),
		StdoutTruncated: stdout.truncated,
		WaitDelay:       waitDelay,
		Err:             err,
	}
}

// InsideUnitCgroup reports whether the current process belongs to the exact
// systemd unit named by unit (matching full cgroup path segments, never loose
// substrings), preventing a service from restarting itself mid-turn.
func InsideUnitCgroup(unit string) bool {
	if unit == "" {
		return false
	}
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return false
	}
	return CgroupMatchesUnit(string(data), unit)
}

// CgroupMatchesUnit parses /proc/self/cgroup content and reports whether any
// entry contains unit as an exact path segment.
func CgroupMatchesUnit(cgroupText, unit string) bool {
	if unit == "" {
		return false
	}
	for line := range strings.Lines(cgroupText) {
		line = strings.TrimSpace(line)
		// Format: <hierarchy>:<controllers>:<path>
		first := strings.IndexByte(line, ':')
		if first < 0 {
			continue
		}
		rest := line[first+1:]
		second := strings.IndexByte(rest, ':')
		if second < 0 {
			continue
		}
		cgPath := rest[second+1:]
		for seg := range strings.SplitSeq(cgPath, "/") {
			if seg == unit {
				return true
			}
		}
	}
	return false
}
