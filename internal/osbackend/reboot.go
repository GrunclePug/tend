package osbackend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/grunclepug/tend/internal/report"
)

// RebootDue reports whether this machine waits for a restart, and why.
func RebootDue(ctx context.Context, backend string) (bool, string) {
	switch backend {
	case BackendPacman:
		out, _, err := runBoundedOutput(ctx, "uname", []string{"-r"}, nil, nil)
		running := strings.TrimSpace(out)
		if err != nil || running == "" {
			return false, ""
		}
		if _, err := os.Stat(filepath.Join("/usr/lib/modules", running)); errors.Is(err, fs.ErrNotExist) {
			return true, "running kernel " + running + " replaced on disk"
		}
	case BackendApt:
		const flag = "/var/run/reboot-required"
		if _, err := os.Stat(flag); err == nil {
			return true, flag + " present"
		}
		// Debian only creates that file with a package such as unattended-upgrades, so look at the kernels
		// too. Proxmox VE has its own way to choose the one it starts, and a container runs its host's.
		if _, proxmox := Detect(); proxmox {
			return false, ""
		}
		if _, _, err := runBoundedOutput(ctx, "systemd-detect-virt", []string{"--container", "--quiet"}, nil, nil); err == nil {
			return false, ""
		}
		out, _, err := runBoundedOutput(ctx, "uname", []string{"-r"}, nil, nil)
		var info syscall.Sysinfo_t
		if err != nil || syscall.Sysinfo(&info) != nil {
			return false, ""
		}
		running, started := strings.TrimSpace(out), time.Now().Add(-time.Duration(info.Uptime)*time.Second)
		if newer := newerKernel(ctx, "/boot", running, started); newer != "" {
			return true, "kernel " + newer + " is installed, but " + running + " is running"
		}
	}
	return false, ""
}

// kernelRe splits a kernel's name into its version and its flavour: 6.12.57+deb13-amd64,
// 6.1.0-28-cloud-amd64, 6.13-rc6-amd64, 6.12.9+bpo-686-pae.
var kernelRe = regexp.MustCompile(`^(\d[^-+]*(?:-rc\d+)?(?:\+[^-]*|-\d[^-]*)?)-(.+)$`)

// newerKernel returns the newest kernel of the running one's flavour that is newer and was installed since
// the machine started. One that was there before is no reason: the boot loader chose another one, and
// would again. So is one from the future, which the clock was wrong about.
func newerKernel(ctx context.Context, bootDir, running string, started time.Time) string {
	current := kernelRe.FindStringSubmatch(running)
	if current == nil {
		return ""
	}
	files, _ := filepath.Glob(filepath.Join(bootDir, "vmlinuz-*"))
	newest, version := "", current[1]
	for _, file := range files {
		name := strings.TrimPrefix(filepath.Base(file), "vmlinuz-")
		kernel := kernelRe.FindStringSubmatch(name)
		if kernel == nil || kernel[2] != current[2] {
			continue
		}
		// A package keeps the time its file was built as the time of the last change to the content.
		var st syscall.Stat_t
		if syscall.Stat(file, &st) != nil {
			continue
		}
		if installed := time.Unix(st.Ctim.Unix()); installed.Before(started) || installed.After(time.Now()) {
			continue
		}
		if _, _, err := runBoundedOutput(ctx, "dpkg", []string{"--compare-versions", debVersion(kernel[1]), "gt", debVersion(version)}, nil, nil); err == nil {
			newest, version = name, kernel[1]
		}
	}
	if newest == "" || !packagesComplete(ctx) {
		return ""
	}
	return newest
}

// packagesComplete reports whether dpkg has finished with every package. A new kernel is in /boot before
// its initramfs is, and stays there when that fails, so the machine might not start with it.
func packagesComplete(ctx context.Context) bool {
	out, _, err := runBoundedOutput(ctx, "dpkg-query", []string{"-W", "-f", "${db:Status-Status}\n"}, nil, nil)
	if err != nil {
		return false
	}
	for state := range strings.Lines(out) {
		if !slices.Contains([]string{"installed", "config-files", "not-installed"}, strings.TrimSpace(state)) {
			return false
		}
	}
	return true
}

// debVersion makes dpkg put a release candidate before its release.
func debVersion(kernel string) string { return strings.Replace(kernel, "-rc", "~rc", 1) }

// SystemBusy lists what a restart would break on any machine: pacman, and whatever told systemd not to
// shut down, as apt and firmware updates do.
func SystemBusy(ctx context.Context, backend string) []report.Busy {
	var busy []report.Busy
	if backend == BackendPacman {
		if dir, err := pacmanDBDir(ctx); err != nil {
			busy = append(busy, report.Busy{Name: "pacman", Reason: "can't tell where its database is: " + report.SanitizeSummary(err.Error(), 200)})
		} else if _, err := os.Lstat(filepath.Join(dir, "db.lck")); !errors.Is(err, fs.ErrNotExist) {
			busy = append(busy, report.Busy{Name: "pacman", Reason: "its database is locked"})
		}
	}
	inhibitors, err := shutdownInhibitors(ctx)
	if err != nil {
		inhibitors = []report.Busy{{Name: "systemd", Reason: "can't tell what a restart would interrupt: " + report.SanitizeSummary(err.Error(), 200)}}
	}
	return append(busy, inhibitors...)
}

// OtherAccountsBusy lists the tend and arcus processes of other accounts. Their locks are in their own
// homes, where this one can't look. The root part, exec-system, belongs to a process that is listed itself.
func OtherAccountsBusy(procDir string, uid int) []report.Busy {
	unknown := func(err error) []report.Busy {
		return []report.Busy{{Name: "tend", Reason: "can't tell whether another account runs it: " + report.SanitizeSummary(err.Error(), 200)}}
	}
	// With the mount option hidepid, other accounts' processes can't be seen, and neither can the first one.
	if _, err := os.ReadFile(filepath.Join(procDir, "1", "cmdline")); err != nil {
		return unknown(err)
	}
	dirs, err := os.ReadDir(procDir)
	if err != nil {
		return unknown(err)
	}
	running := map[string]bool{}
	for _, d := range dirs {
		if _, err := strconv.Atoi(d.Name()); err != nil {
			continue
		}
		info, err := d.Info()
		if err != nil {
			continue // it has ended
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) == uid {
			continue
		}
		cmdline, _ := os.ReadFile(filepath.Join(procDir, d.Name(), "cmdline"))
		program, args, _ := strings.Cut(string(cmdline), "\x00")
		if arg, _, _ := strings.Cut(args, "\x00"); arg != "exec-system" {
			running[filepath.Base(program)] = true
		}
	}
	var busy []report.Busy
	for _, name := range []string{"tend", "arcus"} {
		if running[name] {
			busy = append(busy, report.Busy{Name: name, Reason: "another account runs it"})
		}
	}
	return busy
}

func shutdownInhibitors(ctx context.Context) ([]report.Busy, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	const login1 = "org.freedesktop.login1"
	out, stderr, err := runBoundedOutput(ctx, "busctl", []string{"--json=short", "call", login1, "/org/freedesktop/login1", login1 + ".Manager", "ListInhibitors"}, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("busctl: %w: %s", err, stderr)
	}
	var answer struct {
		Data [][][]any // one list of what, who, why, mode, uid and pid
	}
	unexpected := fmt.Errorf("unexpected answer from busctl: %.100q", out)
	if err := json.Unmarshal([]byte(out), &answer); err != nil || len(answer.Data) != 1 || answer.Data[0] == nil {
		return nil, unexpected
	}
	var busy []report.Busy
	for _, row := range answer.Data[0] {
		if len(row) < 4 {
			return nil, unexpected
		}
		var text [4]string
		for i := range text {
			var ok bool
			if text[i], ok = row[i].(string); !ok {
				return nil, unexpected
			}
		}
		if slices.Contains(strings.Split(text[0], ":"), "shutdown") && text[3] != "delay" {
			busy = append(busy, report.Busy{Name: report.SanitizeSummary(text[1], 60), Reason: report.SanitizeSummary(text[2], 200)})
		}
	}
	return busy, nil
}

// ShutdownSoon reports whether the machine goes down within a minute, from the file where systemd keeps
// a planned shutdown.
func ShutdownSoon(path string, now time.Time) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	for line := range strings.Lines(string(data)) {
		if at, ok := strings.CutPrefix(strings.TrimSpace(line), "USEC="); ok {
			usec, err := strconv.ParseInt(at, 10, 64)
			return err == nil && time.UnixMicro(usec).Before(now.Add(time.Minute))
		}
	}
	return false
}
