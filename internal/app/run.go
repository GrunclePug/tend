package app

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/grunclepug/rig/flexflag"
	"github.com/grunclepug/rig/flock"

	"github.com/grunclepug/tend/internal/config"
	"github.com/grunclepug/tend/internal/dotgit"
	"github.com/grunclepug/tend/internal/execsys"
	"github.com/grunclepug/tend/internal/osbackend"
	"github.com/grunclepug/tend/internal/report"
)

var builtinStages = []string{
	"dot-pull", "packages", "arcus", "aur", "dot-push", "post-checks", "services",
}

type runOpts struct {
	only           map[string]bool
	skip           map[string]bool
	dotRev         string
	planHash       string
	runID          string
	approveClean   bool
	applySafeArcus bool
	jsonOut        bool
	nonInteractive bool
}

func (o runOpts) stageEnabled(name string) bool {
	if len(o.only) > 0 && !o.only[name] {
		return false
	}
	return !o.skip[name]
}

func parseStageList(raw string, cfg config.Config) (map[string]bool, error) {
	out := map[string]bool{}
	if strings.TrimSpace(raw) == "" {
		return out, nil
	}
	valid := slices.Clone(builtinStages)
	for _, s := range cfg.Steps {
		valid = append(valid, s.Name)
	}
	for _, part := range strings.Split(raw, ",") {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		if p == "aurlock" {
			p = "aur"
		}
		if !slices.Contains(valid, p) {
			return nil, fmt.Errorf("unknown stage %q (valid: %s)", p, strings.Join(valid, ", "))
		}
		out[p] = true
	}
	return out, nil
}

func (r *runner) runCmd(ctx context.Context, args []string) int {
	fs := newCommandFlags("run")
	var onlyRaw, skipRaw string
	var opts runOpts
	fs.StringVar(&onlyRaw, "only", "", "Run only the specified comma-separated stages or steps")
	fs.StringVar(&skipRaw, "skip", "", "Skip the specified comma-separated stages or steps")
	fs.StringVar(&opts.dotRev, "dot-rev", "", "Require this dotfiles commit for unattended runs")
	fs.StringVar(&opts.planHash, "plan-hash", "", "Apply the reviewed arcus plan with this SHA-256 hash")
	fs.StringVar(&opts.runID, "run-id", "", "Use this ID for the saved run report")
	fs.BoolVar(&opts.approveClean, "approve-clean", false, "Approve eligible clean AUR updates")
	fs.BoolVar(&opts.applySafeArcus, "apply-safe-arcus", false, "Apply arcus changes eligible for unattended mode")
	fs.BoolVar(&opts.jsonOut, "json", false, "Write the result as JSON")
	fs.BoolVar(&opts.nonInteractive, "non-interactive", false, "Run without prompts")
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		return r.commandHelp(fs, "")
	} else if err != nil {
		return r.emitRunError(opts.jsonOut, fmt.Errorf("run: %w", err))
	}
	if fs.NArg() > 0 {
		return r.emitRunError(opts.jsonOut, errors.New("run takes no positional arguments"))
	}
	if opts.jsonOut {
		opts.nonInteractive = true
	}
	explicitNonInteractive := opts.nonInteractive
	if !r.env.TTY {
		opts.nonInteractive = true
	}

	// Load configuration once before any dotfiles pull so pulled changes apply
	// on the next invocation rather than mutating the in-flight run.
	cfg, cfgErr := r.loadConfig()
	if cfgErr != nil {
		return r.emitRunError(opts.jsonOut, cfgErr)
	}

	var err error
	if opts.only, err = parseStageList(onlyRaw, cfg); err != nil {
		return r.emitRunError(opts.jsonOut, err)
	}
	if opts.skip, err = parseStageList(skipRaw, cfg); err != nil {
		return r.emitRunError(opts.jsonOut, err)
	}
	if opts.dotRev != "" {
		if cfg.Dotfiles == "" {
			return r.emitRunError(opts.jsonOut, errors.New("--dot-rev cannot be used when dotfiles is not configured"))
		}
		if !validCommitRe.MatchString(opts.dotRev) {
			return r.emitRunError(opts.jsonOut, fmt.Errorf("invalid --dot-rev %q", opts.dotRev))
		}
	}
	if opts.planHash != "" {
		if !cfg.Arcus {
			return r.emitRunError(opts.jsonOut, errors.New("--plan-hash cannot be used when arcus is not enabled"))
		}
		if !validPlanHash.MatchString(opts.planHash) {
			return r.emitRunError(opts.jsonOut, fmt.Errorf("invalid --plan-hash %q", opts.planHash))
		}
	}
	if opts.approveClean {
		if !explicitNonInteractive {
			return r.emitRunError(opts.jsonOut, errors.New("--approve-clean requires --non-interactive"))
		}
		if cfg.AUR != "aurlock" {
			return r.emitRunError(opts.jsonOut, errors.New("--approve-clean requires aur = \"aurlock\" in config.toml"))
		}
	}
	if opts.applySafeArcus {
		if !explicitNonInteractive {
			return r.emitRunError(opts.jsonOut, errors.New("--apply-safe-arcus requires --non-interactive"))
		}
		if !cfg.Arcus {
			return r.emitRunError(opts.jsonOut, errors.New("--apply-safe-arcus requires arcus = true in config.toml"))
		}
		if opts.planHash != "" {
			return r.emitRunError(opts.jsonOut, errors.New("--apply-safe-arcus cannot be combined with --plan-hash"))
		}
	}
	if opts.runID == "" {
		opts.runID = genRunID(r.env.Now())
	} else if !report.ValidRunID(opts.runID) {
		return r.emitRunError(opts.jsonOut, fmt.Errorf("invalid --run-id %q", opts.runID))
	}

	if err := r.resolveStateHome(); err != nil {
		return r.emitRunError(opts.jsonOut, err)
	}

	backend, proxmox := osbackend.Detect()
	tendBin, _, dualWarn, binErr := r.resolveTendBin()

	started := r.env.Now().UTC()
	rep := report.RunReport{
		SchemaVersion: report.SchemaVersion,
		TendVersion:   r.env.Version,
		RunID:         opts.runID,
		Host:          r.hostname(),
		OSBackend:     backend,
		Status:        "running",
		StartedAt:     started,
		Approvals:     report.ApprovalSync{Status: "none"},
	}

	// Stage 0: preflight (acquire tend.lock, verify optional dotfiles, probe sudo if needed).
	preStart := r.env.Now()
	lk, err := r.acquireTendLock()
	if err != nil {
		rep.Status = "blocked"
		now := r.env.Now().UTC()
		rep.FinishedAt = &now
		rep.Stages = append(rep.Stages, report.StageResult{
			Stage:      "preflight",
			Outcome:    report.OutcomeBlocked,
			Summary:    err.Error(),
			DurationMS: r.env.Now().Sub(preStart).Milliseconds(),
		})
		return r.finishRun(opts, rep, false)
	}
	defer func() {
		_ = lk.Close()
		runtime.KeepAlive(lk)
	}()
	// Only the lock keeps another run from taking the ID after this look.
	if report.HasRunState(r.tendStateDir(), opts.runID) {
		return r.emitRunError(opts.jsonOut, fmt.Errorf("the run ID %q is taken, and `tend check --run-id` shows its report", opts.runID))
	}

	r.checkpoint(rep)
	recordStage := func(st report.StageResult) {
		rep.Stages = append(rep.Stages, st)
		r.checkpoint(rep)
	}

	var repo *dotgit.Repo
	needDot := cfg.Dotfiles != "" && (opts.stageEnabled("dot-pull") || opts.stageEnabled("dot-push"))
	if needDot {
		repo, err = dotgit.Discover(ctx, cfg.Dotfiles, r.homeDir(), r.configHome, rep.Host, cfg.AUR == "aurlock", opts.nonInteractive)
		if err != nil {
			outcome := report.OutcomeFailed
			status := "failed"
			if errors.Is(err, dotgit.ErrDotBlocked) {
				outcome = report.OutcomeBlocked
				status = "blocked"
			}
			rep.Status = status
			rep.Stages = append(rep.Stages, report.StageResult{
				Stage:      "preflight",
				Outcome:    outcome,
				Summary:    err.Error(),
				DurationMS: r.env.Now().Sub(preStart).Milliseconds(),
			})
			r.maybeRunPostChecks(ctx, opts, cfg, backend, dualWarn, &rep)
			return r.finishRun(opts, rep, true)
		}
	}

	packagesWillRun := cfg.Packages && opts.stageEnabled("packages") && !proxmox && (backend == osbackend.BackendPacman || backend == osbackend.BackendApt)
	if packagesWillRun {
		if opts.nonInteractive {
			if err := r.probeSudo(ctx, tendBin, binErr); err != nil {
				rep.Status = "blocked"
				rep.Stages = append(rep.Stages, report.StageResult{
					Stage:      "preflight",
					Outcome:    report.OutcomeBlocked,
					Summary:    err.Error(),
					DurationMS: r.env.Now().Sub(preStart).Milliseconds(),
				})
				r.maybeRunPostChecks(ctx, opts, cfg, backend, dualWarn, &rep)
				return r.finishRun(opts, rep, true)
			}
		} else {
			if r.probeSudo(ctx, tendBin, binErr) != nil {
				if err := r.runTTY("sudo", []string{"-v"}); err != nil {
					rep.Status = "blocked"
					rep.Stages = append(rep.Stages, report.StageResult{
						Stage:      "preflight",
						Outcome:    report.OutcomeBlocked,
						Summary:    "sudo authentication failed: " + err.Error(),
						DurationMS: r.env.Now().Sub(preStart).Milliseconds(),
					})
					r.maybeRunPostChecks(ctx, opts, cfg, backend, dualWarn, &rep)
					return r.finishRun(opts, rep, true)
				}
			}
		}
	}

	preSummary := "backend=" + backend
	if repo != nil {
		preSummary += " dotfiles=" + repo.Branch
	}
	recordStage(report.StageResult{
		Stage:      "preflight",
		Outcome:    report.OutcomeOK,
		Summary:    preSummary,
		DurationMS: r.env.Now().Sub(preStart).Milliseconds(),
	})

	// Stage 1: dot-pull (when dotfiles configured; hard-aborts stages 2..dot-push on failure).
	aborted := false
	dotPullFailed := false
	interrupted := false
	if cfg.Dotfiles != "" {
		if r.stopRequested() && opts.stageEnabled("dot-pull") {
			recordStage(report.StageResult{Stage: "dot-pull", Outcome: report.OutcomeSkipped, Summary: "interrupted"})
			aborted = true
			interrupted = true
		} else if opts.stageEnabled("dot-pull") {
			st := r.runDotPullStage(ctx, opts, cfg, repo)
			recordStage(st)
			if st.Outcome == report.OutcomeFailed || st.Outcome == report.OutcomeBlocked {
				aborted = true
				dotPullFailed = true
			}
		} else {
			recordStage(report.StageResult{Stage: "dot-pull", Outcome: report.OutcomeSkipped})
		}
	}

	packagesRan := false
	packagesFailed := false
	partialUpgradeBlocked := false
	if !aborted && cfg.Packages {
		if r.stopRequested() && opts.stageEnabled("packages") {
			recordStage(report.StageResult{Stage: "packages", Outcome: report.OutcomeSkipped, Summary: "interrupted"})
			aborted = true
			interrupted = true
		} else if opts.stageEnabled("packages") {
			st := r.runPackagesStage(ctx, opts, backend, proxmox, tendBin, binErr)
			recordStage(st)
			switch st.Outcome {
			case report.OutcomeOK, report.OutcomeUpToDate:
				packagesRan = true
			case report.OutcomeFailed, report.OutcomeBlocked:
				packagesFailed = true
			}
		} else {
			recordStage(report.StageResult{Stage: "packages", Outcome: report.OutcomeSkipped, Summary: "skipped by flag"})
			if backend == osbackend.BackendPacman && (cfg.Arcus || cfg.AUR != "") {
				if hasUp, qerr := osbackend.PacmanQuHasUpdates(ctx); qerr != nil || hasUp {
					partialUpgradeBlocked = true
				}
			}
		}
	} else if !aborted && !cfg.Packages && backend == osbackend.BackendPacman && (cfg.Arcus || cfg.AUR != "") {
		if hasUp, qerr := osbackend.PacmanQuHasUpdates(ctx); qerr != nil || hasUp {
			partialUpgradeBlocked = true
		}
	}

	// User [[step]] entries anchored after "packages" (before arcus/aur).
	requiredStepFailed := false
	pkgSteps := cfg.StepsAfter(config.AnchorPackages)
	if !aborted && !packagesFailed {
		stepInterrupted, reqFailed := r.runUserSteps(ctx, opts, pkgSteps, &rep)
		if stepInterrupted {
			aborted = true
			interrupted = true
		}
		if reqFailed {
			requiredStepFailed = true
		}
	} else if !aborted && packagesFailed {
		for _, s := range pkgSteps {
			recordStage(report.StageResult{Stage: s.Name, Outcome: report.OutcomeSkipped, Summary: "skipped after packages failure"})
		}
	}

	// Built-in arcus stage (opt-in via arcus = true).
	arcusFailed := false
	if !aborted && !packagesFailed && !requiredStepFailed && cfg.Arcus {
		if r.stopRequested() && opts.stageEnabled("arcus") {
			recordStage(report.StageResult{Stage: "arcus", Outcome: report.OutcomeSkipped, Summary: "interrupted"})
			aborted = true
			interrupted = true
		} else if opts.stageEnabled("arcus") {
			st := r.runArcusStage(ctx, opts, repo, packagesRan, partialUpgradeBlocked)
			recordStage(st)
			if st.Outcome == report.OutcomeFailed {
				arcusFailed = true
			}
		} else {
			recordStage(report.StageResult{Stage: "arcus", Outcome: report.OutcomeSkipped})
		}
	} else if !aborted && (packagesFailed || requiredStepFailed) && cfg.Arcus {
		recordStage(report.StageResult{Stage: "arcus", Outcome: report.OutcomeSkipped, Summary: "skipped after earlier failure"})
	}

	// Built-in AUR stage (opt-in via aur = "aurlock" | "yay" | "paru"; Arch only).
	didAutoApprove := false
	aurFailed := false
	if !aborted && !packagesFailed && !requiredStepFailed && !arcusFailed && cfg.AUR != "" {
		if r.stopRequested() && opts.stageEnabled("aur") {
			recordStage(report.StageResult{Stage: "aur", Outcome: report.OutcomeSkipped, Summary: "interrupted"})
			aborted = true
			interrupted = true
		} else if opts.stageEnabled("aur") {
			st, autoAp := r.runAURStage(ctx, opts, cfg, backend, partialUpgradeBlocked, tendBin, binErr, &rep)
			didAutoApprove = autoAp
			recordStage(st)
			if st.Outcome == report.OutcomeFailed {
				aurFailed = true
			}
		} else {
			recordStage(report.StageResult{Stage: "aur", Outcome: report.OutcomeSkipped})
		}
	} else if !aborted && (packagesFailed || requiredStepFailed || arcusFailed) && cfg.AUR != "" {
		recordStage(report.StageResult{Stage: "aur", Outcome: report.OutcomeSkipped, Summary: "skipped after earlier failure"})
	}

	// User [[step]] entries anchored after "aur".
	aurSteps := cfg.StepsAfter(config.AnchorAUR)
	if !aborted && !packagesFailed && !requiredStepFailed && !arcusFailed && !aurFailed {
		stepInterrupted, _ := r.runUserSteps(ctx, opts, aurSteps, &rep)
		if stepInterrupted {
			aborted = true
			interrupted = true
		}
	} else if !aborted && (packagesFailed || requiredStepFailed || arcusFailed || aurFailed) {
		for _, s := range aurSteps {
			recordStage(report.StageResult{Stage: s.Name, Outcome: report.OutcomeSkipped, Summary: "skipped after earlier failure"})
		}
	}

	// Built-in dot-push stage (runs whenever dotfiles has a tracked approvals file
	// and dot-pull did not fail, even after partial failures or post-AUR interrupts,
	// so recorded approvals are never stranded).
	if !dotPullFailed && repo != nil && repo.HasTrackedApprovals() {
		if opts.stageEnabled("dot-push") {
			st := r.runDotPushStage(ctx, cfg, repo, didAutoApprove, &rep)
			recordStage(st)
		} else {
			recordStage(report.StageResult{Stage: "dot-push", Outcome: report.OutcomeSkipped})
		}
	}

	// Built-in post-checks stage (always read-only; never flips run status to failed).
	r.maybeRunPostChecks(ctx, opts, cfg, backend, dualWarn, &rep)

	// Interactive-only watched-service restart prompts dead last.
	reader := bufio.NewReader(r.env.Stdin)
	if !r.stopRequested() && !opts.nonInteractive && opts.stageEnabled("services") && len(rep.Advisories.ServicesPending) > 0 {
		st := r.runServicesPromptStage(cfg, &rep, reader)
		rep.Stages = append(rep.Stages, st)
	}

	rep.Status = computeOverallStatus(rep.Stages, cfg)
	if (interrupted || r.stopRequested()) && rep.Status == "completed" {
		rep.Status = "interrupted"
	}
	code := r.finishRun(opts, rep, true)
	// Viewing a diff must never keep a completed update locked or change its result.
	_ = lk.Close()
	if rep.Status == "completed" && !opts.nonInteractive && r.env.StdoutTTY && r.env.Stdin != nil &&
		len(rep.Advisories.PacnewFiles) > 0 && !r.stopRequested() {
		r.reviewConfigs(ctx, reader, rep.Advisories.PacnewFiles)
	}
	return code
}

func (r *runner) maybeRunPostChecks(ctx context.Context, opts runOpts, cfg config.Config, backend, dualWarn string, rep *report.RunReport) {
	if !opts.stageEnabled("post-checks") {
		return
	}
	if !cfg.Checks && len(cfg.Services) == 0 && !cfg.Arcus && dualWarn == "" {
		return
	}
	r.runPostChecksStage(ctx, cfg, backend, dualWarn, rep)
}

func (r *runner) runUserSteps(ctx context.Context, opts runOpts, steps []config.Step, rep *report.RunReport) (aborted bool, requiredFailed bool) {
	for i, step := range steps {
		if r.stopRequested() && opts.stageEnabled(step.Name) {
			rep.Stages = append(rep.Stages, report.StageResult{
				Stage:   step.Name,
				Outcome: report.OutcomeSkipped,
				Summary: "interrupted",
			})
			return true, false
		}
		if !opts.stageEnabled(step.Name) {
			rep.Stages = append(rep.Stages, report.StageResult{
				Stage:   step.Name,
				Outcome: report.OutcomeSkipped,
			})
			continue
		}
		st := r.runSingleStep(ctx, opts, step)
		rep.Stages = append(rep.Stages, st)
		r.checkpoint(*rep)
		if st.Outcome == report.OutcomeFailed && step.Required {
			for _, rem := range steps[i+1:] {
				rep.Stages = append(rep.Stages, report.StageResult{
					Stage:   rem.Name,
					Outcome: report.OutcomeSkipped,
					Summary: "skipped after earlier failure",
				})
			}
			return false, true
		}
	}
	return false, false
}

func (r *runner) runSingleStep(ctx context.Context, opts runOpts, step config.Step) report.StageResult {
	start := r.env.Now()
	if step.Interactive && opts.nonInteractive {
		return report.StageResult{
			Stage:      step.Name,
			Outcome:    report.OutcomeSkipped,
			Summary:    "interactive-only step",
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	}
	if _, err := exec.LookPath(step.Run[0]); err != nil {
		if step.Required {
			return report.StageResult{
				Stage:      step.Name,
				Outcome:    report.OutcomeFailed,
				Summary:    "required command not installed",
				DurationMS: r.env.Now().Sub(start).Milliseconds(),
			}
		}
		return report.StageResult{
			Stage:      step.Name,
			Outcome:    report.OutcomeSkipped,
			Summary:    "not installed",
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	}
	r.logf("==> [%s]", step.Name)
	var err error
	var stderr string
	if opts.nonInteractive {
		stepCtx, cancel := context.WithTimeout(ctx, step.Timeout)
		_, stderr, err = r.runCaptured(stepCtx, r.stderr, step.Run[0], step.Run[1:])
		cancel()
	} else {
		err = r.runTTY(step.Run[0], step.Run[1:])
	}
	if err != nil {
		msg := report.SanitizeSummary(firstErrLine(stderr, err), 200)
		return report.StageResult{
			Stage:      step.Name,
			Outcome:    report.OutcomeFailed,
			Summary:    msg,
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	}
	return report.StageResult{
		Stage:      step.Name,
		Outcome:    report.OutcomeOK,
		Summary:    "completed",
		DurationMS: r.env.Now().Sub(start).Milliseconds(),
	}
}

func computeOverallStatus(stages []report.StageResult, cfg config.Config) string {
	requiredSteps := map[string]bool{}
	for _, s := range cfg.Steps {
		if s.Required {
			requiredSteps[s.Name] = true
		}
	}
	hasBlocked := false
	hasFailed := false
	for _, s := range stages {
		if s.Stage == "post-checks" || s.Stage == "services" {
			continue
		}
		isCore := false
		switch s.Stage {
		case "preflight", "dot-pull", "packages", "arcus", "aur":
			isCore = true
		default:
			isCore = requiredSteps[s.Stage]
		}
		switch s.Outcome {
		case report.OutcomeFailed:
			if isCore {
				hasFailed = true
			}
		case report.OutcomeBlocked:
			if s.Stage == "preflight" || s.Stage == "dot-pull" || s.Stage == "packages" {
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

// checkpoint saves the report of a run in progress. A failure is logged once,
// because the later stages usually hit it too, and never stops the run.
func (r *runner) checkpoint(rep report.RunReport) {
	err := report.WriteRunState(r.tendStateDir(), rep)
	if err != nil && !r.checkpointFailed {
		r.checkpointFailed = true
		r.logf("tend: could not save run progress: %v", err)
	}
}

// finishRun saves and prints the final report. A failed save is reported next to
// the result and changes neither the status nor the exit code, so no caller
// repeats an update that went through.
func (r *runner) finishRun(opts runOpts, rep report.RunReport, persist bool) int {
	now := r.env.Now().UTC()
	if rep.FinishedAt == nil {
		rep.FinishedAt = &now
	}
	if persist {
		if err := report.WriteRunState(r.tendStateDir(), rep); err != nil {
			rep.RunStateError = report.SanitizeSummary(err.Error(), 500)
		}
	}

	if opts.jsonOut {
		_ = r.writeJSON(rep)
	} else {
		r.printHumanSummary(rep)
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
			"status":         "blocked",
			"error":          err.Error(),
		})
	} else {
		fmt.Fprintf(r.stderr, "tend: %v\n", err)
	}
	return exitFail
}

func (r *runner) probeSudo(ctx context.Context, tendBin string, binErr error) error {
	if tendBin == "" {
		return fmt.Errorf("passwordless sudo probe failed: %w", errNoAllowedBin(binErr))
	}
	stdout, stderr, err := r.runCaptured(ctx, nil, "sudo", []string{"-k", "-n", tendBin, "exec-system", "-proto", "1", "-op", "probe"})
	if err != nil {
		msg := report.SanitizeSummary(firstErrLine(stderr, err), 200)
		return fmt.Errorf("passwordless sudo probe failed for %s: %s", tendBin, msg)
	}
	if strings.TrimSpace(stdout) != "ok" {
		return fmt.Errorf("unexpected sudo probe response from %s: %q", tendBin, strings.TrimSpace(stdout))
	}
	return nil
}

func (r *runner) probeAURSudo(ctx context.Context, tendBin string, binErr error) error {
	if tendBin == "" {
		return fmt.Errorf("AUR sudo probe failed: %w", errNoAllowedBin(binErr))
	}
	for _, op := range []string{"pacman-deps", "pacman-install-aur"} {
		stdout, stderr, err := r.runCaptured(ctx, nil, "sudo", []string{"-k", "-n", tendBin, "exec-system", "-proto", "1", "-op", op, "--", ".probe"})
		if err != nil {
			msg := report.SanitizeSummary(firstErrLine(stderr, err), 200)
			return fmt.Errorf("AUR sudoers probe failed for %s (%s): %s", tendBin, op, msg)
		}
		if strings.TrimSpace(stdout) != "ok" {
			return fmt.Errorf("unexpected AUR probe response from %s (%s): %q", tendBin, op, strings.TrimSpace(stdout))
		}
	}
	return nil
}

func (r *runner) withOptionalArcusLock(arcusEnabled bool, fn func() error) error {
	if !arcusEnabled {
		return fn()
	}
	arcusLk, err := flock.AcquireBlocking(r.arcusLockPath())
	if err != nil {
		return fmt.Errorf("acquire arcus lock: %w", err)
	}
	defer func() {
		_ = arcusLk.Close()
		runtime.KeepAlive(arcusLk)
	}()
	return fn()
}

var (
	errRunning   = errors.New("already running (lock held)")
	errGoingDown = errors.New("the machine is about to go down")
)

func (r *runner) acquireTendLock() (*flock.Lock, error) {
	lk, err := flock.AcquireRetry(filepath.Join(r.tendStateDir(), "tend.lock"), 150*time.Millisecond)
	if errors.Is(err, flock.ErrBusy) {
		return nil, errRunning
	}
	// `tend reboot` lets go of the lock a few seconds before the machine goes down.
	if err == nil && osbackend.ShutdownSoon(r.systemPath("run/systemd/shutdown/scheduled"), time.Now()) {
		_ = lk.Close()
		return nil, errGoingDown
	}
	return lk, err
}

func (r *runner) systemPath(path string) string { return filepath.Join("/", r.env.Root, path) }

func (r *runner) runDotPullStage(ctx context.Context, opts runOpts, cfg config.Config, repo *dotgit.Repo) report.StageResult {
	start := r.env.Now()
	r.logf("==> [dot-pull]")
	if opts.nonInteractive && opts.dotRev == "" {
		return report.StageResult{
			Stage:      "dot-pull",
			Outcome:    report.OutcomeBlocked,
			Summary:    "--dot-rev is required in non-interactive mode when dotfiles is enabled",
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	}

	var head string
	err := r.withOptionalArcusLock(cfg.Arcus, func() error {
		var perr error
		if opts.nonInteractive {
			head, perr = repo.PullPinned(ctx, opts.dotRev)
		} else {
			head, perr = repo.PullInteractive(ctx)
		}
		return perr
	})
	if err != nil {
		outcome := report.OutcomeFailed
		if errors.Is(err, dotgit.ErrDotBlocked) {
			outcome = report.OutcomeBlocked
		}
		return report.StageResult{
			Stage:      "dot-pull",
			Outcome:    outcome,
			Summary:    report.SanitizeSummary(err.Error(), 240),
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	}
	return report.StageResult{
		Stage:      "dot-pull",
		Outcome:    report.OutcomeOK,
		Summary:    "synced to " + shortSHA(head),
		DurationMS: r.env.Now().Sub(start).Milliseconds(),
	}
}

func (r *runner) runPackagesStage(ctx context.Context, opts runOpts, backend string, proxmox bool, tendBin string, binErr error) report.StageResult {
	start := r.env.Now()
	if proxmox {
		return report.StageResult{
			Stage:      "packages",
			Outcome:    report.OutcomeBlocked,
			Summary:    "refusing automated package upgrade on Proxmox VE host (use pveupgrade / apt full-upgrade manually)",
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	}
	r.logf("==> [packages] (%s)", backend)

	switch backend {
	case osbackend.BackendPacman:
		if !opts.nonInteractive {
			if err := r.upgradePacman(ctx); err != nil {
				return report.StageResult{
					Stage:      "packages",
					Outcome:    report.OutcomeFailed,
					Summary:    "pacman -Syu failed: " + err.Error(),
					DurationMS: r.env.Now().Sub(start).Milliseconds(),
				}
			}
			return report.StageResult{
				Stage:      "packages",
				Outcome:    report.OutcomeOK,
				Summary:    "pacman -Syu complete",
				DurationMS: r.env.Now().Sub(start).Milliseconds(),
			}
		}
		if tendBin == "" {
			return report.StageResult{
				Stage:      "packages",
				Outcome:    report.OutcomeBlocked,
				Summary:    errNoAllowedBin(binErr).Error(),
				DurationMS: r.env.Now().Sub(start).Milliseconds(),
			}
		}
		_, stderr, err := r.runCapturedUncancellable(r.stderr, "sudo", []string{"-n", tendBin, "exec-system", "-proto", "1", "-op", "pacman-upgrade"})
		if err != nil {
			outcome := report.OutcomeFailed
			if isSudoError(stderr) {
				outcome = report.OutcomeBlocked
			}
			return report.StageResult{
				Stage:      "packages",
				Outcome:    outcome,
				Summary:    report.SanitizeSummary(firstErrLine(stderr, err), 240),
				DurationMS: r.env.Now().Sub(start).Milliseconds(),
			}
		}
		return report.StageResult{
			Stage:      "packages",
			Outcome:    report.OutcomeOK,
			Summary:    "pacman -Syu complete",
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}

	case osbackend.BackendApt:
		if !opts.nonInteractive {
			if err := r.runTTY("sudo", []string{"apt-get", "update", "--error-on=any"}); err != nil {
				return report.StageResult{
					Stage:      "packages",
					Outcome:    report.OutcomeFailed,
					Summary:    "apt-get update failed: " + err.Error(),
					DurationMS: r.env.Now().Sub(start).Milliseconds(),
				}
			}
			// Starting the update was the yes. This never removes a package, whatever
			// apt's configuration says, and it stops where it would have to change a
			// held one.
			if err := r.runTTY("sudo", []string{"apt-get", "upgrade", "--with-new-pkgs", "--no-auto-remove", "-y"}); err != nil {
				return report.StageResult{
					Stage:      "packages",
					Outcome:    report.OutcomeFailed,
					Summary:    "apt-get upgrade failed: " + err.Error(),
					DurationMS: r.env.Now().Sub(start).Milliseconds(),
				}
			}
			return report.StageResult{
				Stage:      "packages",
				Outcome:    report.OutcomeOK,
				Summary:    "apt-get upgrade complete",
				DurationMS: r.env.Now().Sub(start).Milliseconds(),
			}
		}
		if tendBin == "" {
			return report.StageResult{
				Stage:      "packages",
				Outcome:    report.OutcomeBlocked,
				Summary:    errNoAllowedBin(binErr).Error(),
				DurationMS: r.env.Now().Sub(start).Milliseconds(),
			}
		}
		_, stderr, err := r.runCapturedUncancellable(r.stderr, "sudo", []string{"-n", tendBin, "exec-system", "-proto", "1", "-op", "apt-upgrade"})
		if err != nil {
			outcome := report.OutcomeFailed
			if isSudoError(stderr) {
				outcome = report.OutcomeBlocked
			}
			return report.StageResult{
				Stage:      "packages",
				Outcome:    outcome,
				Summary:    report.SanitizeSummary(aptErrLine(stderr, err), 240),
				DurationMS: r.env.Now().Sub(start).Milliseconds(),
			}
		}
		return report.StageResult{
			Stage:      "packages",
			Outcome:    report.OutcomeOK,
			Summary:    "apt-get upgrade complete",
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

type arcusPreviewOut struct {
	PlanHash            string   `json:"plan_hash"`
	RequiresInteractive bool     `json:"requires_interactive"`
	InteractiveReasons  []string `json:"interactive_reasons"`
	Steps               []struct {
		StageName   string `json:"stage_name"`
		Description string `json:"description"`
	} `json:"steps"`
}

func (r *runner) runArcusStage(ctx context.Context, opts runOpts, repo *dotgit.Repo, packagesRan, partialUpgradeBlocked bool) report.StageResult {
	start := r.env.Now()
	if _, err := exec.LookPath("arcus"); err != nil {
		return report.StageResult{Stage: "arcus", Outcome: report.OutcomeSkipped, Summary: "arcus not installed"}
	}
	r.logf("==> [arcus]")

	if !opts.nonInteractive {
		if partialUpgradeBlocked {
			_ = r.runTTY("arcus", []string{"plan"})
			return report.StageResult{
				Stage:      "arcus",
				Outcome:    report.OutcomeBlocked,
				Summary:    "pending official repo updates (pacman -Qu); ran check-only arcus plan to prevent partial upgrade",
				DurationMS: r.env.Now().Sub(start).Milliseconds(),
			}
		}
		// Interactive-only: check whether arcus itself has a newer release before apply.
		cCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		out, _, _ := r.runCaptured(cCtx, nil, "arcus", []string{"update", "-n"})
		cancel()
		if strings.Contains(out, "Update ") {
			r.logf("==> [arcus] newer arcus release available; running arcus update")
			_ = r.runTTY("arcus", []string{"update", "-y"})
		}

		if err := r.runTTY("arcus", r.arcusApplyArgs(ctx)); err != nil {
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

	stdout, stderr, err := r.runCaptured(ctx, nil, "arcus", []string{"apply", "-n", "--json"})
	if err != nil {
		return report.StageResult{
			Stage:      "arcus",
			Outcome:    report.OutcomeFailed,
			Summary:    report.SanitizeSummary("arcus preview failed: "+firstErrLine(stderr, err), 240),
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
	if opts.applySafeArcus {
		if !packagesRan || partialUpgradeBlocked {
			return report.StageResult{
				Stage:      "arcus",
				Outcome:    report.OutcomeNeedsReview,
				Summary:    fmt.Sprintf("%d pending arcus step(s) (official packages did not run)", len(prev.Steps)),
				DurationMS: r.env.Now().Sub(start).Milliseconds(),
			}
		}
		if prev.RequiresInteractive {
			return report.StageResult{
				Stage:      "arcus",
				Outcome:    report.OutcomeNeedsReview,
				Summary:    report.SanitizeSummary("requires interactive arcus apply: "+strings.Join(prev.InteractiveReasons, "; "), 240),
				DurationMS: r.env.Now().Sub(start).Milliseconds(),
			}
		}
		dotHead := opts.dotRev
		if repo != nil {
			if h, herr := repo.Head(ctx); herr == nil && validCommitRe.MatchString(h) {
				dotHead = h
			}
		}
		if !validCommitRe.MatchString(dotHead) {
			return report.StageResult{
				Stage:      "arcus",
				Outcome:    report.OutcomeNeedsReview,
				Summary:    fmt.Sprintf("%d pending arcus step(s) (no pinned dotfiles commit for safe apply)", len(prev.Steps)),
				DurationMS: r.env.Now().Sub(start).Milliseconds(),
			}
		}
		_, applyErrOut, applyErr := r.runCapturedUncancellable(r.stderr, "arcus", []string{"apply", "--non-interactive", "--safe-dot-rev", dotHead})
		if applyErr != nil {
			msg := firstErrLine(applyErrOut, applyErr)
			low := strings.ToLower(applyErrOut + " " + applyErr.Error())
			if strings.Contains(low, "needs review") || strings.Contains(low, "interactive terminal") ||
				strings.Contains(low, "missing build dependencies") || strings.Contains(low, "uncommitted changes") ||
				strings.Contains(low, "commit mismatch") || strings.Contains(low, "flag provided but not defined") {
				return report.StageResult{
					Stage:      "arcus",
					Outcome:    report.OutcomeNeedsReview,
					Summary:    report.SanitizeSummary(msg, 240),
					DurationMS: r.env.Now().Sub(start).Milliseconds(),
				}
			}
			return report.StageResult{
				Stage:      "arcus",
				Outcome:    report.OutcomeFailed,
				Summary:    report.SanitizeSummary("arcus safe apply failed: "+msg, 240),
				DurationMS: r.env.Now().Sub(start).Milliseconds(),
			}
		}
		return report.StageResult{
			Stage:      "arcus",
			Outcome:    report.OutcomeOK,
			Summary:    fmt.Sprintf("applied %d safe arcus step(s)", len(prev.Steps)),
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	}
	if opts.planHash == "" || !packagesRan {
		msg := fmt.Sprintf("%d pending arcus step(s)", len(prev.Steps))
		if len(prev.InteractiveReasons) > 0 {
			msg += " (interactive: " + strings.Join(prev.InteractiveReasons, "; ") + ")"
		}
		return report.StageResult{
			Stage:      "arcus",
			Outcome:    report.OutcomeNeedsReview,
			Summary:    report.SanitizeSummary(msg, 240),
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	}
	if prev.RequiresInteractive {
		return report.StageResult{
			Stage:      "arcus",
			Outcome:    report.OutcomeNeedsReview,
			Summary:    report.SanitizeSummary("requires interactive arcus apply: "+strings.Join(prev.InteractiveReasons, "; "), 240),
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	}
	if prev.PlanHash != opts.planHash {
		return report.StageResult{
			Stage:      "arcus",
			Outcome:    report.OutcomeNeedsReview,
			Summary:    "arcus plan changed since preview (re-preview before applying)",
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	}

	_, applyErrOut, applyErr := r.runCapturedUncancellable(r.stderr, "arcus", []string{"apply", "--non-interactive", "--plan-hash", opts.planHash})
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
			Summary:    report.SanitizeSummary(firstErrLine(applyErrOut, applyErr), 240),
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
		PkgBase         string        `json:"pkgbase"`
		Names           []string      `json:"names"`
		OldVersion      string        `json:"old_version"`
		NewVersion      string        `json:"new_version"`
		Commit          string        `json:"commit"`
		Maintainer      string        `json:"maintainer"`
		Flags           []report.Flag `json:"flags"`
		Notes           []string      `json:"notes"`
		CleanBump       bool          `json:"clean_bump"`
		CleanBumpReason string        `json:"clean_bump_reason"`
	} `json:"needs_approval"`
	UpToDate []string `json:"up_to_date"`
	Failed   []struct {
		PkgBase string `json:"pkgbase"`
		Error   string `json:"error"`
	} `json:"failed"`
}

func (r *runner) runAURStage(ctx context.Context, opts runOpts, cfg config.Config, backend string, partialUpgradeBlocked bool, tendBin string, binErr error, rep *report.RunReport) (report.StageResult, bool) {
	start := r.env.Now()
	if backend != osbackend.BackendPacman {
		return report.StageResult{Stage: "aur", Outcome: report.OutcomeSkipped, Summary: "non-Arch host"}, false
	}
	if partialUpgradeBlocked {
		return report.StageResult{
			Stage:      "aur",
			Outcome:    report.OutcomeBlocked,
			Summary:    "pending official repo updates (pacman -Qu); skipping AUR upgrade to prevent partial upgrade",
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}, false
	}

	switch cfg.AUR {
	case "yay", "paru":
		if _, err := exec.LookPath(cfg.AUR); err != nil {
			return report.StageResult{Stage: "aur", Outcome: report.OutcomeSkipped, Summary: cfg.AUR + " not installed"}, false
		}
		if opts.nonInteractive {
			return report.StageResult{
				Stage:      "aur",
				Outcome:    report.OutcomeSkipped,
				Summary:    fmt.Sprintf("interactive AUR helper %s skipped in non-interactive mode", cfg.AUR),
				DurationMS: r.env.Now().Sub(start).Milliseconds(),
			}, false
		}
		r.logf("==> [aur] (%s)", cfg.AUR)
		if err := r.runTTY(cfg.AUR, []string{"-Sua"}); err != nil {
			return report.StageResult{
				Stage:      "aur",
				Outcome:    report.OutcomeFailed,
				Summary:    cfg.AUR + " -Sua failed: " + err.Error(),
				DurationMS: r.env.Now().Sub(start).Milliseconds(),
			}, false
		}
		return report.StageResult{
			Stage:      "aur",
			Outcome:    report.OutcomeOK,
			Summary:    cfg.AUR + " -Sua complete",
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}, false

	case "aurlock":
		return r.runAurlockStage(ctx, opts, tendBin, binErr, rep, start)

	default:
		return report.StageResult{Stage: "aur", Outcome: report.OutcomeSkipped, Summary: "AUR disabled"}, false
	}
}

func (r *runner) runAurlockStage(ctx context.Context, opts runOpts, tendBin string, binErr error, rep *report.RunReport, start time.Time) (report.StageResult, bool) {
	if _, err := exec.LookPath("aurlock"); err != nil {
		return report.StageResult{Stage: "aur", Outcome: report.OutcomeSkipped, Summary: "aurlock not installed"}, false
	}
	r.logf("==> [aur] (aurlock)")
	if !opts.nonInteractive {
		if err := r.runTTY("aurlock", []string{"upgrade"}); err != nil {
			return report.StageResult{
				Stage:      "aur",
				Outcome:    report.OutcomeFailed,
				Summary:    "aurlock upgrade failed: " + err.Error(),
				DurationMS: r.env.Now().Sub(start).Milliseconds(),
			}, false
		}
		return report.StageResult{
			Stage:      "aur",
			Outcome:    report.OutcomeOK,
			Summary:    "aurlock upgrade complete",
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}, false
	}

	if err := r.probeAURSudo(ctx, tendBin, binErr); err != nil {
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
			Stage:      "aur",
			Outcome:    report.OutcomeBlocked,
			Summary:    report.SanitizeSummary("AUR sudoers not enabled on this host ("+err.Error()+"); install AUR updates over SSH", 240),
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}, false
	}

	cmdArgs := []string{"upgrade", "--json", "--non-interactive", "--tend-bin", tendBin}
	if opts.approveClean {
		cmdArgs = append(cmdArgs, "--approve-clean")
	}
	stdout, stderr, runErr := r.runCapturedUncancellable(r.stderr, "aurlock", cmdArgs)
	var uRep aurlockUpgradeOut
	decErr := json.Unmarshal([]byte(stdout), &uRep)
	if decErr != nil {
		low := strings.ToLower(stderr)
		if strings.Contains(low, "flag provided but not defined") || strings.Contains(low, "unknown command") || strings.Contains(low, "takes no arguments") {
			return report.StageResult{
				Stage:      "aur",
				Outcome:    report.OutcomeBlocked,
				Summary:    "aurlock is too old for --json/--tend-bin; upgrade aurlock interactively first",
				DurationMS: r.env.Now().Sub(start).Milliseconds(),
			}, false
		}
		if runErr != nil {
			return report.StageResult{
				Stage:      "aur",
				Outcome:    report.OutcomeFailed,
				Summary:    report.SanitizeSummary(firstErrLine(stderr, runErr), 240),
				DurationMS: r.env.Now().Sub(start).Milliseconds(),
			}, false
		}
		return report.StageResult{
			Stage:      "aur",
			Outcome:    report.OutcomeFailed,
			Summary:    "parse aurlock upgrade json: " + decErr.Error(),
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}, false
	}

	for _, na := range uRep.NeedsApproval {
		rep.NeedsApproval = append(rep.NeedsApproval, report.AURPending{
			PkgBase:         na.PkgBase,
			Names:           na.Names,
			InstalledVer:    na.OldVersion,
			AURVer:          na.NewVersion,
			AURCommit:       na.Commit,
			Approved:        false,
			Maintainer:      na.Maintainer,
			Flags:           na.Flags,
			Notes:           na.Notes,
			CleanBump:       na.CleanBump,
			CleanBumpReason: na.CleanBumpReason,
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
			Stage:      "aur",
			Outcome:    outcome,
			Summary:    report.SanitizeSummary(fmt.Sprintf("upgraded=%d auto_approved=%d pending=%d failed=%d (%s)", len(uRep.Upgraded), len(uRep.AutoApproved), len(uRep.NeedsApproval), len(uRep.Failed), strings.Join(msgs, "; ")), 280),
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}, didAuto
	}
	if len(uRep.NeedsApproval) > 0 {
		return report.StageResult{
			Stage:      "aur",
			Outcome:    report.OutcomeNeedsApproval,
			Summary:    fmt.Sprintf("upgraded=%d auto_approved=%d pending_approval=%d", len(uRep.Upgraded), len(uRep.AutoApproved), len(uRep.NeedsApproval)),
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}, didAuto
	}
	if len(uRep.Upgraded) > 0 || len(uRep.AutoApproved) > 0 {
		return report.StageResult{
			Stage:      "aur",
			Outcome:    report.OutcomeOK,
			Summary:    fmt.Sprintf("upgraded=%d auto_approved=%d", len(uRep.Upgraded), len(uRep.AutoApproved)),
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}, didAuto
	}
	return report.StageResult{
		Stage:      "aur",
		Outcome:    report.OutcomeUpToDate,
		Summary:    fmt.Sprintf("%d AUR package(s) up to date", len(uRep.UpToDate)),
		DurationMS: r.env.Now().Sub(start).Milliseconds(),
	}, didAuto
}

func (r *runner) runDotPushStage(ctx context.Context, cfg config.Config, repo *dotgit.Repo, autoApproved bool, rep *report.RunReport) report.StageResult {
	start := r.env.Now()
	r.logf("==> [dot-push]")
	var res dotgit.PushResult
	err := r.withOptionalArcusLock(cfg.Arcus, func() error {
		res = repo.PushApprovals(ctx, autoApproved)
		return nil
	})
	if err != nil {
		rep.Approvals = report.ApprovalSync{Status: "push_failed", Message: err.Error()}
		return report.StageResult{
			Stage:      "dot-push",
			Outcome:    report.OutcomeFailed,
			Summary:    rep.Approvals.Message,
			DurationMS: r.env.Now().Sub(start).Milliseconds(),
		}
	}

	rep.Approvals = report.ApprovalSync{Status: res.Status, Message: res.Message, PushedSHA: res.PushedSHA}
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

func (r *runner) runPostChecksStage(ctx context.Context, cfg config.Config, backend, dualWarn string, rep *report.RunReport) {
	start := r.env.Now()
	r.logf("==> [post-checks]")
	adv := osbackend.CheckAdvisories(ctx, backend, osbackend.AdvisoryOpts{
		IncludeOSChecks: cfg.Checks,
		ConfigDriftRoot: r.env.ConfigDriftRoot,
		IncludeArcus:    cfg.Arcus,
		ArcusEnabled:    cfg.Arcus,
		AURHelper:       cfg.AUR,
		Services:        cfg.Services,
		DualBinaryWarn:  dualWarn,
		StateDir:        r.tendStateDir(),
	})
	rep.Advisories = adv

	var notes []string
	if adv.DualBinaryWarning != "" {
		notes = append(notes, adv.DualBinaryWarning)
	}
	if adv.DoctorIssues > 0 {
		notes = append(notes, fmt.Sprintf("arcus doctor: %d issue(s)", adv.DoctorIssues))
	}
	if adv.ArcusUpdateAvail != "" {
		notes = append(notes, adv.ArcusUpdateAvail)
	}
	if len(adv.PacnewFiles) > 0 || adv.PacnewPartial {
		label := fmt.Sprintf("config files to review: %d", len(adv.PacnewFiles))
		if adv.PacnewPartial {
			label += " (incomplete list)"
		}
		notes = append(notes, label)
	}
	if len(adv.RebuildPackages) > 0 {
		label := fmt.Sprintf("checkrebuild findings: %d", len(adv.RebuildPackages))
		if adv.RebuildStale {
			label += " (stale)"
		}
		notes = append(notes, label)
	}
	if adv.RebuildSkipped != "" {
		notes = append(notes, "rebuild check "+adv.RebuildSkipped)
	}
	if adv.RebuildError != "" {
		notes = append(notes, "rebuild check error: "+adv.RebuildError)
	}
	if adv.RebootRequired {
		notes = append(notes, "reboot required")
	}
	for _, svc := range adv.ServicesPending {
		if svc.HaveVersion != "" || svc.WantVersion != "" {
			notes = append(notes, fmt.Sprintf("%s restart pending (%s -> %s)", svc.Name, svc.HaveVersion, svc.WantVersion))
		} else if svc.Reason != "" {
			notes = append(notes, fmt.Sprintf("%s: %s", svc.Name, svc.Reason))
		} else {
			notes = append(notes, svc.Name+" restart pending")
		}
	}
	outcome := report.OutcomeOK
	summary := "clean"
	if len(notes) > 0 {
		if len(adv.ServicesPending) > 0 || adv.RebootRequired {
			outcome = report.OutcomeNeedsRestart
		} else {
			outcome = report.OutcomeNeedsReview
		}
		summary = report.SanitizeSummary(strings.Join(notes, "; "), 280)
	}
	rep.Stages = append(rep.Stages, report.StageResult{
		Stage:      "post-checks",
		Outcome:    outcome,
		Summary:    summary,
		DurationMS: r.env.Now().Sub(start).Milliseconds(),
	})
}

func (r *runner) insideUnit(unit string) bool {
	if r.env.InsideUnitCgroup != nil {
		return r.env.InsideUnitCgroup(unit)
	}
	return osbackend.InsideUnitCgroup(unit)
}

func (r *runner) runServicesPromptStage(cfg config.Config, rep *report.RunReport, reader *bufio.Reader) report.StageResult {
	start := r.env.Now()
	var restarted, deferred, skipped, failed []string
	var stillPending []report.ServicePending

	for _, pend := range rep.Advisories.ServicesPending {
		svc, ok := cfg.ServiceByName(pend.Name)
		if !ok {
			stillPending = append(stillPending, pend)
			continue
		}
		desc := pend.Reason
		if pend.HaveVersion != "" || pend.WantVersion != "" {
			desc = fmt.Sprintf("%s -> %s", pend.HaveVersion, pend.WantVersion)
		}
		if r.insideUnit(svc.Unit) {
			fmt.Fprintf(r.stdout, "\n%s (%s) restart pending (%s), but running inside %s.\nRun 'tend restart %s' from outside %s to apply it.\n",
				svc.Name, svc.Unit, desc, svc.Unit, svc.Name, svc.Unit)
			deferred = append(deferred, svc.Name)
			stillPending = append(stillPending, pend)
			continue
		}
		fmt.Fprintf(r.stdout, "\n%s (%s) restart pending (%s). Restart now? [y/N] ", svc.Name, svc.Unit, desc)
		line, _ := reader.ReadString('\n')
		ans := strings.ToLower(strings.TrimSpace(line))
		if ans != "y" && ans != "yes" {
			skipped = append(skipped, svc.Name)
			stillPending = append(stillPending, pend)
			continue
		}
		if err := r.runTTY(svc.Restart[0], svc.Restart[1:]); err != nil {
			fmt.Fprintf(r.stderr, "tend: restart %s failed: %v\n", svc.Name, err)
			failed = append(failed, svc.Name)
			stillPending = append(stillPending, pend)
			continue
		}
		restarted = append(restarted, svc.Name)
	}

	rep.Advisories.ServicesPending = stillPending
	var parts []string
	if len(restarted) > 0 {
		parts = append(parts, "restarted: "+strings.Join(restarted, ", "))
	}
	if len(deferred) > 0 {
		parts = append(parts, "deferred (inside cgroup): "+strings.Join(deferred, ", "))
	}
	if len(skipped) > 0 {
		parts = append(parts, "declined: "+strings.Join(skipped, ", "))
	}
	if len(failed) > 0 {
		parts = append(parts, "failed: "+strings.Join(failed, ", "))
	}
	outcome := report.OutcomeOK
	switch {
	case len(failed) > 0:
		outcome = report.OutcomeFailed
	case len(deferred) > 0:
		outcome = report.OutcomeNeedsRestart
	case len(restarted) == 0 && len(skipped) > 0:
		outcome = report.OutcomeSkipped
	}
	return report.StageResult{
		Stage:      "services",
		Outcome:    outcome,
		Summary:    strings.Join(parts, "; "),
		DurationMS: r.env.Now().Sub(start).Milliseconds(),
	}
}

func (r *runner) printHumanSummary(rep report.RunReport) {
	fmt.Fprintf(r.stdout, "\n=== tend summary (%s, %s) ===\n", rep.Status, rep.OSBackend)
	for _, s := range rep.Stages {
		if s.Summary != "" {
			fmt.Fprintf(r.stdout, "  %-14s %-14s %s\n", s.Stage, s.Outcome, s.Summary)
		} else {
			fmt.Fprintf(r.stdout, "  %-14s %s\n", s.Stage, s.Outcome)
		}
	}
	if rep.Advisories.DualBinaryWarning != "" {
		fmt.Fprintf(r.stdout, "\nWarning: %s\n", rep.Advisories.DualBinaryWarning)
	}
	if rep.RunStateError != "" {
		fmt.Fprintf(r.stdout, "\nWarning: this run's report was not saved: %s\n", rep.RunStateError)
	}
	if len(rep.NeedsApproval) > 0 {
		fmt.Fprintf(r.stdout, "\nAUR packages awaiting review:\n")
		for _, p := range rep.NeedsApproval {
			fmt.Fprintf(r.stdout, "  %s %s -> %s (%s)\n", p.PkgBase, p.InstalledVer, p.AURVer, shortSHA(p.AURCommit))
		}
	}
	if rep.Advisories.RebootRequired {
		fmt.Fprintf(r.stdout, "\nReboot required: %s\n", rep.Advisories.RebootReason)
	}
	for _, svc := range rep.Advisories.ServicesPending {
		if svc.HaveVersion != "" || svc.WantVersion != "" {
			fmt.Fprintf(r.stdout, "\nService restart pending: %s (%s -> %s)\n", svc.Name, svc.HaveVersion, svc.WantVersion)
		} else {
			fmt.Fprintf(r.stdout, "\nService restart pending: %s (%s)\n", svc.Name, svc.Reason)
		}
	}
	r.printFileAdvisories(rep.Advisories)
}

// --- Standalone subcommands ---

type aurlockOutdatedOut struct {
	SchemaVersion int                 `json:"schema_version"`
	Packages      []report.AURPending `json:"packages"`
}

func (r *runner) checkCmd(ctx context.Context, args []string) int {
	fs := newCommandFlags("check")
	var probeSudo, jsonOut, rescan bool
	var runID string
	fs.BoolVar(&probeSudo, "probe-sudo", false, "Check whether passwordless sudo probes succeed")
	fs.StringVar(&runID, "run-id", "", "Show the saved run report with this ID")
	fs.BoolVar(&jsonOut, "json", false, "Write the result as JSON")
	fs.BoolVar(&rescan, "rescan", false, "Bypass the rebuild check cache")
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		return r.commandHelp(fs, "")
	} else if err != nil {
		return r.emitRunError(jsonOut, fmt.Errorf("check: %w", err))
	}
	if fs.NArg() > 0 {
		return r.emitRunError(jsonOut, errors.New("check takes no positional arguments"))
	}
	if runID != "" && !report.ValidRunID(runID) {
		return r.emitRunError(jsonOut, fmt.Errorf("invalid --run-id %q", runID))
	}

	cfg, cfgErr := r.loadConfig()
	if cfgErr != nil {
		cfg = config.Default()
	}

	// Continue with read-only checks when there is no absolute state directory.
	_ = r.resolveStateHome()
	stateDir := r.tendStateDir()
	var tendLockPath string
	if stateDir != "" {
		tendLockPath = filepath.Join(stateDir, "tend.lock")
	}

	backend, proxmox := osbackend.Detect()
	tendBin, _, dualWarn, binErr := r.resolveTendBin()

	rep := report.CheckReport{
		SchemaVersion: report.SchemaVersion,
		TendVersion:   r.env.Version,
		TendBin:       tendBin,
		Features:      cfg.Features(),
		OSBackend:     backend,
		Proxmox:       proxmox,
		LockHeld:      tendLockPath != "" && flock.IsHeld(tendLockPath),
	}
	if cfgErr != nil {
		rep.ConfigError = cfgErr.Error()
		rep.Features = report.Features{}
	}
	// It has its own file. A mistake there counts too, so that somebody asks for a restart and reads about it.
	reboot, err := r.loadReboot()
	rep.Features.Reboot = reboot.Enabled || err != nil
	// Bound overall check runtime under Backplane's 60s SSH read timeout so
	// a single wedged check degrades to its field error rather than failing
	// the entire JSON report.
	checkCtx, checkCancel := context.WithTimeout(ctx, 50*time.Second)
	defer checkCancel()

	var (
		wg          sync.WaitGroup
		sudoReady   *bool
		pkgs        []report.PackageUpdate
		pkgsErr     string
		aurOutdated []report.AURPending
		aurErr      string
		advisories  report.Advisories
		dotStatus   *report.DotStatus
	)

	if probeSudo {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pCtx, cancel := context.WithTimeout(checkCtx, 10*time.Second)
			defer cancel()
			ok := r.probeSudo(pCtx, tendBin, binErr) == nil
			sudoReady = &ok
		}()
	}

	if cfgErr == nil {
		if cfg.Packages {
			wg.Add(1)
			go func() {
				defer wg.Done()
				pCtx, cancel := context.WithTimeout(checkCtx, 30*time.Second)
				defer cancel()
				res, err := osbackend.CheckPackages(pCtx, backend, stateDir)
				if err != nil {
					pkgsErr = report.SanitizeSummary(err.Error(), 240)
					return
				}
				pkgs = res
			}()
		}

		if backend == osbackend.BackendPacman && cfg.AUR == "aurlock" {
			if _, err := exec.LookPath("aurlock"); err == nil {
				if rep.LockHeld {
					aurErr = "skipped while tend.lock is held"
				} else {
					wg.Add(1)
					go func() {
						defer wg.Done()
						aCtx, cancel := context.WithTimeout(checkCtx, 30*time.Second)
						defer cancel()
						stdout, stderr, err := r.runCaptured(aCtx, nil, "aurlock", []string{"outdated", "--json"})
						if err != nil {
							aurErr = report.SanitizeSummary(firstErrLine(stderr, err), 240)
							return
						}
						var out aurlockOutdatedOut
						if jerr := json.Unmarshal([]byte(stdout), &out); jerr != nil {
							aurErr = "parse aurlock outdated json: " + jerr.Error()
							return
						}
						aurOutdated = out.Packages
					}()
				}
			}
		}

		for _, s := range cfg.Steps {
			if _, err := exec.LookPath(s.Run[0]); err == nil {
				rep.Steps = append(rep.Steps, s.Name)
			}
		}

		// Read-only OS + configured service advisories (never duplicate arcus status / dot fetch).
		initialLockHeld := rep.LockHeld
		wg.Add(1)
		go func() {
			defer wg.Done()
			advCtx, cancel := context.WithTimeout(checkCtx, 45*time.Second)
			defer cancel()
			advisories = osbackend.CheckAdvisories(advCtx, backend, osbackend.AdvisoryOpts{
				IncludeOSChecks: cfg.Checks,
				ConfigDriftRoot: r.env.ConfigDriftRoot,
				IncludeArcus:    false,
				ArcusEnabled:    cfg.Arcus,
				AURHelper:       cfg.AUR,
				Services:        cfg.Services,
				DualBinaryWarn:  dualWarn,
				StateDir:        stateDir,
				SkipLiveRebuild: initialLockHeld,
				SkipLiveRebuildFn: func() bool {
					return initialLockHeld || (tendLockPath != "" && flock.IsHeld(tendLockPath))
				},
				ForceRescan: rescan,
			})
		}()

		if cfg.Dotfiles != "" {
			wg.Add(1)
			go func() {
				defer wg.Done()
				dCtx, cancel := context.WithTimeout(checkCtx, 10*time.Second)
				defer cancel()
				ins := dotgit.Inspect(dCtx, cfg.Dotfiles, r.homeDir(), r.configHome, cfg.AUR == "aurlock", true)
				dotStatus = &report.DotStatus{
					Tracked:    ins.Tracked,
					Branch:     ins.Branch,
					Commit:     ins.Commit,
					Dirty:      ins.Dirty,
					DirtyFiles: ins.DirtyFiles,
					Blocked:    ins.Blocked,
				}
			}()
		}
	}

	wg.Wait()

	rep.SudoReady = sudoReady
	if cfgErr == nil {
		rep.PackagesPending = pkgs
		rep.PackagesCount = len(pkgs)
		for _, p := range pkgs {
			if p.Major {
				rep.PackagesMajor++
			}
		}
		rep.PackagesError = pkgsErr
		rep.AUROutdated = aurOutdated
		rep.AURError = aurErr
		rep.Advisories = advisories
		rep.Dot = dotStatus
	} else {
		rep.Advisories.DualBinaryWarning = dualWarn
	}

	if stateDir != "" {
		if rs, err := report.ReadRunState(stateDir, runID, rep.LockHeld); err == nil {
			rep.RunState = rs
		}
	}

	if jsonOut {
		return r.writeJSON(rep)
	}
	fmt.Fprintf(r.stdout, "tend %s (%s)\n", rep.TendVersion, rep.OSBackend)
	if rep.ConfigError != "" {
		fmt.Fprintf(r.stdout, "config error: %s\n", rep.ConfigError)
		return exitFail
	}
	if rep.Advisories.DualBinaryWarning != "" {
		fmt.Fprintf(r.stdout, "warning: %s\n", rep.Advisories.DualBinaryWarning)
	}
	if cfg.Packages {
		fmt.Fprintf(r.stdout, "packages pending: %d (major: %d)\n", rep.PackagesCount, rep.PackagesMajor)
		if rep.PackagesError != "" {
			fmt.Fprintf(r.stdout, "packages error: %s\n", rep.PackagesError)
		}
	}
	if backend == osbackend.BackendPacman && cfg.AUR == "aurlock" {
		fmt.Fprintf(r.stdout, "aur outdated: %d\n", len(rep.AUROutdated))
		if rep.AURError != "" {
			fmt.Fprintf(r.stdout, "aur error: %s\n", rep.AURError)
		}
	}
	if rescan && len(rep.Advisories.RebuildPackages) == 0 && rep.Advisories.RebuildSkipped == "" && rep.Advisories.RebuildError == "" {
		if backend == osbackend.BackendPacman && cfg.Checks {
			if _, err := exec.LookPath("checkrebuild"); err == nil {
				fmt.Fprintln(r.stdout, "checkrebuild findings: 0")
			} else {
				fmt.Fprintf(r.stdout, "rebuild check: checkrebuild not installed\n")
			}
		} else {
			fmt.Fprintf(r.stdout, "rebuild check: not applicable\n")
		}
	}
	if rep.Advisories.RebootRequired {
		fmt.Fprintf(r.stdout, "reboot required: %s\n", rep.Advisories.RebootReason)
	}
	for _, svc := range rep.Advisories.ServicesPending {
		if svc.HaveVersion != "" || svc.WantVersion != "" {
			fmt.Fprintf(r.stdout, "service restart pending: %s (%s -> %s)\n", svc.Name, svc.HaveVersion, svc.WantVersion)
		} else {
			fmt.Fprintf(r.stdout, "service restart pending: %s (%s)\n", svc.Name, svc.Reason)
		}
	}
	r.printFileAdvisories(rep.Advisories)
	return exitOK
}

func (r *runner) diffAURCmd(ctx context.Context, args []string) int {
	fs := newCommandFlags("diff-aur")
	var maxBytes int
	var jsonOut bool
	fs.IntVar(&maxBytes, "max-bytes", 256<<10, "Limit diff output to this many bytes (default 262144)")
	fs.BoolVar(&jsonOut, "json", false, "Write the result as JSON")
	pos, err := flexflag.Parse(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return r.commandHelp(fs, " [--] <pkgbase> <commit>")
	}
	if err != nil {
		return r.emitRunError(jsonOut, fmt.Errorf("diff-aur: %w", err))
	}
	if len(pos) != 2 {
		return r.emitRunError(jsonOut, errors.New("usage: tend diff-aur [--max-bytes N] [--json] [--] <pkgbase> <commit>"))
	}
	cfg, cfgErr := r.loadConfig()
	if cfgErr != nil {
		return r.emitRunError(jsonOut, cfgErr)
	}
	if cfg.AUR != "aurlock" {
		return r.emitRunError(jsonOut, errors.New("diff-aur requires aur = \"aurlock\" in config.toml"))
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
	fs := newCommandFlags("advise-aur")
	var jsonOut bool
	fs.BoolVar(&jsonOut, "json", false, "Write the result as JSON")
	pos, err := flexflag.Parse(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return r.commandHelp(fs, " [--] <pkgbase> <commit>")
	}
	if err != nil {
		return r.emitRunError(jsonOut, fmt.Errorf("advise-aur: %w", err))
	}
	if len(pos) != 2 {
		return r.emitRunError(jsonOut, errors.New("usage: tend advise-aur [--json] [--] <pkgbase> <commit>"))
	}
	cfg, cfgErr := r.loadConfig()
	if cfgErr != nil {
		return r.emitRunError(jsonOut, cfgErr)
	}
	if cfg.AUR != "aurlock" {
		return r.emitRunError(jsonOut, errors.New("advise-aur requires aur = \"aurlock\" in config.toml"))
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
	fs := newCommandFlags("approve-aur")
	var network, install, jsonOut bool
	fs.BoolVar(&network, "network", false, "Allow network access during AUR approval")
	fs.BoolVar(&install, "install", false, "Install the package after approval")
	fs.BoolVar(&jsonOut, "json", false, "Write the result as JSON")
	pos, err := flexflag.Parse(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return r.commandHelp(fs, " [--] <pkgbase> <commit>")
	}
	if err != nil {
		return r.emitRunError(jsonOut, fmt.Errorf("approve-aur: %w", err))
	}
	if len(pos) != 2 {
		return r.emitRunError(jsonOut, errors.New("usage: tend approve-aur [--network] [--install] [--json] [--] <pkgbase> <commit>"))
	}
	cfg, cfgErr := r.loadConfig()
	if cfgErr != nil {
		return r.emitRunError(jsonOut, cfgErr)
	}
	if cfg.AUR != "aurlock" {
		return r.emitRunError(jsonOut, errors.New("approve-aur requires aur = \"aurlock\" in config.toml"))
	}
	pkgbase, commit := pos[0], pos[1]
	if !validPkgBaseRe.MatchString(pkgbase) || !validCommitRe.MatchString(commit) {
		return r.emitRunError(jsonOut, fmt.Errorf("invalid pkgbase %q or commit %q", pkgbase, commit))
	}

	if err := r.resolveStateHome(); err != nil {
		return r.emitRunError(jsonOut, err)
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

	lk, err := r.acquireTendLock()
	if err != nil {
		out.Status = "blocked"
		out.Error = err.Error()
		return r.emitApproveResult(jsonOut, out)
	}
	defer func() {
		_ = lk.Close()
		runtime.KeepAlive(lk)
	}()

	var repo *dotgit.Repo
	if cfg.Dotfiles != "" {
		repo, err = dotgit.Discover(ctx, cfg.Dotfiles, r.homeDir(), r.configHome, r.hostname(), true, true)
		if err != nil {
			out.Status = "blocked"
			out.Error = err.Error()
			return r.emitApproveResult(jsonOut, out)
		}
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

	apArgs := []string{"approve", "--json"}
	if network {
		apArgs = append(apArgs, "--network")
	}
	apArgs = append(apArgs, "--", pkgbase, commit)
	if _, stderr, err := r.runCaptured(ctx, nil, "aurlock", apArgs); err != nil {
		out.Status = "failed"
		out.Error = report.SanitizeSummary(firstErrLine(stderr, err), 240)
		return r.emitApproveResult(jsonOut, out)
	}
	out.Approved = true

	if install {
		tendBin, _, _, binErr := r.resolveTendBin()
		if err := r.probeAURSudo(ctx, tendBin, binErr); err != nil {
			out.InstallState = "blocked"
			out.InstallError = "AUR sudoers not enabled on this host (approval recorded; install via SSH): " + err.Error()
		} else {
			upArgs := []string{"upgrade", "--json", "--non-interactive", "--tend-bin", tendBin, "--only", pkgbase, "--commit", commit}
			stdout, stderr, uerr := r.runCapturedUncancellable(r.stderr, "aurlock", upArgs)
			var uRep aurlockUpgradeOut
			if jerr := json.Unmarshal([]byte(stdout), &uRep); jerr == nil {
				if len(uRep.Failed) > 0 {
					msg := report.SanitizeSummary(uRep.Failed[0].Error, 240)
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
				msg := report.SanitizeSummary(firstErrLine(stderr, uerr), 240)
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

	if repo != nil && repo.HasTrackedApprovals() {
		var pres dotgit.PushResult
		if aerr := r.withOptionalArcusLock(cfg.Arcus, func() error {
			pres = repo.PushApprovals(ctx, false)
			return nil
		}); aerr != nil {
			out.Approvals = report.ApprovalSync{Status: "push_failed", Message: aerr.Error()}
		} else {
			out.Approvals = report.ApprovalSync{Status: pres.Status, Message: pres.Message, PushedSHA: pres.PushedSHA}
		}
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

func (r *runner) restartCmd(ctx context.Context, args []string) int {
	fs := newCommandFlags("restart")
	var jsonOut bool
	fs.BoolVar(&jsonOut, "json", false, "Write the result as JSON")
	pos, err := flexflag.Parse(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return r.commandHelp(fs, " [--] <service>")
	}
	if err != nil {
		return r.emitRunError(jsonOut, fmt.Errorf("restart: %w", err))
	}
	if len(pos) != 1 {
		return r.emitRunError(jsonOut, errors.New("usage: tend restart [--json] [--] <service>"))
	}
	name := pos[0]
	if !config.ValidName(name) {
		return r.emitRunError(jsonOut, fmt.Errorf("invalid service name %q", name))
	}
	cfg, cfgErr := r.loadConfig()
	if cfgErr != nil {
		return r.emitRunError(jsonOut, cfgErr)
	}
	svc, ok := cfg.ServiceByName(name)
	if !ok {
		return r.emitRunError(jsonOut, fmt.Errorf("service %q is not configured in config.toml", name))
	}
	if r.insideUnit(svc.Unit) {
		return r.emitRunError(jsonOut, fmt.Errorf("refusing to restart %s (%s) from inside %s", svc.Name, svc.Unit, svc.Unit))
	}
	if _, err := exec.LookPath(svc.Restart[0]); err != nil {
		return r.emitRunError(jsonOut, fmt.Errorf("%s not installed", svc.Restart[0]))
	}
	if jsonOut {
		_, stderr, err := r.runCaptured(ctx, nil, svc.Restart[0], svc.Restart[1:])
		if err != nil {
			return r.emitRunError(true, errors.New(report.SanitizeSummary(firstErrLine(stderr, err), 240)))
		}
		return r.writeJSON(map[string]any{
			"schema_version": report.SchemaVersion,
			"tend_version":   r.env.Version,
			"service":        svc.Name,
			"unit":           svc.Unit,
			"status":         "completed",
			"message":        fmt.Sprintf("restarted %s (%s)", svc.Name, svc.Unit),
		})
	}
	if err := r.runTTY(svc.Restart[0], svc.Restart[1:]); err != nil {
		fmt.Fprintf(r.stderr, "tend restart %s: %v\n", svc.Name, err)
		return exitFail
	}
	fmt.Fprintf(r.stdout, "restarted %s (%s)\n", svc.Name, svc.Unit)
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

// aptErrorRe matches an error from apt or, when apt printed none, the one that
// exec-system ends with. Warnings and the notice that apt is busy come first.
var aptErrorRe = regexp.MustCompile(`(?m)^(E: |tend: apt-get |tend: exec-system: ).*`)

func aptErrLine(stderr string, err error) string {
	if line := aptErrorRe.FindString(stderr); line != "" {
		return line
	}
	// Only the notice is left when exec-system is killed while it waits.
	return firstErrLine(strings.ReplaceAll(stderr, execsys.AptBusyNotice, ""), err)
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
