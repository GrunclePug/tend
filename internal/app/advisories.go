package app

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/grunclepug/tend/internal/osbackend"
	"github.com/grunclepug/tend/internal/report"
)

func (r *runner) printFileAdvisories(adv report.Advisories) {
	if adv.RebuildSkipped != "" {
		fmt.Fprintf(r.stdout, "rebuild check: %s\n", adv.RebuildSkipped)
	}
	if adv.RebuildError != "" {
		fmt.Fprintf(r.stdout, "rebuild check error: %s\n", adv.RebuildError)
	}
	if len(adv.RebuildPackages) > 0 {
		stale := ""
		if adv.RebuildStale {
			stale = " (stale)"
		}
		fmt.Fprintf(r.stdout, "\ncheckrebuild findings: %d%s\n", len(adv.RebuildPackages), stale)
		fmt.Fprintln(r.stdout, "Run checkrebuild -v to investigate. Bundled libraries and optional components can trigger false positives.")
		for _, item := range adv.RebuildPackages {
			fmt.Fprintf(r.stdout, "  %s", item.Package)
			if item.Hint != "" {
				fmt.Fprintf(r.stdout, "  (if confirmed, %s)", item.Hint)
			}
			fmt.Fprintln(r.stdout)
		}
	}
	if len(adv.PacnewFiles) > 0 || adv.PacnewPartial {
		fmt.Fprintln(r.stdout, "\nConfiguration files to review (may include earlier updates)")
		for i, path := range adv.PacnewFiles {
			fmt.Fprintf(r.stdout, "  %d. %q\n", i+1, path)
		}
		if adv.PacnewPartial {
			fmt.Fprintln(r.stdout, "  The scan stopped early, so more files may need review.")
		}
	}
}

// Only the current OS scan supplies paths. The installed file may no longer
// exist, as is usual for .pacsave.
func configPair(path string) (string, error) {
	suffix := osbackend.DriftSuffix(path)
	if !filepath.IsAbs(path) || suffix == "" || filepath.Base(path) == suffix {
		return "", errors.New("no installed counterpart")
	}
	installed := strings.TrimSuffix(path, suffix)
	for _, file := range []string{installed, path} {
		info, err := os.Lstat(file)
		if err != nil {
			if file == installed && errors.Is(err, os.ErrNotExist) {
				return "", errors.New("no installed counterpart")
			}
			return "", err
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("%s is not a regular file", file)
		}
		const readOK = 4 // access(2) R_OK
		if err := syscall.Access(file, readOK); err != nil {
			return "", fmt.Errorf("cannot read %s: %w", file, err)
		}
	}
	return installed, nil
}

func (r *runner) reviewConfigs(ctx context.Context, reader *bufio.Reader, paths []string) {
	if _, err := exec.LookPath("diff"); err != nil {
		fmt.Fprintln(r.stdout, "Configuration comparison unavailable (diff not installed).")
		return
	}
	available := false
	for i, path := range paths {
		if _, err := configPair(path); err != nil {
			fmt.Fprintf(r.stdout, "  Cannot compare file %d (%q)\n", i+1, err.Error())
			continue
		}
		available = true
	}
	if !available {
		return
	}

	fmt.Fprintln(r.stdout, "Read-only diffs may show sensitive values. The installed file comes first.")
	for !r.stopRequested() && ctx.Err() == nil && !r.stdout.Broken() {
		if _, err := fmt.Fprint(r.stdout, "View diff by file number, or press Enter to finish: "); err != nil || r.stdout.Broken() {
			return
		}
		line, err := reader.ReadString('\n')
		if err != nil || r.stopRequested() || ctx.Err() != nil {
			fmt.Fprintln(r.stdout)
			return
		}
		line = strings.TrimSpace(line)
		if line == "" {
			return
		}
		n, err := strconv.Atoi(line)
		if err != nil || n < 1 || n > len(paths) {
			fmt.Fprintf(r.stdout, "Choose a number from 1 to %d.\n", len(paths))
			continue
		}
		path := paths[n-1]
		// A file may have changed while the prompt was open.
		installed, err := configPair(path)
		if err != nil {
			fmt.Fprintf(r.stdout, "Comparison unavailable (%q)\n", err.Error())
			continue
		}
		r.showConfigDiff(ctx, installed, path)
	}
}

func (r *runner) showConfigDiff(ctx context.Context, installed, path string) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// Captured children run in a separate session and do not receive Ctrl-C.
	go func() {
		select {
		case <-r.env.StopAfterStage:
			cancel()
		case <-ctx.Done():
		}
	}()
	out, stderr, err := r.runCaptured(ctx, nil, "diff", []string{
		"-u", "--no-dereference", "--label", strconv.Quote(installed), "--label", strconv.Quote(path), "--", installed, path,
	}, "LC_ALL=C")
	if r.stopRequested() {
		return
	}
	if ctx.Err() != nil {
		fmt.Fprintf(r.stdout, "Comparison stopped (%v).\n", ctx.Err())
		return
	}
	if err == nil {
		fmt.Fprintln(r.stdout, "No differences.")
		return
	}
	// diff exits 1 for differences, 2 for trouble.
	if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != 1 {
		fmt.Fprintf(r.stdout, "Comparison failed (%.240q).\n", firstErrLine(stderr, err))
		return
	}

	// Bound terminal output well below the subprocess capture limit.
	lines, remaining := 200, 64<<10
	for line := range strings.Lines(out) {
		if lines == 0 || len(line) > remaining {
			fmt.Fprintln(r.stdout, "[diff truncated]")
			break
		}
		lines--
		remaining -= len(line)
		var safe strings.Builder
		for len(line) > 0 {
			ch, size := utf8.DecodeRuneInString(line)
			switch {
			case ch == utf8.RuneError && size == 1:
				fmt.Fprintf(&safe, "\\x%02x", line[0])
			case ch == '\n' || ch == '\t' || strconv.IsPrint(ch):
				safe.WriteRune(ch)
			default:
				safe.WriteString(strings.Trim(strconv.QuoteRune(ch), "'"))
			}
			line = line[size:]
		}
		fmt.Fprint(r.stdout, safe.String())
	}
}
