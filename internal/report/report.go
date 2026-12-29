// Package report defines tend's versioned JSON schema and run-state persistence.
package report

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/grunclepug/rig/atomicfile"
)

const SchemaVersion = 2

// Outcome is the closed set of stage outcomes emitted by tend.
type Outcome string

const (
	OutcomeOK            Outcome = "ok"
	OutcomeUpToDate      Outcome = "up_to_date"
	OutcomeSkipped       Outcome = "skipped"
	OutcomeNeedsReview   Outcome = "needs_review"
	OutcomeNeedsApproval Outcome = "needs_approval"
	OutcomeNeedsRestart  Outcome = "needs_restart"
	OutcomeBlocked       Outcome = "blocked"
	OutcomeFailed        Outcome = "failed"
)

// Features summarizes which built-in integrations are enabled in config.toml.
type Features struct {
	Packages bool   `json:"packages"`
	Dotfiles bool   `json:"dotfiles"`
	Arcus    bool   `json:"arcus"`
	AUR      string `json:"aur,omitempty"`
	DotFetch bool   `json:"dot_fetch"` // `tend dot-fetch` works here
	Reboot   bool   `json:"reboot"`    // `tend reboot` may restart this machine, or says what is wrong
}

type StageResult struct {
	Stage      string  `json:"stage"`
	Outcome    Outcome `json:"outcome"`
	Summary    string  `json:"summary,omitempty"`
	Detail     string  `json:"detail,omitempty"`
	DurationMS int64   `json:"duration_ms"`
}

type Flag struct {
	Group string `json:"group"`
	Text  string `json:"text"`
	At    string `json:"at,omitempty"`
}

type AURPending struct {
	PkgBase         string   `json:"pkgbase"`
	Names           []string `json:"names"`
	InstalledVer    string   `json:"installed_version,omitempty"`
	AURVer          string   `json:"aur_version"`
	InstalledCommit string   `json:"installed_commit,omitempty"`
	AURCommit       string   `json:"aur_commit"`
	Approved        bool     `json:"approved"`
	Maintainer      string   `json:"maintainer,omitempty"`
	Flags           []Flag   `json:"flags,omitempty"`
	Notes           []string `json:"notes,omitempty"`
	CleanBump       bool     `json:"clean_bump"`
	CleanBumpReason string   `json:"clean_bump_reason,omitempty"`
}

type PackageUpdate struct {
	Name   string `json:"name"`
	OldVer string `json:"old_version,omitempty"`
	NewVer string `json:"new_version,omitempty"`
	Major  bool   `json:"major,omitempty"`
}

type RebuildItem struct {
	Package string `json:"package"`
	Hint    string `json:"hint,omitempty"`
}

// ServicePending reports a configured watched service that needs a restart.
type ServicePending struct {
	Name        string `json:"name"`
	Unit        string `json:"unit"`
	HaveVersion string `json:"have_version,omitempty"`
	WantVersion string `json:"want_version,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

type Advisories struct {
	DoctorIssues      int              `json:"doctor_issues"`
	DoctorOutput      string           `json:"doctor_output,omitempty"`
	ArcusUpdateAvail  string           `json:"arcus_update_available,omitempty"`
	PacnewFiles       []string         `json:"pacnew_files,omitempty"`
	PacnewPartial     bool             `json:"pacnew_partial,omitempty"` // the scan stopped early; more files may exist
	RebuildPackages   []RebuildItem    `json:"rebuild_packages,omitempty"`
	RebuildStale      bool             `json:"rebuild_stale,omitempty"`
	RebuildSkipped    string           `json:"rebuild_skipped,omitempty"`
	RebuildError      string           `json:"rebuild_error,omitempty"`
	RebootRequired    bool             `json:"reboot_required"`
	RebootReason      string           `json:"reboot_reason,omitempty"`
	ServicesPending   []ServicePending `json:"services_pending,omitempty"`
	DualBinaryWarning string           `json:"dual_binary_warning,omitempty"`
}

// Busy is something that a restart would interrupt.
type Busy struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

type ApprovalSync struct {
	Status    string `json:"status"` // none, committed, pushed, push_skipped, push_failed
	Message   string `json:"message,omitempty"`
	PushedSHA string `json:"pushed_sha,omitempty"`
}

// DotStatus reports canonical dotfiles repository readiness from tend check.
type DotStatus struct {
	Tracked    bool     `json:"tracked"`
	Branch     string   `json:"branch,omitempty"`
	Commit     string   `json:"commit,omitempty"`
	Dirty      bool     `json:"dirty"`
	DirtyFiles []string `json:"dirty_files,omitempty"`
	Blocked    string   `json:"blocked,omitempty"`
}

type RunReport struct {
	SchemaVersion int           `json:"schema_version"`
	TendVersion   string        `json:"tend_version"`
	RunID         string        `json:"run_id"`
	Host          string        `json:"host"`
	OSBackend     string        `json:"os_backend"`
	Status        string        `json:"status"` // running, completed, failed, blocked, interrupted
	StartedAt     time.Time     `json:"started_at"`
	FinishedAt    *time.Time    `json:"finished_at,omitempty"`
	Stages        []StageResult `json:"stages"`
	Approvals     ApprovalSync  `json:"approvals"`
	NeedsApproval []AURPending  `json:"needs_approval,omitempty"`
	Advisories    Advisories    `json:"advisories"`
	RunStateError string        `json:"run_state_error,omitempty"` // why the final report was not saved; never in a saved report
}

type CheckReport struct {
	SchemaVersion   int             `json:"schema_version"`
	TendVersion     string          `json:"tend_version"`
	TendBin         string          `json:"tend_bin,omitempty"`
	ConfigError     string          `json:"config_error,omitempty"`
	Features        Features        `json:"features"`
	OSBackend       string          `json:"os_backend"`
	Proxmox         bool            `json:"proxmox"`
	SudoReady       *bool           `json:"sudo_ready,omitempty"`
	PackagesPending []PackageUpdate `json:"packages_pending,omitempty"`
	PackagesCount   int             `json:"packages_count"`
	PackagesMajor   int             `json:"packages_major"`
	PackagesError   string          `json:"packages_error,omitempty"`
	AUROutdated     []AURPending    `json:"aur_outdated,omitempty"`
	AURError        string          `json:"aur_error,omitempty"`
	Steps           []string        `json:"steps,omitempty"`
	Advisories      Advisories      `json:"advisories"`
	Dot             *DotStatus      `json:"dot,omitempty"`
	LockHeld        bool            `json:"lock_held"`
	RunState        *RunReport      `json:"run_state,omitempty"`
}

var (
	validRunIDRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	ansiCSIRe    = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)
)

// ValidRunID reports whether id is safe as a run state filename component.
func ValidRunID(id string) bool {
	return validRunIDRe.MatchString(id) && id != "." && id != ".."
}

// SanitizeSummary strips ANSI escapes and control characters, collapses
// whitespace to single spaces, and caps the result to maxRunes runes.
func SanitizeSummary(s string, maxRunes int) string {
	if s == "" {
		return ""
	}
	s = ansiCSIRe.ReplaceAllString(s, "")
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := false
	for _, r := range s {
		if r == '\n' || r == '\r' || r == '\t' || r == ' ' {
			if !lastSpace && b.Len() > 0 {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
		lastSpace = false
	}
	out := strings.TrimSpace(b.String())
	if maxRunes > 0 {
		runes := []rune(out)
		if len(runes) > maxRunes {
			if maxRunes > 1 {
				return string(runes[:maxRunes-1]) + "…"
			}
			return string(runes[:maxRunes])
		}
	}
	return out
}

const maxRetainedRuns = 20

// WriteRunState atomically saves a run report under <stateDir>/runs/<run_id>.json
// and prunes old entries beyond maxRetainedRuns.
func WriteRunState(stateDir string, rep RunReport) error {
	if !ValidRunID(rep.RunID) {
		return fmt.Errorf("invalid run_id %q", rep.RunID)
	}
	runsDir := filepath.Join(stateDir, "runs")
	if err := os.MkdirAll(runsDir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	dst := filepath.Join(runsDir, rep.RunID+".json")
	if err := atomicfile.Write(dst, data, 0o600); err != nil {
		return err
	}
	pruneRunStates(runsDir, rep.RunID+".json")
	return nil
}

// HasRunState reports whether a run has saved a report with this ID.
func HasRunState(stateDir, runID string) bool {
	_, err := os.Lstat(filepath.Join(stateDir, "runs", runID+".json"))
	return err == nil
}

// ReadRunState loads a specific run_id (if non-empty) or the most recently
// modified run report under <stateDir>/runs/. If lockHeld is false and a
// report still says "running", its Status is downgraded to "interrupted" so
// stale states after a crash or reboot never look active forever.
func ReadRunState(stateDir, runID string, lockHeld bool) (*RunReport, error) {
	runsDir := filepath.Join(stateDir, "runs")
	var target string
	if runID != "" {
		if !ValidRunID(runID) {
			return nil, fmt.Errorf("invalid run_id %q", runID)
		}
		target = filepath.Join(runsDir, runID+".json")
	} else {
		entries, err := os.ReadDir(runsDir)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		var newestTime time.Time
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			fi, err := e.Info()
			if err != nil {
				continue
			}
			if target == "" || fi.ModTime().After(newestTime) {
				newestTime = fi.ModTime()
				target = filepath.Join(runsDir, e.Name())
			}
		}
		if target == "" {
			return nil, nil
		}
	}
	data, err := os.ReadFile(target)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rep RunReport
	if err := json.Unmarshal(data, &rep); err != nil {
		return nil, err
	}
	if rep.Status == "running" && !lockHeld {
		rep.Status = "interrupted"
	}
	return &rep, nil
}

func pruneRunStates(runsDir, keepName string) {
	entries, err := os.ReadDir(runsDir)
	if err != nil {
		return
	}
	type item struct {
		name string
		mod  time.Time
	}
	var items []item
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") || e.Name() == keepName {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		items = append(items, item{name: e.Name(), mod: fi.ModTime()})
	}
	limit := maxRetainedRuns - 1 // keepName is the remaining one
	if len(items) <= limit {
		return
	}
	slices.SortFunc(items, func(a, b item) int {
		if a.mod.After(b.mod) {
			return -1
		}
		if a.mod.Before(b.mod) {
			return 1
		}
		return strings.Compare(b.name, a.name)
	})
	for _, it := range items[limit:] {
		_ = os.Remove(filepath.Join(runsDir, it.name))
	}
}
