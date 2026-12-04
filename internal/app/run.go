package app

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/grunclepug/tend/internal/dotgit"
	"github.com/grunclepug/tend/internal/lock"
	"github.com/grunclepug/tend/internal/osbackend"
	"github.com/grunclepug/tend/internal/report"
)

var validStages = []string{
	"dot-pull", "packages", "rustup", "tools", "arcus", "aurlock", "dot-push", "post-checks", "t3-prompt",
}

type runOpts struct {
	only           map[string]bool
	skip           map[string]bool
	dotRev         string
	planHash       string
	runID          string
	approveClean   bool
	jsonOut        bool
	nonInteractive bool
}

func (o runOpts) stageEnabled(name string) bool {
	if len(o.only) > 0 && !o.only[name] {
		return false
	}
	return !o.skip[name]
}

func parseStageList(raw string) (map[string]bool, error) {
	out := map[string]bool{}
	if strings.TrimSpace(raw) == "" {
		return out, nil
	}
	for _, part := range strings.Split(raw, ",") {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		if !slices.Contains(validStages, p) {
			return nil, fmt.Errorf("unknown stage %q (valid: %s)", p, strings.Join(validStages, ", "))
		}
		out[p] = true
	}
	return out, nil
}

func (r *runner) runCmd(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var onlyRaw, skipRaw string
	var opts runOpts
	fs.StringVar(&onlyRaw, "only", "", "")
	fs.StringVar(&skipRaw, "skip", "", "")
	fs.StringVar(&opts.dotRev, "dot-rev", "", "")
	fs.StringVar(&opts.planHash, "plan-hash", "", "")
	fs.StringVar(&opts.runID, "run-id", "", "")
	fs.BoolVar(&opts.approveClean, "approve-clean", false, "")
	fs.BoolVar(&opts.jsonOut, "json", false, "")
	fs.BoolVar(&opts.nonInteractive, "non-interactive", false, "")
	if err := fs.Parse(args); err != nil {
		return r.emitRunError(opts.jsonOut, fmt.Errorf("run: %w", err))
	}
	if fs.NArg() > 0 {
		return r.emitRunError(opts.jsonOut, errors.New("run takes no positional arguments"))
	}
	var err error
	if opts.only, err = parseStageList(onlyRaw); err != nil {
		return r.emitRunError(opts.jsonOut, err)
	}
	if opts.skip, err = parseStageList(skipRaw); err != nil {
		return r.emitRunError(opts.jsonOut, err)
	}
	if opts.jsonOut {
		opts.nonInteractive = true
	}
	if opts.approveClean && !opts.nonInteractive {
		return r.emitRunError(opts.jsonOut, errors.New("--approve-clean requires --non-interactive"))
	}
	if opts.dotRev != "" && !validCommitRe.MatchString(opts.dotRev) {
		return r.emitRunError(opts.jsonOut, fmt.Errorf("invalid --dot-rev %q", opts.dotRev))
	}
	if opts.planHash != "" && !validPlanHash.MatchString(opts.planHash) {
		return r.emitRunError(opts.jsonOut, fmt.Errorf("invalid --plan-hash %q", opts.planHash))
	}
	if opts.runID == "" {
		opts.runID = genRunID(r.env.Now())
	} else if !report.ValidRunID(opts.runID) {
		return r.emitRunError(opts.jsonOut, fmt.Errorf("invalid --run-id %q", opts.runID))
	}
	if !opts.nonInteractive && !r.env.TTY {
		// Safety: avoid hanging waiting on interactive stdin when no TTY is attached.
		opts.nonInteractive = true
	}

	backend, proxmox := osbackend.Detect()
	rep := report.RunReport{
		SchemaVersion: report.SchemaVersion,
		TendVersion:   r.env.Version,
		RunID:         opts.runID,
		Host:          r.hostname(),
		OSBackend:     backend,
		Status:        "running",
		StartedAt:     r.env.Now().UTC(),
		Stages:        []report.StageResult{},
		Approvals:     report.ApprovalSync{Status: "none"},
	}

	// Stage 0: preflight (acquire tend.lock, discover & verify dot, probe sudo if needed).
	st0Start := r.env.Now()
	lk, err := lock.Acquire(r.tendLockPath())
	if err != nil {
		rep.Status = "blocked"
		rep.Stages = append(rep.Stages, report.StageResult{
			Stage:      "preflight",
			Outcome:    report.OutcomeBlocked,
			Summary:    err.Error(),
			DurationMS: r.env.Now().Sub(st0Start).Milliseconds(),
		})
		return r.finishRun(opts, &rep, false)
	}
	defer func() {
		_ = lk.Close()
		runtime.KeepAlive(lk)
	}()

	// Persist running state right after acquiring tend.lock so Backplane can
	// observe active runs and reconcile disconnects via run_id.
	_ = report.WriteRunState(r.tendStateDir(), rep)

	repo, err := dotgit.Discover(ctx, r.homeDir(), r.xdgConfig(), rep.Host, opts.nonInteractive)
	if err != nil {
		outcome := report.OutcomeFailed
		rep.Status = "failed"
		if errors.Is(err, dotgit.ErrDotBlocked) {
			outcome = report.OutcomeBlocked
			rep.Status = "blocked"
		}
		rep.Stages = append(rep.Stages, report.StageResult{
			Stage:      "preflight",
			Outcome:    outcome,
			Summary:    err.Error(),
			DurationMS: r.env.Now().Sub(st0Start).Milliseconds(),
		})
		r.runPostChecksStage(ctx, opts, backend, &rep)
		return r.finishRun(opts, &rep, true)
	}

	// Probe sudo upfront ONLY when a selected stage actually requires root.
	packagesSelected := opts.stageEnabled("packages") && (backend == osbackend.BackendPacman || backend == osbackend.BackendApt) && !proxmox
	if packagesSelected {
		if opts.nonInteractive {
			if err := r.probeSudo(ctx); err != nil {
				rep.Status = "blocked"
				rep.Stages = append(rep.Stages, report.StageResult{
					Stage:      "preflight",
					Outcome:    report.OutcomeBlocked,
					Summary:    "passwordless sudo probe failed (configure tend sudoers or run interactively): " + err.Error(),
					DurationMS: r.env.Now().Sub(st0Start).Milliseconds(),
				})
				r.runPostChecksStage(ctx, opts, backend, &rep)
				return r.finishRun(opts, &rep, true)
			}
		} else {
			if r.probeSudo(ctx) != nil {
				r.logf("==> [preflight] refreshing sudo credentials")
				if err := r.runTTY("sudo", []string{"-v"}); err != nil {
					rep.Status = "blocked"
					rep.Stages = append(rep.Stages, report.StageResult{
						Stage:      "preflight",
						Outcome:    report.OutcomeBlocked,
						Summary:    "sudo authentication failed",
						DurationMS: r.env.Now().Sub(st0Start).Milliseconds(),
					})
					r.runPostChecksStage(ctx, opts, backend, &rep)
					return r.finishRun(opts, &rep, true)
				}
			}
		}
	}

	rep.Stages = append(rep.Stages, report.StageResult{
		Stage:      "preflight",
		Outcome:    report.OutcomeOK,
		Summary:    fmt.Sprintf("backend=%s dot=%s", backend, repo.Branch),
		DurationMS: r.env.Now().Sub(st0Start).Milliseconds(),
	})

	skipThrough6 := false
	interrupted := false
	partialUpgradeBlocked := false
	packagesRan := false
	autoApproved := false

	// Stage 1: dot-pull (briefly holds arcus lock; hard-aborts stages 2-7 on failure).
	if r.stopRequested() {
		interrupted = true
		skipThrough6 = true
		rep.Stages = append(rep.Stages, report.StageResult{Stage: "dot-pull", Outcome: report.OutcomeSkipped, Summary: "interrupted"})
	} else if opts.stageEnabled("dot-pull") {
		res := r.runDotPullStage(ctx, opts, repo)
		rep.Stages = append(rep.Stages, res)
		if res.Outcome == report.OutcomeFailed || res.Outcome == report.OutcomeBlocked {
			if res.Outcome == report.OutcomeBlocked {
				rep.Status = "blocked"
			} else {
				rep.Status = "failed"
			}
			r.runPostChecksStage(ctx, opts, backend, &rep)
			return r.finishRun(opts, &rep, true)
		}
	} else {
		rep.Stages = append(rep.Stages, report.StageResult{Stage: "dot-pull", Outcome: report.OutcomeSkipped})
	}

	// Stage 2: packages (OS repo upgrades; fail/blocked skips 3-6, jumps to 7 + 8).
	if r.stopRequested() {
		interrupted = true
		skipThrough6 = true
		rep.Stages = append(rep.Stages, report.StageResult{Stage: "packages", Outcome: report.OutcomeSkipped, Summary: "interrupted"})
	} else if opts.stageEnabled("packages") {
		res := r.runPackagesStage(opts, backend, proxmox)
		rep.Stages = append(rep.Stages, res)
		switch res.Outcome {
		case report.OutcomeFailed, report.OutcomeBlocked:
			skipThrough6 = true
		case report.OutcomeOK, report.OutcomeUpToDate:
			packagesRan = true
		}
	} else {
		rep.Stages = append(rep.Stages, report.StageResult{Stage: "packages", Outcome: report.OutcomeSkipped})
		if backend == osbackend.BackendPacman {
			if hasUp, err := osbackend.PacmanQuHasUpdates(ctx); err != nil || hasUp {
				partialUpgradeBlocked = true
			}
		}
	}

	// Stage 3: rustup (before arcus own-builds and aurlock; warn & continue).
	if skipThrough6 || r.stopRequested() {
		if r.stopRequested() && opts.stageEnabled("rustup") {
			interrupted = true
		}
		rep.Stages = append(rep.Stages, report.StageResult{Stage: "rustup", Outcome: report.OutcomeSkipped})
	} else if opts.stageEnabled("rustup") {
		rep.Stages = append(rep.Stages, r.runRustupStage(ctx, opts))
	} else {
		rep.Stages = append(rep.Stages, report.StageResult{Stage: "rustup", Outcome: report.OutcomeSkipped})
	}

	// Stage 4: tools (claude, codex, agy; interactive-only arcus self-update check).
	if skipThrough6 || r.stopRequested() {
		if r.stopRequested() && opts.stageEnabled("tools") {
			interrupted = true
		}
		rep.Stages = append(rep.Stages, report.StageResult{Stage: "tools", Outcome: report.OutcomeSkipped})
	} else if opts.stageEnabled("tools") {
		rep.Stages = append(rep.Stages, r.runToolsStage(ctx, opts))
	} else {
		rep.Stages = append(rep.Stages, report.StageResult{Stage: "tools", Outcome: report.OutcomeSkipped})
	}

	// Stage 5: arcus (rebuilds updated aurlock own-builds before Stage 6).
	skipStage6 := false
	if skipThrough6 || r.stopRequested() {
		if r.stopRequested() && opts.stageEnabled("arcus") {
			interrupted = true
		}
		rep.Stages = append(rep.Stages, report.StageResult{Stage: "arcus", Outcome: report.OutcomeSkipped})
		skipStage6 = true
	} else if opts.stageEnabled("arcus") {
		res := r.runArcusStage(ctx, opts, packagesRan, partialUpgradeBlocked)
		rep.Stages = append(rep.Stages, res)
		if res.Outcome == report.OutcomeFailed {
			skipStage6 = true
		}
	} else {
		rep.Stages = append(rep.Stages, report.StageResult{Stage: "arcus", Outcome: report.OutcomeSkipped})
	}

	// Stage 6: aurlock (Arch only).
	if skipStage6 || r.stopRequested() {
		if r.stopRequested() && opts.stageEnabled("aurlock") {
			interrupted = true
		}
		rep.Stages = append(rep.Stages, report.StageResult{Stage: "aurlock", Outcome: report.OutcomeSkipped})
	} else if opts.stageEnabled("aurlock") {
		res, didAuto := r.runAurlockStage(ctx, opts, backend, partialUpgradeBlocked, &rep)
		rep.Stages = append(rep.Stages, res)
		if didAuto {
			autoApproved = true
		}
	} else {
		rep.Stages = append(rep.Stages, report.StageResult{Stage: "aurlock", Outcome: report.OutcomeSkipped})
	}

	// Stage 7: dot-push (ALWAYS runs after 5 & 6 to persist approvals from either).
	if opts.stageEnabled("dot-push") {
		rep.Stages = append(rep.Stages, r.runDotPushStage(ctx, opts, repo, autoApproved, &rep))
	} else {
		rep.Stages = append(rep.Stages, report.StageResult{Stage: "dot-push", Outcome: report.OutcomeSkipped})
	}

	// Stage 8: post-checks (ALWAYS runs, read-only advisories, never flips overall status to failed).
	if opts.stageEnabled("post-checks") {
		r.runPostChecksStage(ctx, opts, backend, &rep)
	} else {
		rep.Stages = append(rep.Stages, report.StageResult{Stage: "post-checks", Outcome: report.OutcomeSkipped})
	}

	// Stage 9: t3-prompt (interactive ONLY, dead last; skip if interrupted).
	if !r.stopRequested() && !opts.nonInteractive && opts.stageEnabled("t3-prompt") && rep.Advisories.T3RestartPending {
		rep.Stages = append(rep.Stages, r.runT3PromptStage(&rep))
	}

	// Compute overall status from stages 0-7 (Stage 8 post-checks are read-only advisories).
	rep.Status = computeOverallStatus(rep.Stages)
	if (interrupted || r.stopRequested()) && rep.Status == "completed" {
		rep.Status = "interrupted"
	}
	return r.finishRun(opts, &rep, true)
}

func computeOverallStatus(stages []report.StageResult) string {
	hasFailed := false
	hasBlocked := false
	for _, s := range stages {
		if s.Stage == "post-checks" || s.Stage == "t3-prompt" {
			continue
		}
		if s.Outcome == report.OutcomeFailed {
			// Warn-and-continue stages (rustup, tools, dot-push) warn without failing the entire system upgrade
			// unless a core stage failed; however report "failed" if packages/arcus/aurlock/dot-pull/preflight failed.
			switch s.Stage {
			case "preflight", "dot-pull", "packages", "arcus", "aurlock":
				hasFailed = true
			}
		}
		if s.Outcome == report.OutcomeBlocked {
			switch s.Stage {
			case "preflight", "dot-pull", "packages":
				hasBlocked = true
			}
		}
	}
	if hasFailed {
		return "failed"
	}
	if hasBlocked {
		return "blocked"
	}
	return "completed"
}

func (r *runner) finishRun(opts runOpts, rep *report.RunReport, persist bool) int {
	now := r.env.Now().UTC()
	rep.FinishedAt = &now
	if persist {
		_ = report.WriteRunState(r.tendStateDir(), *rep)
	}
	if opts.jsonOut {
		_ = r.writeJSON(rep)
	} else {
		r.printHumanSummary(*rep)
	}
	if rep.Status == "failed" || rep.Status == "blocked" || rep.Status == "interrupted" {
		return exitFail
	}
	return exitOK
}

func (r *runner) emitRunError(jsonOut bool, err error) int {
	if jsonOut {
		_ = r.writeJSON(map[string]any{
			"schema_version": report.SchemaVersion,
			"tend_version":   r.env.Version,
			"status":         "failed",
			"error":          err.Error(),
		})
	} else {
		fmt.Fprintf(r.stderr, "tend: %v\n", err)
	}
	return exitFail
}

func (r *runner) probeSudo(ctx context.Context) error {
	pCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, stderr, err := r.runCaptured(pCtx, nil, "sudo", []string{"-n", r.env.TendBin, "exec-system", "-proto", "1", "-op", "probe"})
	if err != nil {
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = err.Error()
		}
		return errors.New(msg)
	}
	return nil
}

// probeAURSudo verifies non-interactively (ignoring any cached credentials via
// sudo -k -n) whether this host's sudoers grants NOPASSWD for the optional AUR
// ops (pacman-install-aur and pacman-deps) using the harmless read-only .probe
// sentinel operand BEFORE running an AUR build.
func (r *runner) probeAURSudo(ctx context.Context) error {
	for _, op := range []string{"pacman-install-aur", "pacman-deps"} {
		pCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, stderr, err := r.runCaptured(pCtx, nil, "sudo", []string{"-k", "-n", r.env.TendBin, "exec-system", "-proto", "1", "-op", op, "--", ".probe"})
		cancel()
		if err != nil {
			msg := strings.TrimSpace(stderr)
			if msg == "" {
				msg = err.Error()
			}
			return errors.New(msg)
		}
	}
	return nil
}

func (r *runner) runDotPullStage(ctx context.Context, opts runOpts, repo *dotgit.Repo) report.StageResult {
	start := r.env.Now()
	r.logf("==> [1/8 dot-pull]")
	if opts.nonInteractive && opts.dotRev == "" {
		return report.StageResult{
			Stage:      "dot-pull",
			Outcome:    report.OutcomeBlocked,
			Summary:    "--dot-rev is required in non-interactive mode",
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	}

	// Coordinate briefly with arcus's user state lock during dot mutations.
	arcusLk, err := lock.AcquireBlocking(r.arcusLockPath())
	if err != nil {
		return report.StageResult{
			Stage:      "dot-pull",
			Outcome:    report.OutcomeBlocked,
			Summary:    "acquire arcus lock: " + err.Error(),
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	}
	var head string
	if opts.nonInteractive {
		head, err = repo.PullPinned(ctx, opts.dotRev)
	} else {
		head, err = repo.PullInteractive(ctx)
	}
	_ = arcusLk.Close()
	runtime.KeepAlive(arcusLk)

	if err != nil {
		outcome := report.OutcomeFailed
		if errors.Is(err, dotgit.ErrDotBlocked) {
			outcome = report.OutcomeBlocked
		}
		return report.StageResult{
			Stage:      "dot-pull",
			Outcome:    outcome,
			Summary:    err.Error(),
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	}
	shortHead := head
	if len(shortHead) > 7 {
		shortHead = shortHead[:7]
	}
	return report.StageResult{
		Stage:      "dot-pull",
		Outcome:    report.OutcomeOK,
		Summary:    "HEAD at " + shortHead,
		DurationMS: r.env.Now().Sub(start).Milliseconds(),
	}
}

func (r *runner) runPackagesStage(opts runOpts, backend string, proxmox bool) report.StageResult {
	start := r.env.Now()
	r.logf("==> [2/8 packages] (%s)", backend)
	if proxmox {
		return report.StageResult{
			Stage:      "packages",
			Outcome:    report.OutcomeBlocked,
			Summary:    "Proxmox VE detected; run pveupgrade / apt full-upgrade manually",
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	}
	switch backend {
	case osbackend.BackendPacman:
		if opts.nonInteractive {
			// Never attach a cancellable context to pacman.
			_, stderr, err := r.runCapturedUncancellable(r.stderr, "sudo", []string{"-n", r.env.TendBin, "exec-system", "-proto", "1", "-op", "pacman-upgrade"})
			if err != nil {
				return report.StageResult{
					Stage:      "packages",
					Outcome:    report.OutcomeFailed,
					Summary:    firstErrLine(stderr, err),
					DurationMS: r.env.Now().Sub(start).Milliseconds(),
				}
			}
		} else {
			if err := r.runTTY("sudo", []string{"pacman", "-Syu"}); err != nil {
				return report.StageResult{
					Stage:      "packages",
					Outcome:    report.OutcomeFailed,
					Summary:    "pacman -Syu failed or declined: " + err.Error(),
					DurationMS: r.env.Now().Sub(start).Milliseconds(),
				}
			}
		}
		return report.StageResult{
			Stage:      "packages",
			Outcome:    report.OutcomeOK,
			Summary:    "pacman -Syu complete",
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}

	case osbackend.BackendApt:
		if opts.nonInteractive {
			// Never attach a cancellable context to apt/dpkg.
			_, stderr, err := r.runCapturedUncancellable(r.stderr, "sudo", []string{"-n", r.env.TendBin, "exec-system", "-proto", "1", "-op", "apt-upgrade"})
			if err != nil {
				return report.StageResult{
					Stage:      "packages",
					Outcome:    report.OutcomeFailed,
					Summary:    firstErrLine(stderr, err),
					DurationMS: r.env.Now().Sub(start).Milliseconds(),
				}
			}
		} else {
			if err := r.runTTY("sudo", []string{"env", "UCF_FORCE_CONFFOLD=1", "NEEDRESTART_MODE=l", "apt-get", "update", "--error-on=any"}); err != nil {
				return report.StageResult{
					Stage:      "packages",
					Outcome:    report.OutcomeFailed,
					Summary:    "apt-get update failed: " + err.Error(),
					DurationMS: r.env.Now().Sub(start).Milliseconds(),
				}
			}
			if err := r.runTTY("sudo", []string{"env", "UCF_FORCE_CONFFOLD=1", "NEEDRESTART_MODE=l", "apt-get", "upgrade", "--with-new-pkgs"}); err != nil {
				return report.StageResult{
					Stage:      "packages",
					Outcome:    report.OutcomeFailed,
					Summary:    "apt-get upgrade failed: " + err.Error(),
					DurationMS: r.env.Now().Sub(start).Milliseconds(),
				}
			}
		}
		return report.StageResult{
			Stage:      "packages",
			Outcome:    report.OutcomeOK,
			Summary:    "apt upgrade complete",
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}

	default:
		return report.StageResult{
			Stage:      "packages",
			Outcome:    report.OutcomeSkipped,
			Summary:    "no supported package manager detected",
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	}
}

func (r *runner) runRustupStage(ctx context.Context, opts runOpts) report.StageResult {
	start := r.env.Now()
	if _, err := exec.LookPath("rustup"); err != nil {
		return report.StageResult{Stage: "rustup", Outcome: report.OutcomeSkipped, Summary: "rustup not installed"}
	}
	r.logf("==> [3/8 rustup]")
	var err error
	var stderr string
	if opts.nonInteractive {
		_, stderr, err = r.runCaptured(ctx, r.stderr, "rustup", []string{"update", "stable"})
	} else {
		err = r.runTTY("rustup", []string{"update", "stable"})
	}
	if err != nil {
		return report.StageResult{
			Stage:      "rustup",
			Outcome:    report.OutcomeFailed,
			Summary:    "rustup update warning: " + firstErrLine(stderr, err),
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	}
	return report.StageResult{
		Stage:      "rustup",
		Outcome:    report.OutcomeOK,
		Summary:    "stable toolchain updated",
		DurationMS: r.env.Now().Sub(start).Milliseconds(),
	}
}

func (r *runner) runToolsStage(ctx context.Context, opts runOpts) report.StageResult {
	start := r.env.Now()
	r.logf("==> [4/8 tools]")
	var updated, warned []string
	for _, tool := range []string{"claude", "codex", "agy"} {
		if _, err := exec.LookPath(tool); err != nil {
			continue
		}
		var err error
		if opts.nonInteractive {
			_, _, err = r.runCaptured(ctx, r.stderr, tool, []string{"update"})
		} else {
			err = r.runTTY(tool, []string{"update"})
		}
		if err != nil {
			warned = append(warned, tool)
		} else {
			updated = append(updated, tool)
		}
	}

	// Interactive-only: check if arcus itself has a newer release before Stage 5.
	if !opts.nonInteractive {
		if _, err := exec.LookPath("arcus"); err == nil {
			cCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			out, _, _ := r.runCaptured(cCtx, nil, "arcus", []string{"update", "-n"})
			cancel()
			if strings.Contains(out, "Update ") {
				r.logf("==> [4/8 tools] newer arcus release available; running arcus update")
				if err := r.runTTY("arcus", []string{"update"}); err != nil {
					warned = append(warned, "arcus")
				} else {
					updated = append(updated, "arcus")
				}
			}
		}
	}

	if len(updated) == 0 && len(warned) == 0 {
		return report.StageResult{
			Stage:      "tools",
			Outcome:    report.OutcomeSkipped,
			Summary:    "no managed CLI tools installed",
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	}
	if len(warned) > 0 {
		return report.StageResult{
			Stage:      "tools",
			Outcome:    report.OutcomeFailed,
			Summary:    fmt.Sprintf("updated=%v warnings=%v", updated, warned),
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	}
	return report.StageResult{
		Stage:      "tools",
		Outcome:    report.OutcomeOK,
		Summary:    "updated " + strings.Join(updated, ", "),
		DurationMS: r.env.Now().Sub(start).Milliseconds(),
	}
}

type arcusPreviewOut struct {
	PlanHash            string   `json:"plan_hash"`
	RequiresInteractive bool     `json:"requires_interactive"`
	InteractiveReasons  []string `json:"interactive_reasons"`
	Steps               []struct {
		StageName   string `json:"stage_name"`
		Description string `json:"description"`
	} `json:"steps"`
}

func (r *runner) runArcusStage(ctx context.Context, opts runOpts, packagesRan, partialUpgradeBlocked bool) report.StageResult {
	start := r.env.Now()
	if _, err := exec.LookPath("arcus"); err != nil {
		return report.StageResult{Stage: "arcus", Outcome: report.OutcomeSkipped, Summary: "arcus not installed"}
	}
	r.logf("==> [5/8 arcus]")

	if !opts.nonInteractive {
		if partialUpgradeBlocked {
			// Under --skip packages on Arch with pending pacman -Qu updates, avoid running
			// interactive `arcus apply` (which can install repo packages -> partial upgrade).
			_ = r.runTTY("arcus", []string{"plan"})
			return report.StageResult{
				Stage:      "arcus",
				Outcome:    report.OutcomeBlocked,
				Summary:    "pending official repo updates (pacman -Qu); ran check-only arcus plan to prevent partial upgrade",
				DurationMS: r.env.Now().Sub(start).Milliseconds(),
			}
		}
		if err := r.runTTY("arcus", []string{"apply"}); err != nil {
			return report.StageResult{
				Stage:      "arcus",
				Outcome:    report.OutcomeFailed,
				Summary:    "arcus apply failed: " + err.Error(),
				DurationMS: r.env.Now().Sub(start).Milliseconds(),
			}
		}
		return report.StageResult{
			Stage:      "arcus",
			Outcome:    report.OutcomeOK,
			Summary:    "arcus apply complete",
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	}

	// Non-interactive: always inspect plan first via `arcus apply -n -json`.
	stdout, stderr, err := r.runCaptured(ctx, nil, "arcus", []string{"apply", "-n", "-json"})
	if err != nil {
		return report.StageResult{
			Stage:      "arcus",
			Outcome:    report.OutcomeFailed,
			Summary:    "arcus preview failed: " + firstErrLine(stderr, err),
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	}
	var prev arcusPreviewOut
	if err := json.Unmarshal([]byte(stdout), &prev); err != nil {
		return report.StageResult{
			Stage:      "arcus",
			Outcome:    report.OutcomeFailed,
			Summary:    "parse arcus preview json: " + err.Error(),
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	}
	if len(prev.Steps) == 0 {
		return report.StageResult{
			Stage:      "arcus",
			Outcome:    report.OutcomeUpToDate,
			Summary:    "no pending arcus steps",
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	}
	// Check-only if no --plan-hash was provided OR if packages stage was skipped.
	if opts.planHash == "" || !packagesRan {
		msg := fmt.Sprintf("%d pending arcus step(s)", len(prev.Steps))
		if len(prev.InteractiveReasons) > 0 {
			msg += " (interactive: " + strings.Join(prev.InteractiveReasons, "; ") + ")"
		}
		return report.StageResult{
			Stage:      "arcus",
			Outcome:    report.OutcomeNeedsReview,
			Summary:    msg,
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	}
	if prev.RequiresInteractive {
		return report.StageResult{
			Stage:      "arcus",
			Outcome:    report.OutcomeNeedsReview,
			Summary:    "requires interactive arcus apply: " + strings.Join(prev.InteractiveReasons, "; "),
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	}
	if prev.PlanHash != opts.planHash {
		return report.StageResult{
			Stage:      "arcus",
			Outcome:    report.OutcomeNeedsReview,
			Summary:    "arcus plan changed since preview (re-preview in Backplane to apply)",
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	}

	// Execute pinned non-interactive arcus apply (no cancellable context so active package/file transactions finish cleanly).
	_, applyErrOut, applyErr := r.runCapturedUncancellable(r.stderr, "arcus", []string{"apply", "-non-interactive", "-plan-hash", opts.planHash})
	if applyErr != nil {
		low := strings.ToLower(applyErrOut + " " + applyErr.Error())
		if strings.Contains(low, "plan hash") || strings.Contains(low, "plan changed") || strings.Contains(low, "mismatch") {
			return report.StageResult{
				Stage:      "arcus",
				Outcome:    report.OutcomeNeedsReview,
				Summary:    "arcus plan hash mismatch; re-preview required",
				DurationMS: r.env.Now().Sub(start).Milliseconds(),
			}
		}
		return report.StageResult{
			Stage:      "arcus",
			Outcome:    report.OutcomeFailed,
			Summary:    firstErrLine(applyErrOut, applyErr),
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	}
	return report.StageResult{
		Stage:      "arcus",
		Outcome:    report.OutcomeOK,
		Summary:    fmt.Sprintf("applied %d step(s)", len(prev.Steps)),
		DurationMS: r.env.Now().Sub(start).Milliseconds(),
	}
}

type aurlockUpgradeOut struct {
	SchemaVersion int `json:"schema_version"`
	Upgraded      []struct {
		PkgBase    string   `json:"pkgbase"`
		Names      []string `json:"names"`
		OldVersion string   `json:"old_version"`
		NewVersion string   `json:"new_version"`
		Commit     string   `json:"commit"`
	} `json:"upgraded"`
	AutoApproved []struct {
		PkgBase    string   `json:"pkgbase"`
		Names      []string `json:"names"`
		OldVersion string   `json:"old_version"`
		NewVersion string   `json:"new_version"`
		Commit     string   `json:"commit"`
	} `json:"auto_approved"`
	NeedsApproval []struct {
		PkgBase    string        `json:"pkgbase"`
		Names      []string      `json:"names"`
		OldVersion string        `json:"old_version"`
		NewVersion string        `json:"new_version"`
		Commit     string        `json:"commit"`
		Maintainer string        `json:"maintainer"`
		Flags      []report.Flag `json:"flags"`
		Notes      []string      `json:"notes"`
		CleanBump  bool          `json:"clean_bump"`
	} `json:"needs_approval"`
	UpToDate []string `json:"up_to_date"`
	Failed   []struct {
		PkgBase string `json:"pkgbase"`
		Error   string `json:"error"`
	} `json:"failed"`
}

func (r *runner) runAurlockStage(ctx context.Context, opts runOpts, backend string, partialUpgradeBlocked bool, rep *report.RunReport) (report.StageResult, bool) {
	start := r.env.Now()
	if backend != osbackend.BackendPacman {
		return report.StageResult{Stage: "aurlock", Outcome: report.OutcomeSkipped, Summary: "non-Arch host"}, false
	}
	if _, err := exec.LookPath("aurlock"); err != nil {
		return report.StageResult{Stage: "aurlock", Outcome: report.OutcomeSkipped, Summary: "aurlock not installed"}, false
	}
	if partialUpgradeBlocked {
		return report.StageResult{
			Stage:      "aurlock",
			Outcome:    report.OutcomeBlocked,
			Summary:    "pending official repo updates (pacman -Qu); skipping AUR upgrade to prevent partial upgrade",
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}, false
	}

	r.logf("==> [6/8 aurlock]")
	if !opts.nonInteractive {
		if err := r.runTTY("aurlock", []string{"upgrade"}); err != nil {
			return report.StageResult{
				Stage:      "aurlock",
				Outcome:    report.OutcomeFailed,
				Summary:    "aurlock upgrade failed: " + err.Error(),
				DurationMS: r.env.Now().Sub(start).Milliseconds(),
			}, false
		}
		return report.StageResult{
			Stage:      "aurlock",
			Outcome:    report.OutcomeOK,
			Summary:    "aurlock upgrade complete",
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}, false
	}

	// If the host only opted into repo-upgrade sudoers (no AUR sudoers), do not
	// waste a build and fail; report pending AUR updates cleanly as blocked.
	if err := r.probeAURSudo(ctx); err != nil {
		if stdout, _, oerr := r.runCaptured(ctx, nil, "aurlock", []string{"outdated", "--json"}); oerr == nil {
			var out aurlockOutdatedOut
			if json.Unmarshal([]byte(stdout), &out) == nil {
				for _, p := range out.Packages {
					if !p.Approved {
						rep.NeedsApproval = append(rep.NeedsApproval, p)
					}
				}
			}
		}
		return report.StageResult{
			Stage:      "aurlock",
			Outcome:    report.OutcomeBlocked,
			Summary:    "AUR sudoers not enabled on this host (repo-only opt-in); install AUR updates over SSH",
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}, false
	}

	cmdArgs := []string{"upgrade", "--json", "--non-interactive", "--tend-helper"}
	if opts.approveClean {
		cmdArgs = append(cmdArgs, "--approve-clean")
	}
	// Never attach a cancellable context to aurlock upgrade (invokes pacman -U).
	stdout, stderr, runErr := r.runCapturedUncancellable(r.stderr, "aurlock", cmdArgs)
	var uRep aurlockUpgradeOut
	decErr := json.Unmarshal([]byte(stdout), &uRep)
	if decErr != nil {
		low := strings.ToLower(stderr)
		if strings.Contains(low, "flag provided but not defined") || strings.Contains(low, "unknown command") || strings.Contains(low, "takes no arguments") {
			return report.StageResult{
				Stage:      "aurlock",
				Outcome:    report.OutcomeBlocked,
				Summary:    "aurlock is too old for --json/--tend-helper; run interactive arcus apply first to rebuild aurlock",
				DurationMS: r.env.Now().Sub(start).Milliseconds(),
			}, false
		}
		if runErr != nil {
			return report.StageResult{
				Stage:      "aurlock",
				Outcome:    report.OutcomeFailed,
				Summary:    firstErrLine(stderr, runErr),
				DurationMS: r.env.Now().Sub(start).Milliseconds(),
			}, false
		}
		return report.StageResult{
			Stage:      "aurlock",
			Outcome:    report.OutcomeFailed,
			Summary:    "parse aurlock upgrade json: " + decErr.Error(),
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}, false
	}

	for _, na := range uRep.NeedsApproval {
		rep.NeedsApproval = append(rep.NeedsApproval, report.AURPending{
			PkgBase:      na.PkgBase,
			Names:        na.Names,
			InstalledVer: na.OldVersion,
			AURVer:       na.NewVersion,
			AURCommit:    na.Commit,
			Approved:     false,
			Maintainer:   na.Maintainer,
			Flags:        na.Flags,
			Notes:        na.Notes,
			CleanBump:    na.CleanBump,
		})
	}
	didAuto := len(uRep.AutoApproved) > 0

	if len(uRep.Failed) > 0 {
		var msgs []string
		allSudo := true
		for _, f := range uRep.Failed {
			msgs = append(msgs, fmt.Sprintf("%s: %s", f.PkgBase, f.Error))
			if !isSudoError(f.Error) {
				allSudo = false
			}
		}
		outcome := report.OutcomeFailed
		if allSudo {
			outcome = report.OutcomeBlocked
		}
		return report.StageResult{
			Stage:      "aurlock",
			Outcome:    outcome,
			Summary:    fmt.Sprintf("upgraded=%d auto_approved=%d pending=%d failed=%d (%s)", len(uRep.Upgraded), len(uRep.AutoApproved), len(uRep.NeedsApproval), len(uRep.Failed), strings.Join(msgs, "; ")),
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}, didAuto
	}
	if len(uRep.NeedsApproval) > 0 {
		return report.StageResult{
			Stage:      "aurlock",
			Outcome:    report.OutcomeNeedsApproval,
			Summary:    fmt.Sprintf("upgraded=%d auto_approved=%d pending_approval=%d", len(uRep.Upgraded), len(uRep.AutoApproved), len(uRep.NeedsApproval)),
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}, didAuto
	}
	if len(uRep.Upgraded) > 0 || len(uRep.AutoApproved) > 0 {
		return report.StageResult{
			Stage:      "aurlock",
			Outcome:    report.OutcomeOK,
			Summary:    fmt.Sprintf("upgraded=%d auto_approved=%d", len(uRep.Upgraded), len(uRep.AutoApproved)),
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}, didAuto
	}
	return report.StageResult{
		Stage:      "aurlock",
		Outcome:    report.OutcomeUpToDate,
		Summary:    fmt.Sprintf("%d AUR package(s) up to date", len(uRep.UpToDate)),
		DurationMS: r.env.Now().Sub(start).Milliseconds(),
	}, didAuto
}

func (r *runner) runDotPushStage(ctx context.Context, opts runOpts, repo *dotgit.Repo, autoApproved bool, rep *report.RunReport) report.StageResult {
	start := r.env.Now()
	r.logf("==> [7/8 dot-push]")
	arcusLk, err := lock.AcquireBlocking(r.arcusLockPath())
	if err != nil {
		rep.Approvals = report.ApprovalSync{Status: "push_failed", Message: "acquire arcus lock: " + err.Error()}
		return report.StageResult{
			Stage:      "dot-push",
			Outcome:    report.OutcomeFailed,
			Summary:    rep.Approvals.Message,
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	}
	res := repo.PushApprovals(ctx, autoApproved)
	_ = arcusLk.Close()
	runtime.KeepAlive(arcusLk)

	rep.Approvals = report.ApprovalSync{Status: res.Status, Message: res.Message}
	switch res.Status {
	case "none":
		return report.StageResult{
			Stage:      "dot-push",
			Outcome:    report.OutcomeUpToDate,
			Summary:    res.Message,
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	case "pushed":
		return report.StageResult{
			Stage:      "dot-push",
			Outcome:    report.OutcomeOK,
			Summary:    res.Message,
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	case "push_skipped":
		return report.StageResult{
			Stage:      "dot-push",
			Outcome:    report.OutcomeNeedsReview,
			Summary:    res.Message,
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	default:
		return report.StageResult{
			Stage:      "dot-push",
			Outcome:    report.OutcomeFailed,
			Summary:    res.Message,
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	}
}

func (r *runner) runPostChecksStage(ctx context.Context, opts runOpts, backend string, rep *report.RunReport) {
	start := r.env.Now()
	r.logf("==> [8/8 post-checks]")
	adv := osbackend.CheckAdvisories(ctx, backend, r.homeDir(), r.xdgConfig(), true)
	rep.Advisories = adv

	var notes []string
	if adv.DoctorIssues > 0 {
		notes = append(notes, fmt.Sprintf("arcus doctor: %d issue(s)", adv.DoctorIssues))
	}
	if adv.ArcusUpdateAvail != "" {
		notes = append(notes, adv.ArcusUpdateAvail)
	}
	if len(adv.PacnewFiles) > 0 {
		notes = append(notes, fmt.Sprintf("%d config drift file(s)", len(adv.PacnewFiles)))
	}
	if len(adv.RebuildPackages) > 0 {
		notes = append(notes, fmt.Sprintf("%d package(s) need rebuild", len(adv.RebuildPackages)))
	}
	if adv.RebootRequired {
		notes = append(notes, "reboot required")
	}
	if adv.T3RestartPending {
		notes = append(notes, fmt.Sprintf("t3 restart pending (%s -> %s)", adv.T3HaveVersion, adv.T3WantVersion))
	}
	outcome := report.OutcomeOK
	summary := "clean"
	if len(notes) > 0 {
		if adv.T3RestartPending || adv.RebootRequired {
			outcome = report.OutcomeNeedsRestart
		} else {
			outcome = report.OutcomeNeedsReview
		}
		summary = strings.Join(notes, "; ")
	}
	rep.Stages = append(rep.Stages, report.StageResult{
		Stage:      "post-checks",
		Outcome:    outcome,
		Summary:    summary,
		DurationMS: r.env.Now().Sub(start).Milliseconds(),
	})
}

func (r *runner) insideT3() bool {
	if r.env.InsideT3Cgroup != nil {
		return r.env.InsideT3Cgroup()
	}
	return osbackend.InsideT3ServiceCgroup()
}

func (r *runner) runT3PromptStage(rep *report.RunReport) report.StageResult {
	start := r.env.Now()
	if r.insideT3() {
		fmt.Fprintf(r.stdout, "\nt3 update available (%s -> %s), but running inside t3code.service.\nRun 'tend restart-t3' from outside t3code.service to apply it.\n",
			rep.Advisories.T3HaveVersion, rep.Advisories.T3WantVersion)
		return report.StageResult{
			Stage:      "t3-prompt",
			Outcome:    report.OutcomeNeedsRestart,
			Summary:    "deferred: running inside t3code.service",
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	}
	fmt.Fprintf(r.stdout, "\nt3 service is running %s; binary is %s. Restart t3code.service now? [y/N] ",
		rep.Advisories.T3HaveVersion, rep.Advisories.T3WantVersion)
	line, _ := bufio.NewReader(r.env.Stdin).ReadString('\n')
	ans := strings.ToLower(strings.TrimSpace(line))
	if ans != "y" && ans != "yes" {
		return report.StageResult{
			Stage:      "t3-prompt",
			Outcome:    report.OutcomeSkipped,
			Summary:    "user declined restart",
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	}
	if err := r.runTTY("t3", []string{"service", "install"}); err != nil {
		return report.StageResult{
			Stage:      "t3-prompt",
			Outcome:    report.OutcomeFailed,
			Summary:    "t3 service install failed: " + err.Error(),
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	}
	rep.Advisories.T3RestartPending = false
	return report.StageResult{
		Stage:      "t3-prompt",
		Outcome:    report.OutcomeOK,
		Summary:    "restarted t3code.service",
		DurationMS: r.env.Now().Sub(start).Milliseconds(),
	}
}

func (r *runner) printHumanSummary(rep report.RunReport) {
	fmt.Fprintf(r.stdout, "\n=== tend summary (%s, %s) ===\n", rep.Status, rep.OSBackend)
	for _, s := range rep.Stages {
		if s.Summary != "" {
			fmt.Fprintf(r.stdout, "  %-12s %-14s %s\n", s.Stage, s.Outcome, s.Summary)
		} else {
			fmt.Fprintf(r.stdout, "  %-12s %s\n", s.Stage, s.Outcome)
		}
	}
	if len(rep.NeedsApproval) > 0 {
		fmt.Fprintf(r.stdout, "\nAUR packages awaiting review:\n")
		for _, p := range rep.NeedsApproval {
			fmt.Fprintf(r.stdout, "  %s %s -> %s (%s)\n", p.PkgBase, p.InstalledVer, p.AURVer, shortSHA(p.AURCommit))
		}
	}
	if len(rep.Advisories.PacnewFiles) > 0 {
		fmt.Fprintf(r.stdout, "\nConfig drift files:\n")
		for _, f := range rep.Advisories.PacnewFiles {
			fmt.Fprintf(r.stdout, "  %s\n", f)
		}
	}
	if len(rep.Advisories.RebuildPackages) > 0 {
		fmt.Fprintf(r.stdout, "\nPackages needing rebuild:\n")
		for _, rb := range rep.Advisories.RebuildPackages {
			fmt.Fprintf(r.stdout, "  %s -> %s\n", rb.Package, rb.Hint)
		}
	}
	if rep.Advisories.RebootRequired {
		fmt.Fprintf(r.stdout, "\nReboot required: %s\n", rep.Advisories.RebootReason)
	}
}

// --- Standalone subcommands ---

type aurlockOutdatedOut struct {
	SchemaVersion int                 `json:"schema_version"`
	Packages      []report.AURPending `json:"packages"`
}

func (r *runner) checkCmd(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var probeSudo, jsonOut bool
	var runID string
	fs.BoolVar(&probeSudo, "probe-sudo", false, "")
	fs.StringVar(&runID, "run-id", "", "")
	fs.BoolVar(&jsonOut, "json", false, "")
	if err := fs.Parse(args); err != nil {
		return r.emitRunError(jsonOut, fmt.Errorf("check: %w", err))
	}
	if fs.NArg() > 0 {
		return r.emitRunError(jsonOut, errors.New("check takes no positional arguments"))
	}
	if runID != "" && !report.ValidRunID(runID) {
		return r.emitRunError(jsonOut, fmt.Errorf("invalid --run-id %q", runID))
	}

	backend, proxmox := osbackend.Detect()
	rep := report.CheckReport{
		SchemaVersion: report.SchemaVersion,
		TendVersion:   r.env.Version,
		OSBackend:     backend,
		Proxmox:       proxmox,
		LockHeld:      lock.IsHeld(r.tendLockPath()),
	}
	if probeSudo {
		ok := r.probeSudo(ctx) == nil
		rep.SudoReady = &ok
	}

	if pkgs, err := osbackend.CheckPackages(ctx, backend); err != nil {
		rep.PackagesError = err.Error()
	} else {
		rep.PackagesPending = pkgs
		rep.PackagesCount = len(pkgs)
		for _, p := range pkgs {
			if p.Major {
				rep.PackagesMajor++
			}
		}
	}

	if backend == osbackend.BackendPacman {
		if _, err := exec.LookPath("aurlock"); err == nil {
			stdout, stderr, err := r.runCaptured(ctx, nil, "aurlock", []string{"outdated", "--json"})
			if err != nil {
				rep.AURError = firstErrLine(stderr, err)
			} else {
				var out aurlockOutdatedOut
				if jerr := json.Unmarshal([]byte(stdout), &out); jerr != nil {
					rep.AURError = "parse aurlock outdated json: " + jerr.Error()
				} else {
					rep.AUROutdated = out.Packages
				}
			}
		}
	}

	for _, tool := range []string{"rustup", "claude", "codex", "agy", "arcus", "aurlock", "t3"} {
		if _, err := exec.LookPath(tool); err == nil {
			rep.Tools = append(rep.Tools, tool)
		}
	}

	// Read-only OS + t3 advisories only (never duplicate arcus status / dot fetch).
	rep.Advisories = osbackend.CheckAdvisories(ctx, backend, r.homeDir(), r.xdgConfig(), false)
	if rs, err := report.ReadRunState(r.tendStateDir(), runID, rep.LockHeld); err == nil {
		rep.RunState = rs
	}

	if jsonOut {
		return r.writeJSON(rep)
	}
	fmt.Fprintf(r.stdout, "tend %s (%s)\n", rep.TendVersion, rep.OSBackend)
	fmt.Fprintf(r.stdout, "packages pending: %d (major: %d)\n", rep.PackagesCount, rep.PackagesMajor)
	if rep.PackagesError != "" {
		fmt.Fprintf(r.stdout, "packages error: %s\n", rep.PackagesError)
	}
	if backend == osbackend.BackendPacman {
		fmt.Fprintf(r.stdout, "aur outdated: %d\n", len(rep.AUROutdated))
		if rep.AURError != "" {
			fmt.Fprintf(r.stdout, "aur error: %s\n", rep.AURError)
		}
	}
	if rep.Advisories.RebootRequired {
		fmt.Fprintf(r.stdout, "reboot required: %s\n", rep.Advisories.RebootReason)
	}
	if rep.Advisories.T3RestartPending {
		fmt.Fprintf(r.stdout, "t3 restart pending: %s -> %s\n", rep.Advisories.T3HaveVersion, rep.Advisories.T3WantVersion)
	}
	return exitOK
}

func (r *runner) diffAURCmd(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("diff-aur", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var maxBytes int
	var jsonOut bool
	fs.IntVar(&maxBytes, "max-bytes", 256<<10, "")
	fs.BoolVar(&jsonOut, "json", false, "")
	pos, err := parseFlexible(fs, args)
	if err != nil {
		return r.emitRunError(jsonOut, fmt.Errorf("diff-aur: %w", err))
	}
	if len(pos) != 2 {
		return r.emitRunError(jsonOut, errors.New("usage: tend diff-aur [--max-bytes N] [--json] [--] <pkgbase> <commit>"))
	}
	pkgbase, commit := pos[0], pos[1]
	if !validPkgBaseRe.MatchString(pkgbase) || !validCommitRe.MatchString(commit) {
		return r.emitRunError(jsonOut, fmt.Errorf("invalid pkgbase %q or commit %q", pkgbase, commit))
	}
	cmdArgs := []string{"diff", "--max-bytes", strconv.Itoa(maxBytes)}
	if jsonOut {
		cmdArgs = append(cmdArgs, "--json")
	}
	cmdArgs = append(cmdArgs, "--", pkgbase, commit)
	stdout, stderr, err := r.runCaptured(ctx, nil, "aurlock", cmdArgs)
	if err != nil {
		return r.emitRunError(jsonOut, errors.New(firstErrLine(stderr, err)))
	}
	_, _ = r.stdout.Write([]byte(stdout))
	return exitOK
}

func (r *runner) adviseAURCmd(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("advise-aur", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var jsonOut bool
	fs.BoolVar(&jsonOut, "json", false, "")
	pos, err := parseFlexible(fs, args)
	if err != nil {
		return r.emitRunError(jsonOut, fmt.Errorf("advise-aur: %w", err))
	}
	if len(pos) != 2 {
		return r.emitRunError(jsonOut, errors.New("usage: tend advise-aur [--json] [--] <pkgbase> <commit>"))
	}
	pkgbase, commit := pos[0], pos[1]
	if !validPkgBaseRe.MatchString(pkgbase) || !validCommitRe.MatchString(commit) {
		return r.emitRunError(jsonOut, fmt.Errorf("invalid pkgbase %q or commit %q", pkgbase, commit))
	}
	cmdArgs := []string{"advise"}
	if jsonOut {
		cmdArgs = append(cmdArgs, "--json")
	}
	cmdArgs = append(cmdArgs, "--", pkgbase, commit)
	stdout, stderr, err := r.runCaptured(ctx, nil, "aurlock", cmdArgs)
	if err != nil {
		return r.emitRunError(jsonOut, errors.New(firstErrLine(stderr, err)))
	}
	_, _ = r.stdout.Write([]byte(stdout))
	return exitOK
}

type approveAURReport struct {
	SchemaVersion int                 `json:"schema_version"`
	TendVersion   string              `json:"tend_version"`
	PkgBase       string              `json:"pkgbase"`
	Commit        string              `json:"commit"`
	Approved      bool                `json:"approved"`
	InstallState  string              `json:"install_state"` // skipped, ok, blocked, failed
	InstallError  string              `json:"install_error,omitempty"`
	Approvals     report.ApprovalSync `json:"approvals"`
	Status        string              `json:"status"` // completed, blocked, failed
	Error         string              `json:"error,omitempty"`
}

func (r *runner) approveAURCmd(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("approve-aur", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var network, install, jsonOut bool
	fs.BoolVar(&network, "network", false, "")
	fs.BoolVar(&install, "install", false, "")
	fs.BoolVar(&jsonOut, "json", false, "")
	pos, err := parseFlexible(fs, args)
	if err != nil {
		return r.emitRunError(jsonOut, fmt.Errorf("approve-aur: %w", err))
	}
	if len(pos) != 2 {
		return r.emitRunError(jsonOut, errors.New("usage: tend approve-aur [--network] [--install] [--json] [--] <pkgbase> <commit>"))
	}
	pkgbase, commit := pos[0], pos[1]
	if !validPkgBaseRe.MatchString(pkgbase) || !validCommitRe.MatchString(commit) {
		return r.emitRunError(jsonOut, fmt.Errorf("invalid pkgbase %q or commit %q", pkgbase, commit))
	}

	out := approveAURReport{
		SchemaVersion: report.SchemaVersion,
		TendVersion:   r.env.Version,
		PkgBase:       pkgbase,
		Commit:        commit,
		InstallState:  "skipped",
		Approvals:     report.ApprovalSync{Status: "none"},
		Status:        "completed",
	}

	lk, err := lock.Acquire(r.tendLockPath())
	if err != nil {
		out.Status = "blocked"
		out.Error = err.Error()
		return r.emitApproveResult(jsonOut, out)
	}
	defer func() {
		_ = lk.Close()
		runtime.KeepAlive(lk)
	}()

	repo, err := dotgit.Discover(ctx, r.homeDir(), r.xdgConfig(), r.hostname(), true)
	if err != nil {
		out.Status = "blocked"
		out.Error = err.Error()
		return r.emitApproveResult(jsonOut, out)
	}

	// If --install is requested, check pacman -Qu BEFORE mutating approved so we
	// never leave a partial-upgrade install attempt half-approved.
	if install {
		hasUp, qerr := osbackend.PacmanQuHasUpdates(ctx)
		if qerr != nil {
			out.Status = "blocked"
			out.InstallState = "blocked"
			out.Error = "pacman -Qu check failed: " + qerr.Error()
			return r.emitApproveResult(jsonOut, out)
		}
		if hasUp {
			out.Status = "blocked"
			out.InstallState = "blocked"
			out.Error = "pending official repo updates (pacman -Qu); run Full Update before installing AUR updates"
			return r.emitApproveResult(jsonOut, out)
		}
	}

	// 1. Record approval pinned to <commit>.
	apArgs := []string{"approve", "--json"}
	if network {
		apArgs = append(apArgs, "--network")
	}
	apArgs = append(apArgs, "--", pkgbase, commit)
	if _, stderr, err := r.runCaptured(ctx, nil, "aurlock", apArgs); err != nil {
		out.Status = "failed"
		out.Error = firstErrLine(stderr, err)
		return r.emitApproveResult(jsonOut, out)
	}
	out.Approved = true

	// 2. Optionally install exact reviewed commit via tend helper (only when AUR sudoers opted in).
	if install {
		if err := r.probeAURSudo(ctx); err != nil {
			out.InstallState = "blocked"
			out.InstallError = "AUR sudoers not enabled on this host (approval recorded & pushed; install via SSH): " + err.Error()
		} else {
			upArgs := []string{"upgrade", "--json", "--non-interactive", "--tend-helper", "--only", pkgbase, "--commit", commit}
			stdout, stderr, uerr := r.runCapturedUncancellable(r.stderr, "aurlock", upArgs)
			var uRep aurlockUpgradeOut
			if jerr := json.Unmarshal([]byte(stdout), &uRep); jerr == nil {
				if len(uRep.Failed) > 0 {
					msg := uRep.Failed[0].Error
					if isSudoError(msg) {
						out.InstallState = "blocked"
						out.InstallError = msg
					} else {
						out.InstallState = "failed"
						out.InstallError = msg
						out.Status = "failed"
					}
				} else {
					out.InstallState = "ok"
				}
			} else if uerr != nil {
				msg := firstErrLine(stderr, uerr)
				if isSudoError(msg) || isSudoError(stderr) {
					out.InstallState = "blocked"
					out.InstallError = msg
				} else {
					out.InstallState = "failed"
					out.InstallError = msg
					out.Status = "failed"
				}
			} else {
				out.InstallState = "ok"
			}
		}
	}

	// 3. Stage 7 dot-push so the recorded approval syncs fleet-wide even if install was blocked.
	arcusLk, aerr := lock.AcquireBlocking(r.arcusLockPath())
	if aerr != nil {
		out.Approvals = report.ApprovalSync{Status: "push_failed", Message: aerr.Error()}
	} else {
		pres := repo.PushApprovals(ctx, false)
		_ = arcusLk.Close()
		runtime.KeepAlive(arcusLk)
		out.Approvals = report.ApprovalSync{Status: pres.Status, Message: pres.Message}
	}

	return r.emitApproveResult(jsonOut, out)
}

func (r *runner) emitApproveResult(jsonOut bool, out approveAURReport) int {
	if jsonOut {
		_ = r.writeJSON(out)
	} else {
		if out.Error != "" {
			fmt.Fprintf(r.stderr, "tend approve-aur: %s\n", out.Error)
		} else {
			fmt.Fprintf(r.stdout, "approved %s (%s): install=%s push=%s\n", out.PkgBase, shortSHA(out.Commit), out.InstallState, out.Approvals.Status)
			if out.InstallError != "" {
				fmt.Fprintf(r.stderr, "install notice: %s\n", out.InstallError)
			}
		}
	}
	if out.Status == "failed" || out.Status == "blocked" {
		return exitFail
	}
	return exitOK
}

func (r *runner) restartT3Cmd(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("restart-t3", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var jsonOut bool
	fs.BoolVar(&jsonOut, "json", false, "")
	if err := fs.Parse(args); err != nil {
		return r.emitRunError(jsonOut, fmt.Errorf("restart-t3: %w", err))
	}
	if fs.NArg() > 0 {
		return r.emitRunError(jsonOut, errors.New("restart-t3 takes no positional arguments"))
	}
	if r.insideT3() {
		return r.emitRunError(jsonOut, errors.New("refusing to restart t3code.service from inside t3code.service"))
	}
	if _, err := exec.LookPath("t3"); err != nil {
		return r.emitRunError(jsonOut, errors.New("t3 not installed"))
	}
	if jsonOut {
		_, stderr, err := r.runCaptured(ctx, nil, "t3", []string{"service", "install"})
		if err != nil {
			return r.emitRunError(true, errors.New(firstErrLine(stderr, err)))
		}
		return r.writeJSON(map[string]any{
			"schema_version": report.SchemaVersion,
			"tend_version":   r.env.Version,
			"status":         "completed",
			"message":        "restarted t3code.service",
		})
	}
	if err := r.runTTY("t3", []string{"service", "install"}); err != nil {
		fmt.Fprintf(r.stderr, "tend restart-t3: %v\n", err)
		return exitFail
	}
	fmt.Fprintln(r.stdout, "restarted t3code.service")
	return exitOK
}

func shortSHA(s string) string {
	if len(s) > 7 {
		return s[:7]
	}
	return s
}

func isSudoError(s string) bool {
	low := strings.ToLower(s)
	return strings.Contains(low, "sudo:") ||
		strings.Contains(low, "password is required") ||
		strings.Contains(low, "not allowed to execute") ||
		strings.Contains(low, "may not run sudo")
}

func firstErrLine(stderr string, err error) string {
	for line := range strings.Lines(stderr) {
		t := strings.TrimSpace(line)
		if t != "" {
			return t
		}
	}
	if err != nil {
		return err.Error()
	}
	return "command failed"
}
