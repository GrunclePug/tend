// Package osbackend detects the host's package backend (Arch pacman or
// Debian/Ubuntu apt) and performs read-only update, service, and health checks.
package osbackend

import (
	"bufio"
	"bytes"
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
	"syscall"
	"time"

	"github.com/grunclepug/tend/internal/config"
	"github.com/grunclepug/tend/internal/report"
)

const (
	BackendPacman  = "pacman"
	BackendApt     = "apt"
	BackendUnknown = "unknown"
)

// AdvisoryOpts configures which read-only advisories CheckAdvisories runs.
type AdvisoryOpts struct {
	IncludeOSChecks bool
	IncludeArcus    bool // run `arcus doctor` + `arcus update -n` (post-checks during run; omitted in `tend check`)
	ArcusEnabled    bool // whether arcus is enabled in config (for rebuild hints)
	AURHelper       string
	Services        []config.Service
	DualBinaryWarn  string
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
// On Arch it runs `checkupdates` (never `pacman -Sy`); on Debian/Ubuntu it runs
// `apt-get -s upgrade --with-new-pkgs` so phased updates aren't false positives.
func CheckPackages(ctx context.Context, backend string) ([]report.PackageUpdate, error) {
	switch backend {
	case BackendPacman:
		return checkPacmanUpdates(ctx)
	case BackendApt:
		return checkAptUpdates(ctx)
	default:
		return nil, nil
	}
}

func checkPacmanUpdates(ctx context.Context) ([]report.PackageUpdate, error) {
	if _, err := exec.LookPath("checkupdates"); err != nil {
		return nil, errors.New("checkupdates not installed (install pacman-contrib)")
	}
	cmd := exec.CommandContext(ctx, "checkupdates")
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 2 && stdout.Len() == 0 {
			return nil, nil
		}
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, errors.New(msg)
	}
	var updates []report.PackageUpdate
	sc := bufio.NewScanner(&stdout)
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
	cmd := exec.CommandContext(ctx, "apt-get", "-s", "upgrade", "--with-new-pkgs")
	cmd.Env = append(os.Environ(), "LC_ALL=C", "DEBIAN_FRONTEND=noninteractive")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, errors.New(msg)
	}
	var updates []report.PackageUpdate
	sc := bufio.NewScanner(&stdout)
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

// CheckAdvisories collects non-fatal post-check health advisories.
func CheckAdvisories(ctx context.Context, backend string, opts AdvisoryOpts) report.Advisories {
	var adv report.Advisories
	adv.DualBinaryWarning = opts.DualBinaryWarn

	// 1. Optional arcus doctor + arcus release availability (during `tend run` when arcus = true).
	if opts.IncludeArcus && opts.ArcusEnabled {
		if _, err := exec.LookPath("arcus"); err == nil {
			cmd := exec.CommandContext(ctx, "arcus", "doctor")
			out, err := cmd.CombinedOutput()
			txt := strings.TrimSpace(string(out))
			if txt != "" {
				adv.DoctorOutput = txt
			}
			if err != nil {
				adv.DoctorIssues = countDoctorIssues(txt)
				if adv.DoctorIssues == 0 {
					adv.DoctorIssues = 1
				}
			}
			updCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			uOut, _ := exec.CommandContext(updCtx, "arcus", "update", "-n").CombinedOutput()
			cancel()
			for line := range strings.Lines(string(uOut)) {
				t := strings.TrimSpace(line)
				if strings.HasPrefix(t, "Update ") {
					adv.ArcusUpdateAvail = t
					break
				}
			}
		}
	}

	// 2. OS-specific config drift, rebuild, and reboot checks.
	if opts.IncludeOSChecks {
		switch backend {
		case BackendPacman:
			adv.PacnewFiles = scanConfigDriftFiles("/etc", []string{".pacnew", ".pacsave"})
			adv.RebuildPackages = checkRebuildArch(ctx, opts.ArcusEnabled, opts.AURHelper)
			if reboot, reason := checkArchKernelReboot(ctx); reboot {
				adv.RebootRequired = true
				adv.RebootReason = reason
			}
		case BackendApt:
			adv.PacnewFiles = scanConfigDriftFiles("/etc", []string{".dpkg-dist", ".dpkg-new", ".ucf-dist"})
			if _, err := os.Stat("/var/run/reboot-required"); err == nil {
				adv.RebootRequired = true
				adv.RebootReason = "/var/run/reboot-required present"
			}
		}
	}

	// 3. Configured watched-service drift checks.
	if len(opts.Services) > 0 {
		adv.ServicesPending = CheckServices(ctx, opts.Services)
	}
	return adv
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
	buf bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if rem := l.max - l.buf.Len(); rem > 0 {
		if len(p) > rem {
			l.buf.Write(p[:rem])
		} else {
			l.buf.Write(p)
		}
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

func scanConfigDriftFiles(root string, suffixes []string) []string {
	var found []string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		for _, sfx := range suffixes {
			if strings.HasSuffix(name, sfx) {
				found = append(found, p)
				break
			}
		}
		if len(found) >= 64 {
			return fs.SkipAll
		}
		return nil
	})
	slices.Sort(found)
	return found
}

func checkRebuildArch(ctx context.Context, arcusEnabled bool, aurHelper string) []report.RebuildItem {
	if _, err := exec.LookPath("checkrebuild"); err != nil {
		return nil
	}
	out, err := exec.CommandContext(ctx, "checkrebuild").Output()
	if err != nil && len(out) == 0 {
		return nil
	}
	var items []report.RebuildItem
	for line := range strings.Lines(string(out)) {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		kind, pkg := f[0], f[1]
		var hint string
		if strings.EqualFold(kind, "foreign") {
			switch aurHelper {
			case "aurlock":
				hint = "aurlock install " + pkg
				if arcusEnabled {
					hint += " (or arcus rebuild " + pkg + " for own builds)"
				}
			case "yay", "paru":
				hint = aurHelper + " -S --rebuild " + pkg
				if arcusEnabled {
					hint += " (or arcus rebuild " + pkg + " for own builds)"
				}
			default:
				if arcusEnabled {
					hint = "arcus rebuild " + pkg
				} else {
					hint = "rebuild " + pkg
				}
			}
		} else {
			if arcusEnabled {
				hint = "arcus rebuild " + pkg
			} else {
				hint = "rebuild " + pkg
			}
		}
		items = append(items, report.RebuildItem{Package: pkg, Hint: hint})
	}
	return items
}

func checkArchKernelReboot(ctx context.Context) (bool, string) {
	out, err := exec.CommandContext(ctx, "uname", "-r").Output()
	if err != nil {
		return false, ""
	}
	running := strings.TrimSpace(string(out))
	if running == "" {
		return false, ""
	}
	if _, err := os.Stat(filepath.Join("/usr/lib/modules", running)); errors.Is(err, fs.ErrNotExist) {
		return true, "running kernel " + running + " replaced on disk"
	}
	return false, ""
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
