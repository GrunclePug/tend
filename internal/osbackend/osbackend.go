// Package osbackend detects the host's package backend (Arch pacman or
// Debian/Ubuntu apt) and performs read-only update and health checks.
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
	"time"

	"github.com/grunclepug/tend/internal/report"
)

const (
	BackendPacman  = "pacman"
	BackendApt     = "apt"
	BackendUnknown = "unknown"
)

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
		// checkupdates exits 2 when there are zero pending updates.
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
		// Format: <name> <oldver> -> <newver>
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

// PacmanQuHasUpdates reports whether local pacman sync DB shows pending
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
// When includeArcus is false (used by `tend check`), arcus doctor and online
// arcus release checks are omitted because `arcus status` already covers them.
func CheckAdvisories(ctx context.Context, backend, home, xdgConfig string, includeArcus bool) report.Advisories {
	var adv report.Advisories

	// 1. arcus doctor (read-only) + arcus release availability (Stage 8 only).
	if includeArcus {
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
	switch backend {
	case BackendPacman:
		adv.PacnewFiles = scanConfigDriftFiles("/etc", []string{".pacnew", ".pacsave"})
		adv.RebuildPackages = checkRebuildArch(ctx)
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

	// 3. t3code.service drift check.
	if have, want, drifted := CheckT3ServiceDrift(ctx, home, xdgConfig); drifted {
		adv.T3RestartPending = true
		adv.T3HaveVersion = have
		adv.T3WantVersion = want
	}
	return adv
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

func checkRebuildArch(ctx context.Context) []report.RebuildItem {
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
		hint := "arcus rebuild " + pkg
		if strings.EqualFold(kind, "foreign") {
			hint = "aurlock install " + pkg + " (or arcus rebuild " + pkg + " for own builds)"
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

var t3ExecVersionRe = regexp.MustCompile(`^ExecStart=.*/runtime/versions/([^/\s]+)/t3`)

// CheckT3ServiceDrift compares the version referenced in ~/.config/systemd/user/t3code.service
// against `t3 --version`.
func CheckT3ServiceDrift(ctx context.Context, home, xdgConfig string) (have, want string, drifted bool) {
	if _, err := exec.LookPath("t3"); err != nil {
		return "", "", false
	}
	if xdgConfig == "" {
		xdgConfig = filepath.Join(home, ".config")
	}
	unitPath := filepath.Join(xdgConfig, "systemd", "user", "t3code.service")
	data, err := os.ReadFile(unitPath)
	if err != nil {
		return "", "", false
	}
	for line := range strings.Lines(string(data)) {
		if m := t3ExecVersionRe.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			have = m[1]
			break
		}
	}
	out, err := exec.CommandContext(ctx, "t3", "--version").Output()
	if err != nil {
		return have, "", false
	}
	raw := strings.TrimSpace(string(out))
	if idx := strings.LastIndex(raw, "v"); idx >= 0 {
		want = strings.TrimSpace(raw[idx+1:])
	} else {
		f := strings.Fields(raw)
		if len(f) > 0 {
			want = f[len(f)-1]
		}
	}
	if want == "" || have == want {
		return have, want, false
	}
	return have, want, true
}

// InsideT3ServiceCgroup reports whether the current process is running inside
// t3code.service (where restarting t3code.service would kill this process).
func InsideT3ServiceCgroup() bool {
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return false
	}
	return strings.Contains(string(data), "t3code.service")
}
