package app

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"

	"github.com/grunclepug/rig/flock"

	"github.com/grunclepug/tend/internal/config"
	"github.com/grunclepug/tend/internal/osbackend"
	"github.com/grunclepug/tend/internal/report"
)

type rebootReport struct {
	SchemaVersion int           `json:"schema_version"`
	TendVersion   string        `json:"tend_version"`
	Status        string        `json:"status"`           // restarting, free, not_due, busy, off
	Reason        string        `json:"reason,omitempty"` // why a restart is due
	Busy          []report.Busy `json:"busy,omitempty"`
}

func (r *runner) loadReboot() (config.Reboot, error) {
	path, owner := config.RebootPath, uint32(0)
	if r.env.RebootFile != "" {
		path, owner = r.env.RebootFile, uint32(os.Getuid())
	}
	return config.LoadReboot(path, r.homeDir(), owner)
}

// rebootCmd restarts the machine if its own file allows it, a restart is due and nothing important runs.
func (r *runner) rebootCmd(ctx context.Context, args []string) int {
	fs := newCommandFlags("reboot")
	var jsonOut, dryRun bool
	fs.BoolVar(&jsonOut, "json", false, "Write the result as JSON")
	fs.BoolVar(&dryRun, "n", false, "Only say whether the machine would restart now")
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		return r.commandHelp(fs, "")
	} else if err != nil {
		return r.emitRunError(jsonOut, fmt.Errorf("reboot: %w", err))
	}
	if fs.NArg() > 0 {
		return r.emitRunError(jsonOut, errors.New("reboot takes no positional arguments"))
	}
	answer := func(status, reason string, busy ...report.Busy) int {
		return r.emitReboot(jsonOut, rebootReport{report.SchemaVersion, r.env.Version, status, reason, busy})
	}

	cfg, err := r.loadReboot()
	if err != nil {
		return r.emitRunError(jsonOut, err)
	}
	if !cfg.Enabled {
		return answer("off", "")
	}
	backend, _ := osbackend.Detect()
	due, reason := osbackend.RebootDue(ctx, backend)
	if !due {
		return answer("not_due", "")
	}
	if err := r.resolveStateHome(); err != nil {
		return r.emitRunError(jsonOut, err)
	}
	lk, err := r.acquireTendLock()
	if errors.Is(err, errRunning) || errors.Is(err, errGoingDown) {
		return answer("busy", reason, report.Busy{Name: "tend", Reason: err.Error()})
	}
	if err != nil {
		return r.emitRunError(jsonOut, err)
	}
	defer func() {
		_ = lk.Close()
		runtime.KeepAlive(lk)
	}()

	// The machine's own checks can take a minute, so what they can't know about is looked up after them.
	busy := append(r.busyChecks(ctx, cfg.Busy), r.systemBusy(ctx, backend)...)
	if r.stopRequested() || ctx.Err() != nil {
		return r.emitRunError(jsonOut, errors.New("reboot: stopped before the restart"))
	}
	if len(busy) > 0 {
		return answer("busy", reason, busy...)
	}
	if dryRun {
		return answer("free", reason)
	}
	tendBin, _, _, binErr := r.resolveTendBin()
	if tendBin == "" {
		return r.emitRunError(jsonOut, errNoAllowedBin(binErr))
	}
	if _, stderr, err := r.runCaptured(ctx, nil, "sudo", []string{"-n", tendBin, "exec-system", "-proto", "1", "-op", "reboot"}); err != nil {
		if busy := r.systemBusy(ctx, backend); len(busy) > 0 { // root saw it first
			return answer("busy", reason, busy...)
		}
		return r.emitRunError(jsonOut, errors.New(report.SanitizeSummary(firstErrLine(stderr, err), 240)))
	}
	return answer("restarting", reason)
}

// systemBusy looks for what is running, whatever the machine's own checks say.
func (r *runner) systemBusy(ctx context.Context, backend string) []report.Busy {
	var busy []report.Busy
	if flock.IsHeld(r.arcusLockPath()) {
		busy = append(busy, report.Busy{Name: "arcus", Reason: "already running (lock held)"})
	}
	busy = append(busy, osbackend.SystemBusy(ctx, backend)...)
	return append(busy, osbackend.OtherAccountsBusy(r.systemPath("proc"), os.Getuid())...)
}

// busyChecks runs the machine's own checks side by side and returns those that don't say it's free.
func (r *runner) busyChecks(ctx context.Context, checks []config.BusyCheck) []report.Busy {
	reasons := make([]string, len(checks))
	var wg sync.WaitGroup
	for i, c := range checks {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(ctx, c.Timeout)
			defer cancel()
			stdout, stderr, err := r.runCaptured(ctx, nil, c.Run[0], c.Run[1:])
			switch {
			case ctx.Err() != nil:
				reasons[i] = fmt.Sprintf("no answer within %s", c.Timeout)
			case err != nil:
				// The text can be empty, and an empty reason means free.
				reasons[i] = cmp.Or(report.SanitizeSummary(firstErrLine(stdout+"\n"+stderr, err), 200), err.Error())
			}
		})
	}
	wg.Wait()
	var busy []report.Busy
	for i, reason := range reasons {
		if reason != "" {
			busy = append(busy, report.Busy{Name: checks[i].Name, Reason: reason})
		}
	}
	return busy
}

func (r *runner) emitReboot(jsonOut bool, rep rebootReport) int {
	if jsonOut {
		return r.writeJSON(rep)
	}
	switch rep.Status {
	case "off":
		fmt.Fprintf(r.stdout, "off: %s doesn't turn restarts on\n", config.RebootPath)
	case "not_due":
		fmt.Fprintln(r.stdout, "no restart is due")
	case "free":
		fmt.Fprintf(r.stdout, "free to restart (%s)\n", rep.Reason)
	case "restarting":
		fmt.Fprintf(r.stdout, "restarting in a few seconds (%s)\n", rep.Reason)
	case "busy":
		var lines strings.Builder
		for _, b := range rep.Busy {
			fmt.Fprintf(&lines, "  %s: %s\n", b.Name, b.Reason)
		}
		fmt.Fprintf(r.stdout, "a restart is due (%s), but the machine is busy:\n%s", rep.Reason, lines.String())
	}
	return exitOK
}
