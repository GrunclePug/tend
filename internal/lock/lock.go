// Package lock manages tend's deterministic per-user flock and brief
// coordination with arcus's user state lock.
package lock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

var ErrBusy = errors.New("already running (lock held)")

// Handle holds an acquired flock open. Keep Handle reachable for the full
// duration of the operation so GC never finalizes and closes the descriptor.
type Handle struct {
	f *os.File
}

// Acquire takes a non-blocking exclusive flock on path (creating parent
// directories if needed). The file is opened with O_CLOEXEC (Go's default),
// so child processes and restarted services never inherit the lock.
func Acquire(path string) (*Handle, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create lock dir: %w", err)
	}
	f, err := openRegularNoFollow(path)
	if err != nil {
		return nil, err
	}
	if err := flockRetry(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrBusy
		}
		return nil, fmt.Errorf("flock %s: %w", path, err)
	}
	return &Handle{f: f}, nil
}

// AcquireContext waits until an exclusive flock on path is acquired or ctx is
// canceled, polling briefly so context cancellation never leaks a blocked thread.
func AcquireContext(ctx context.Context, path string) (*Handle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	h, err := Acquire(path)
	if err == nil || !errors.Is(err, ErrBusy) {
		return h, err
	}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		h, err = Acquire(path)
		if err == nil || !errors.Is(err, ErrBusy) {
			return h, err
		}
	}
}

// AcquireBlocking waits for an exclusive flock on path (used briefly for
// arcus's user lock around dot git operations).
func AcquireBlocking(path string) (*Handle, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create lock dir: %w", err)
	}
	f, err := openRegularNoFollow(path)
	if err != nil {
		return nil, err
	}
	if err := flockRetry(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, fmt.Errorf("flock %s: %w", path, err)
	}
	return &Handle{f: f}, nil
}

// AcquireRetry attempts to acquire an exclusive flock on path, retrying briefly
// for up to timeout on contention so a concurrent shared-lock IsHeld probe
// never causes a spurious ErrBusy. Returns ErrBusy if still held after timeout.
func AcquireRetry(path string, timeout time.Duration) (*Handle, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	h, err := AcquireContext(ctx, path)
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, ErrBusy
	}
	return h, err
}

// IsHeld reports whether another process currently holds an exclusive flock on
// path. Uses a non-blocking shared lock probe so concurrent IsHeld callers
// never block each other.
func IsHeld(path string) bool {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	err = flockRetry(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	if err != nil {
		return errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)
	}
	_ = flockRetry(int(f.Fd()), syscall.LOCK_UN)
	return false
}

// Close releases the flock and closes the underlying descriptor.
func (h *Handle) Close() error {
	if h == nil || h.f == nil {
		return nil
	}
	_ = flockRetry(int(h.f.Fd()), syscall.LOCK_UN)
	err := h.f.Close()
	h.f = nil
	return err
}

func flockRetry(fd, how int) error {
	for {
		err := syscall.Flock(fd, how)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

func openRegularNoFollow(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock %s: %w", path, err)
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !st.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("lock path %s is not a regular file", path)
	}
	return f, nil
}
