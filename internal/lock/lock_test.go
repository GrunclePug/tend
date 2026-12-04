package lock

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestLockContentionAndSymlinkRejection(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "tend.lock")

	if IsHeld(lockPath) {
		t.Fatal("expected IsHeld=false before acquire")
	}
	h, err := Acquire(lockPath)
	if err != nil {
		t.Fatalf("Acquire failed: %v", err)
	}
	if !IsHeld(lockPath) {
		t.Fatal("expected IsHeld=true while held")
	}
	if _, err := Acquire(lockPath); !errors.Is(err, ErrBusy) {
		t.Fatalf("second Acquire = %v, want ErrBusy", err)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if IsHeld(lockPath) {
		t.Fatal("expected IsHeld=false after Close")
	}

	// Symlink lock target must be rejected (O_NOFOLLOW).
	target := filepath.Join(dir, "target")
	_ = os.WriteFile(target, nil, 0o600)
	sym := filepath.Join(dir, "sym.lock")
	_ = os.Symlink(target, sym)
	if _, err := Acquire(sym); err == nil {
		t.Fatal("expected symlink lock path to be rejected")
	}
}
