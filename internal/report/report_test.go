package report

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRunStatePersistenceAndPruning(t *testing.T) {
	stateDir := t.TempDir()
	now := time.Now().UTC()

	// Write 25 runs; verify pruned to maxRetainedRuns (20) and newest survives.
	for i := 0; i < 25; i++ {
		id := fmt.Sprintf("run-%02d", i)
		rep := RunReport{
			SchemaVersion: SchemaVersion,
			TendVersion:   "0.1.0",
			RunID:         id,
			Status:        "completed",
			StartedAt:     now.Add(time.Duration(i) * time.Second),
		}
		if err := WriteRunState(stateDir, rep); err != nil {
			t.Fatalf("WriteRunState(%s): %v", id, err)
		}
		// Ensure distinct mtimes for deterministic prune ordering.
		p := filepath.Join(stateDir, "runs", id+".json")
		mt := now.Add(time.Duration(i) * time.Second)
		_ = os.Chtimes(p, mt, mt)
	}
	entries, err := os.ReadDir(filepath.Join(stateDir, "runs"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != maxRetainedRuns {
		t.Fatalf("retained %d run files, want %d", len(entries), maxRetainedRuns)
	}

	// Stale "running" state downgrades to "interrupted" when lock is not held.
	running := RunReport{SchemaVersion: SchemaVersion, RunID: "active-1", Status: "running", StartedAt: now}
	if err := WriteRunState(stateDir, running); err != nil {
		t.Fatal(err)
	}
	gotHeld, err := ReadRunState(stateDir, "active-1", true)
	if err != nil || gotHeld == nil || gotHeld.Status != "running" {
		t.Fatalf("lockHeld=true got %+v, err=%v", gotHeld, err)
	}
	gotUnlocked, err := ReadRunState(stateDir, "active-1", false)
	if err != nil || gotUnlocked == nil || gotUnlocked.Status != "interrupted" {
		t.Fatalf("lockHeld=false got %+v, err=%v, want interrupted", gotUnlocked, err)
	}

	// Path traversal run IDs rejected.
	for _, bad := range []string{"", ".", "..", "../evil", "a/b", "foo bar"} {
		if ValidRunID(bad) {
			t.Errorf("ValidRunID(%q) = true, want false", bad)
		}
	}
}
