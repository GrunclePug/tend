package lock

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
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

	// Pre-canceled context must fail immediately without acquiring an uncontended lock.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := AcquireContext(canceledCtx, lockPath); !errors.Is(err, context.Canceled) {
		t.Fatalf("AcquireContext(canceled) = %v, want context.Canceled", err)
	}
	if IsHeld(lockPath) {
		t.Fatal("pre-canceled AcquireContext must not hold lock")
	}

	// Shared lock held by another reader (like a concurrent IsHeld probe) must
	// not make IsHeld report true.
	rf, err := os.OpenFile(lockPath, os.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer rf.Close()
	if err := syscall.Flock(int(rf.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if IsHeld(lockPath) {
		t.Fatal("IsHeld must return false when only LOCK_SH is held")
	}
	// AcquireRetry waits past a transient LOCK_SH release instead of failing immediately.
	done := make(chan struct{})
	go func() {
		defer close(done)
		time.Sleep(40 * time.Millisecond)
		_ = syscall.Flock(int(rf.Fd()), syscall.LOCK_UN)
	}()
	h2, err := AcquireRetry(lockPath, 300*time.Millisecond)
	<-done
	if err != nil {
		t.Fatalf("AcquireRetry after brief LOCK_SH: %v", err)
	}
	_ = h2.Close()
}
