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
)

const SchemaVersion = 1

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

type Advisories struct {
	DoctorIssues     int           `json:"doctor_issues"`
	DoctorOutput     string        `json:"doctor_output,omitempty"`
	ArcusUpdateAvail string        `json:"arcus_update_available,omitempty"`
	PacnewFiles      []string      `json:"pacnew_files,omitempty"`
	RebuildPackages  []RebuildItem `json:"rebuild_packages,omitempty"`
	RebootRequired   bool          `json:"reboot_required"`
	RebootReason     string        `json:"reboot_reason,omitempty"`
	T3RestartPending bool          `json:"t3_restart_pending"`
	T3HaveVersion    string        `json:"t3_have_version,omitempty"`
	T3WantVersion    string        `json:"t3_want_version,omitempty"`
}

type ApprovalSync struct {
	Status  string `json:"status"` // none, committed, pushed, push_skipped, push_failed
	Message string `json:"message,omitempty"`
}

type RunReport struct {
	SchemaVersion int           `json:"schema_version"`
	TendVersion   string        `json:"tend_version"`
	RunID         string        `json:"run_id"`
	Host          string        `json:"host"`
	OSBackend     string        `json:"os_backend"`
	Status        string        `json:"status"` // running, completed, failed, blocked
	StartedAt     time.Time     `json:"started_at"`
	FinishedAt    *time.Time    `json:"finished_at,omitempty"`
	Stages        []StageResult `json:"stages"`
	Approvals     ApprovalSync  `json:"approvals"`
	NeedsApproval []AURPending  `json:"needs_approval,omitempty"`
	Advisories    Advisories    `json:"advisories"`
}

type CheckReport struct {
	SchemaVersion   int             `json:"schema_version"`
	TendVersion     string          `json:"tend_version"`
	OSBackend       string          `json:"os_backend"`
	Proxmox         bool            `json:"proxmox"`
	SudoReady       *bool           `json:"sudo_ready,omitempty"`
	PackagesPending []PackageUpdate `json:"packages_pending,omitempty"`
	PackagesCount   int             `json:"packages_count"`
	PackagesMajor   int             `json:"packages_major"`
	PackagesError   string          `json:"packages_error,omitempty"`
	AUROutdated     []AURPending    `json:"aur_outdated,omitempty"`
	AURError        string          `json:"aur_error,omitempty"`
	Tools           []string        `json:"tools,omitempty"`
	Advisories      Advisories      `json:"advisories"`
	LockHeld        bool            `json:"lock_held"`
	RunState        *RunReport      `json:"run_state,omitempty"`
}

var validRunIDRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// ValidRunID reports whether id is safe as a run state filename component.
func ValidRunID(id string) bool {
	return validRunIDRe.MatchString(id) && id != "." && id != ".."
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
	tmp, err := os.CreateTemp(runsDir, ".run-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	dst := filepath.Join(runsDir, rep.RunID+".json")
	if err := os.Rename(tmpPath, dst); err != nil {
		return err
	}
	pruneRunStates(runsDir, rep.RunID+".json")
	return nil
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
	limit := maxRetainedRuns - 1
	if keepName == "" {
		limit = maxRetainedRuns
	}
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
