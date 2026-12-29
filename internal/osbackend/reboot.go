package osbackend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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
	}
	return false, ""
}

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
