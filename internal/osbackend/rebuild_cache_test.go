package osbackend

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/grunclepug/tend/internal/lock"
)

func setupFakePacmanEnv(t *testing.T) (rebuildEnv, string, string) {
	t.Helper()
	tmp := t.TempDir()
	dbDir := filepath.Join(tmp, "pacman")
	pkgDesc := filepath.Join(dbDir, "local", "foo-1.0-1", "desc")
	if err := os.MkdirAll(filepath.Dir(pkgDesc), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pkgDesc, []byte("%NAME%\nfoo\n%VERSION%\n1.0-1\n%BUILDDATE%\n1000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	syncDir := filepath.Join(dbDir, "sync")
	if err := os.MkdirAll(syncDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(syncDir, "core.db"), []byte("db"), 0o644); err != nil {
		t.Fatal(err)
	}
	confPath := filepath.Join(tmp, "pacman.conf")
	if err := os.WriteFile(confPath, []byte("[core]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ldCache := filepath.Join(tmp, "ld.so.cache")
	if err := os.WriteFile(ldCache, []byte("cache"), 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	env := rebuildEnv{
		PacmanDBDir: dbDir,
		PacmanConf:  confPath,
		LdSoCache:   ldCache,
		Now:         func() time.Time { return now },
	}
	return env, pkgDesc, filepath.Join(tmp, "state")
}

func TestRebuildCacheHitInvalidationHintsAndSafety(t *testing.T) {
	env, pkgDesc, stateDir := setupFakePacmanEnv(t)
	binDir := t.TempDir()
	countFile := filepath.Join(t.TempDir(), "calls")
	modeFile := filepath.Join(t.TempDir(), "mode")
	if err := os.WriteFile(modeFile, []byte("foreign\tfoo-bin\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
echo x >> "` + countFile + `"
if [ -n "${LD_LIBRARY_PATH:-}" ]; then
  echo "foreign	leaked-ld"
fi
if read -r line; then
  echo "foreign	leaked-stdin"
fi
cat "` + modeFile + `"
`
	binPath := filepath.Join(binDir, "checkrebuild")
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
	t.Setenv("LD_LIBRARY_PATH", "/tmp/should-be-cleared")

	calls := func() int {
		b, err := os.ReadFile(countFile)
		if err != nil {
			return 0
		}
		return len(strings.Split(strings.TrimSpace(string(b)), "\n"))
	}

	// 1. Cold scan runs checkrebuild once, clears LD_LIBRARY_PATH, passes empty stdin, and populates cache.
	opts := AdvisoryOpts{
		IncludeOSChecks: true,
		ArcusEnabled:    true,
		AURHelper:       "aurlock",
		StateDir:        stateDir,
	}
	res := checkRebuildArchWithEnv(context.Background(), opts, env)
	if calls() != 1 {
		t.Fatalf("calls = %d, want 1", calls())
	}
	if res.Stale || res.Skipped != "" || res.Error != "" {
		t.Fatalf("unexpected cold status: %+v", res)
	}
	if len(res.Items) != 1 || res.Items[0].Package != "foo-bin" || !strings.Contains(res.Items[0].Hint, "aurlock install foo-bin") {
		t.Fatalf("unexpected cold items: %+v", res.Items)
	}

	// 2. Warm scan hits cache (0 new checkrebuild calls) and dynamically updates hints when config changes!
	optsYay := opts
	optsYay.AURHelper = "yay"
	optsYay.ArcusEnabled = false
	res2 := checkRebuildArchWithEnv(context.Background(), optsYay, env)
	if calls() != 1 {
		t.Fatalf("expected cache hit with calls=1, got %d", calls())
	}
	if res2.Stale || res2.Skipped != "" || res2.Error != "" {
		t.Fatalf("unexpected warm status: %+v", res2)
	}
	if len(res2.Items) != 1 || res2.Items[0].Hint != "yay -S --rebuild foo-bin" {
		t.Fatalf("expected dynamically formatted hint on cache hit, got %+v", res2.Items)
	}

	// 3. Same-version reinstall (recreating local/foo-1.0-1/desc with updated content/mtime) invalidates cache!
	if err := os.WriteFile(modeFile, []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	t1 := time.Date(2026, 12, 5, 12, 1, 0, 0, time.UTC)
	if err := os.WriteFile(pkgDesc, []byte("%NAME%\nfoo\n%VERSION%\n1.0-1\n%BUILDDATE%\n2000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(pkgDesc, t1, t1)

	res3 := checkRebuildArchWithEnv(context.Background(), opts, env)
	if calls() != 2 {
		t.Fatalf("expected same-version desc change to invalidate cache (calls=2), got %d", calls())
	}
	if len(res3.Items) != 0 || res3.Error != "" {
		t.Fatalf("expected clean empty rebuild list after fix, got %+v", res3)
	}

	// 4. Empty scan is cached as an explicit valid hit (no rescan on repeat call).
	res4 := checkRebuildArchWithEnv(context.Background(), opts, env)
	if calls() != 2 || len(res4.Items) != 0 || res4.Error != "" {
		t.Fatalf("expected empty scan cache hit (calls=2), got calls=%d res=%+v", calls(), res4)
	}

	// 5. TTL expiry (>7 days) forces a rescan.
	envExpired := env
	envExpired.Now = func() time.Time { return env.Now().Add(rebuildCacheTTL + time.Hour) }
	_ = checkRebuildArchWithEnv(context.Background(), opts, envExpired)
	if calls() != 3 {
		t.Fatalf("expected TTL expiry to rescan (calls=3), got %d", calls())
	}

	// 6. Corrupt cache file is treated as a miss and overwritten cleanly.
	cachePath := filepath.Join(stateDir, rebuildCacheFilename)
	if err := os.WriteFile(cachePath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = checkRebuildArchWithEnv(context.Background(), opts, env)
	if calls() != 4 {
		t.Fatalf("expected corrupt cache to trigger rescan (calls=4), got %d", calls())
	}
	if _, ok := readRebuildCache(cachePath); !ok {
		t.Fatal("expected corrupt cache to be cleanly overwritten")
	}

	// 7. When db.lck exists or SkipLiveRebuild is set, live scan is skipped and
	//    valid-TTL cached entries are served marked stale + skipped.
	if err := os.WriteFile(modeFile, []byte("foreign\tbar-bin\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Populate cache with bar-bin first using deterministic mtime change.
	t2 := time.Date(2026, 12, 5, 12, 2, 0, 0, time.UTC)
	_ = os.WriteFile(pkgDesc, []byte("%NAME%\nfoo\n%VERSION%\n1.0-1\n%BUILDDATE%\n3000\n"), 0o644)
	_ = os.Chtimes(pkgDesc, t2, t2)
	_ = checkRebuildArchWithEnv(context.Background(), opts, env)
	if calls() != 5 {
		t.Fatalf("expected calls=5, got %d", calls())
	}
	// Now create db.lck and touch desc -> must NOT rescan, returns cached bar-bin marked stale+skipped.
	dbLock := filepath.Join(env.PacmanDBDir, "db.lck")
	if err := os.WriteFile(dbLock, []byte("123"), 0o644); err != nil {
		t.Fatal(err)
	}
	t3 := time.Date(2026, 12, 5, 12, 3, 0, 0, time.UTC)
	_ = os.WriteFile(pkgDesc, []byte("%NAME%\nfoo\n%VERSION%\n1.0-1\n%BUILDDATE%\n4000\n"), 0o644)
	_ = os.Chtimes(pkgDesc, t3, t3)
	lockedRes := checkRebuildArchWithEnv(context.Background(), opts, env)
	if calls() != 5 || len(lockedRes.Items) != 1 || lockedRes.Items[0].Package != "bar-bin" || !lockedRes.Stale || lockedRes.Skipped == "" {
		t.Fatalf("expected db.lck to skip live scan and return stale cached bar-bin, calls=%d res=%+v", calls(), lockedRes)
	}
	// Expired cache while db.lck is present must NOT serve expired items forever.
	expiredLockedRes := checkRebuildArchWithEnv(context.Background(), opts, envExpired)
	if calls() != 5 || len(expiredLockedRes.Items) != 0 || !expiredLockedRes.Stale || expiredLockedRes.Skipped == "" {
		t.Fatalf("expected expired cache under db.lck to omit items and report stale+skipped, calls=%d res=%+v", calls(), expiredLockedRes)
	}
	_ = os.Remove(dbLock)

	optsBusy := opts
	optsBusy.SkipLiveRebuild = true
	busyRes := checkRebuildArchWithEnv(context.Background(), optsBusy, env)
	if calls() != 5 || len(busyRes.Items) != 1 || busyRes.Items[0].Package != "bar-bin" || !busyRes.Stale || busyRes.Skipped == "" {
		t.Fatalf("expected SkipLiveRebuild to skip live scan and return stale cached bar-bin, calls=%d res=%+v", calls(), busyRes)
	}
}

func TestRebuildCacheDoesNotPersistMidTransactionDriftOrError(t *testing.T) {
	env, pkgDesc, stateDir := setupFakePacmanEnv(t)
	binDir := t.TempDir()
	// Script mutates desc mid-scan so fpBefore != fpAfter -> must NOT cache!
	driftScript := `#!/bin/sh
echo "changed" >> "` + pkgDesc + `"
echo "foreign	transient-pkg"
`
	binPath := filepath.Join(binDir, "checkrebuild")
	if err := os.WriteFile(binPath, []byte(driftScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	opts := AdvisoryOpts{IncludeOSChecks: true, StateDir: stateDir}
	res := checkRebuildArchWithEnv(context.Background(), opts, env)
	if len(res.Items) != 1 || res.Items[0].Package != "transient-pkg" || res.Error != "" {
		t.Fatalf("unexpected drift res: %+v", res)
	}
	cachePath := filepath.Join(stateDir, rebuildCacheFilename)
	if _, ok := readRebuildCache(cachePath); ok {
		t.Fatal("cache must NOT be written when pacman DB fingerprint changed mid-scan")
	}

	// Failing checkrebuild must neither return partial output nor write cache, and MUST surface Error.
	failScript := `#!/bin/sh
echo "foreign	partial-pkg"
echo "parallel failed" >&2
exit 1
`
	if err := os.WriteFile(binPath, []byte(failScript), 0o755); err != nil {
		t.Fatal(err)
	}
	failRes := checkRebuildArchWithEnv(context.Background(), opts, env)
	if len(failRes.Items) != 0 || !strings.Contains(failRes.Error, "parallel failed") {
		t.Fatalf("expected empty items + error on failed checkrebuild, got %+v", failRes)
	}
	if _, ok := readRebuildCache(cachePath); ok {
		t.Fatal("cache must NOT be written when checkrebuild exits non-zero")
	}
}

func TestRebuildCacheSingleFlightConcurrentColdScans(t *testing.T) {
	env, _, stateDir := setupFakePacmanEnv(t)
	// Use a live advancing clock so the waiter samples a post-lock timestamp
	// that is >= the writer's CheckedAt (catching pre-lock `now` bugs).
	env.Now = time.Now
	binDir := t.TempDir()
	countFile := filepath.Join(t.TempDir(), "calls")
	activeMarker := filepath.Join(t.TempDir(), "active")
	script := `#!/bin/sh
set -eu
if ! mkdir "` + activeMarker + `" 2>/dev/null; then
  echo "concurrent checkrebuild overlap" >&2
  exit 1
fi
echo x >> "` + countFile + `"
sleep 0.2
rmdir "` + activeMarker + `"
echo "foreign	singleflight-pkg"
`
	if err := os.WriteFile(filepath.Join(binDir, "checkrebuild"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	opts := AdvisoryOpts{IncludeOSChecks: true, StateDir: stateDir}
	results := make([]rebuildResult, 2)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx] = checkRebuildArchWithEnv(context.Background(), opts, env)
		}(i)
	}
	wg.Wait()

	b, err := os.ReadFile(countFile)
	if err != nil {
		t.Fatalf("read calls: %v", err)
	}
	calls := len(strings.Split(strings.TrimSpace(string(b)), "\n"))
	if calls != 1 {
		t.Fatalf("expected single-flight to invoke checkrebuild once, got %d calls", calls)
	}
	for i, r := range results {
		if r.Error != "" || r.Stale || r.Skipped != "" || len(r.Items) != 1 || r.Items[0].Package != "singleflight-pkg" {
			t.Fatalf("worker %d unexpected result: %+v", i, r)
		}
	}
}

func TestRebuildCacheCanceledWaiterDoesNotScan(t *testing.T) {
	env, pkgDesc, stateDir := setupFakePacmanEnv(t)
	binDir := t.TempDir()
	countFile := filepath.Join(t.TempDir(), "calls")
	script := `#!/bin/sh
echo x >> "` + countFile + `"
echo "foreign	cached-pkg"
`
	if err := os.WriteFile(filepath.Join(binDir, "checkrebuild"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	opts := AdvisoryOpts{IncludeOSChecks: true, StateDir: stateDir}
	// Populate cache first.
	res := checkRebuildArchWithEnv(context.Background(), opts, env)
	if len(res.Items) != 1 {
		t.Fatalf("seed cache: %+v", res)
	}
	// Invalidate fingerprint so the next call misses fast path and tries to acquire rebuild-scan.lock.
	tNext := time.Date(2026, 12, 5, 12, 5, 0, 0, time.UTC)
	_ = os.WriteFile(pkgDesc, []byte("%NAME%\nfoo\n%VERSION%\n2.0-1\n"), 0o644)
	_ = os.Chtimes(pkgDesc, tNext, tNext)

	// Hold rebuild-scan.lock externally while caller times out.
	lockPath := filepath.Join(stateDir, rebuildScanLockFilename)
	lk, err := lock.Acquire(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer lk.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	got := checkRebuildArchWithEnv(ctx, opts, env)
	if got.Error == "" || !got.Stale || len(got.Items) != 1 || got.Items[0].Package != "cached-pkg" {
		t.Fatalf("expected stale cached fallback + error on canceled lock wait, got %+v", got)
	}
	b, _ := os.ReadFile(countFile)
	if calls := len(strings.Split(strings.TrimSpace(string(b)), "\n")); calls != 1 {
		t.Fatalf("canceled waiter must not invoke checkrebuild (want calls=1, got %d)", calls)
	}
}

func TestRebuildCacheForceRescanAndSafetyPrecedence(t *testing.T) {
	env, _, stateDir := setupFakePacmanEnv(t)
	binDir := t.TempDir()
	countFile := filepath.Join(t.TempDir(), "calls")
	modeFile := filepath.Join(t.TempDir(), "mode")
	if err := os.WriteFile(modeFile, []byte("foreign\told-pkg\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
echo x >> "` + countFile + `"
cat "` + modeFile + `"
`
	if err := os.WriteFile(filepath.Join(binDir, "checkrebuild"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	calls := func() int {
		b, err := os.ReadFile(countFile)
		if err != nil {
			return 0
		}
		return len(strings.Split(strings.TrimSpace(string(b)), "\n"))
	}

	opts := AdvisoryOpts{IncludeOSChecks: true, StateDir: stateDir}
	res := checkRebuildArchWithEnv(context.Background(), opts, env)
	if calls() != 1 || len(res.Items) != 1 || res.Items[0].Package != "old-pkg" {
		t.Fatalf("initial scan: calls=%d res=%+v", calls(), res)
	}

	// Change underlying output without touching pacman DB: normal call hits cache, ForceRescan bypasses it.
	if err := os.WriteFile(modeFile, []byte("foreign\trescanned-pkg\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	warm := checkRebuildArchWithEnv(context.Background(), opts, env)
	if calls() != 1 || len(warm.Items) != 1 || warm.Items[0].Package != "old-pkg" {
		t.Fatalf("warm hit expected old-pkg, calls=%d res=%+v", calls(), warm)
	}

	rescanOpts := opts
	rescanOpts.ForceRescan = true
	rescanned := checkRebuildArchWithEnv(context.Background(), rescanOpts, env)
	if calls() != 2 || rescanned.Stale || rescanned.Error != "" || len(rescanned.Items) != 1 || rescanned.Items[0].Package != "rescanned-pkg" {
		t.Fatalf("ForceRescan expected rescanned-pkg, calls=%d res=%+v", calls(), rescanned)
	}

	// Safety skip wins over ForceRescan.
	blockedOpts := rescanOpts
	blockedOpts.SkipLiveRebuild = true
	blocked := checkRebuildArchWithEnv(context.Background(), blockedOpts, env)
	if calls() != 2 || !blocked.Stale || blocked.Skipped == "" || len(blocked.Items) != 1 || blocked.Items[0].Package != "rescanned-pkg" {
		t.Fatalf("expected SkipLiveRebuild to override ForceRescan, calls=%d res=%+v", calls(), blocked)
	}
}

func TestCheckPackagesClearsStalePrivateDBLock(t *testing.T) {
	binDir := t.TempDir()
	stateDir := t.TempDir()
	dbDir := filepath.Join(stateDir, "checkupdates-db")
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dbLock := filepath.Join(dbDir, "db.lck")
	if err := os.WriteFile(dbLock, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
set -eu
if [ -e "${CHECKUPDATES_DB}/db.lck" ]; then
  echo "stale db.lck still present" >&2
  exit 1
fi
# Simulate a killed checkupdates leaving db.lck behind; tend's defer must clean it too.
touch "${CHECKUPDATES_DB}/db.lck"
echo "linux 6.12.1-1 -> 6.12.2-1"
`
	if err := os.WriteFile(filepath.Join(binDir, "checkupdates"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	pkgs, err := CheckPackages(context.Background(), BackendPacman, stateDir)
	if err != nil {
		t.Fatalf("CheckPackages: %v", err)
	}
	if len(pkgs) != 1 || pkgs[0].Name != "linux" {
		t.Fatalf("unexpected pkgs: %+v", pkgs)
	}
	if _, err := os.Stat(dbLock); !os.IsNotExist(err) {
		t.Fatalf("expected deferred cleanup of db.lck, stat err=%v", err)
	}
}

func TestRebuildCheckDirRootNiceTruncationSkipFnAndDBPath(t *testing.T) {
	// 1. limitedBuffer boundary: exact max bytes is not truncated; +1 byte is.
	lb := &limitedBuffer{max: 4}
	_, _ = lb.Write([]byte("abcd"))
	if lb.truncated {
		t.Fatal("exact 4-byte write must not set truncated")
	}
	_, _ = lb.Write([]byte("e"))
	if !lb.truncated || lb.buf.String() != "abcd" {
		t.Fatalf("expected truncated=true buf=abcd, got truncated=%v buf=%q", lb.truncated, lb.buf.String())
	}

	// 2. checkrebuild executes with Dir="/" and via `nice -n 10` when nice is on PATH.
	env, _, stateDir := setupFakePacmanEnv(t)
	binDir := t.TempDir()
	niceLog := filepath.Join(t.TempDir(), "nice-args")
	pwdLog := filepath.Join(t.TempDir(), "pwd-out")
	niceScript := `#!/bin/sh
printf '%s\n' "$*" > "` + niceLog + `"
shift 2
exec "$@"
`
	crScript := `#!/bin/sh
pwd > "` + pwdLog + `"
echo "foreign	dir-checked-pkg"
`
	if err := os.WriteFile(filepath.Join(binDir, "nice"), []byte(niceScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "checkrebuild"), []byte(crScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	opts := AdvisoryOpts{IncludeOSChecks: true, StateDir: stateDir}
	res := checkRebuildArchWithEnv(context.Background(), opts, env)
	if res.Error != "" || len(res.Items) != 1 || res.Items[0].Package != "dir-checked-pkg" {
		t.Fatalf("unexpected nice+dir result: %+v", res)
	}
	if gotPwd, _ := os.ReadFile(pwdLog); strings.TrimSpace(string(gotPwd)) != "/" {
		t.Fatalf("checkrebuild pwd = %q, want /", strings.TrimSpace(string(gotPwd)))
	}
	if gotNice, _ := os.ReadFile(niceLog); !strings.HasPrefix(strings.TrimSpace(string(gotNice)), "-n 10 ") {
		t.Fatalf("expected nice -n 10 invocation, got %q", strings.TrimSpace(string(gotNice)))
	}

	// 3. Stdout truncation (>4 MiB) returns RebuildError + stale valid-TTL cache and does NOT overwrite cache.
	truncScript := `#!/bin/sh
dd if=/dev/zero bs=65536 count=65 2>/dev/null | tr '\0' 'a'
`
	if err := os.WriteFile(filepath.Join(binDir, "checkrebuild"), []byte(truncScript), 0o755); err != nil {
		t.Fatal(err)
	}
	truncOpts := opts
	truncOpts.ForceRescan = true
	truncRes := checkRebuildArchWithEnv(context.Background(), truncOpts, env)
	if !strings.Contains(truncRes.Error, "exceeded 4 MiB") || !truncRes.Stale || len(truncRes.Items) != 1 || truncRes.Items[0].Package != "dir-checked-pkg" {
		t.Fatalf("expected truncation error + stale fallback dir-checked-pkg, got %+v", truncRes)
	}

	// 4. SkipLiveRebuildFn becoming true while waiting on rebuild-scan.lock skips live scan cleanly.
	var calls atomic.Int32
	var skipNow atomic.Bool
	env2, _, stateDir2 := setupFakePacmanEnv(t)
	lockPath := filepath.Join(stateDir2, rebuildScanLockFilename)
	lk, err := lock.Acquire(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	crCountFile := filepath.Join(t.TempDir(), "cr-should-not-run")
	if err := os.WriteFile(filepath.Join(binDir, "checkrebuild"), []byte("#!/bin/sh\necho x >> \""+crCountFile+"\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(80 * time.Millisecond)
		skipNow.Store(true)
		_ = lk.Close()
	}()
	skipRes := checkRebuildArchWithEnv(context.Background(), AdvisoryOpts{
		IncludeOSChecks: true,
		StateDir:        stateDir2,
		SkipLiveRebuildFn: func() bool {
			calls.Add(1)
			return skipNow.Load()
		},
	}, env2)
	if skipRes.Skipped == "" || calls.Load() < 2 {
		t.Fatalf("expected post-lock SkipLiveRebuildFn skip (calls>=2), got calls=%d res=%+v", calls.Load(), skipRes)
	}
	if _, err := os.Stat(crCountFile); !os.IsNotExist(err) {
		t.Fatal("checkrebuild must not run when SkipLiveRebuildFn flipped true while waiting on scan lock")
	}

	// 5. resolvePacmanDBDir reads `pacman-conf DBPath` and falls back cleanly on error.
	if err := os.WriteFile(filepath.Join(binDir, "pacman-conf"), []byte("#!/bin/sh\necho /custom/pacman/db/\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := resolvePacmanDBDir(context.Background()); got != "/custom/pacman/db" {
		t.Fatalf("resolvePacmanDBDir = %q, want /custom/pacman/db", got)
	}
	if err := os.WriteFile(filepath.Join(binDir, "pacman-conf"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := resolvePacmanDBDir(context.Background()); got != "/var/lib/pacman" {
		t.Fatalf("resolvePacmanDBDir fallback = %q, want /var/lib/pacman", got)
	}
}

func TestCheckPackagesSerializesConcurrentCheckupdates(t *testing.T) {
	binDir := t.TempDir()
	stateDir := t.TempDir()
	marker := filepath.Join(stateDir, "active")
	// Script fails if two checkupdates instances overlap or CHECKUPDATES_DB is unset.
	script := `#!/bin/sh
set -eu
[ -n "${CHECKUPDATES_DB:-}" ] || { echo "missing CHECKUPDATES_DB" >&2; exit 1; }
if ! mkdir "` + marker + `" 2>/dev/null; then
  echo "concurrent overlap detected" >&2
  exit 1
fi
sleep 0.15
rmdir "` + marker + `"
echo "bash 5.2-1 -> 5.2-2"
`
	if err := os.WriteFile(filepath.Join(binDir, "checkupdates"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			pkgs, err := CheckPackages(context.Background(), BackendPacman, stateDir)
			if err != nil {
				errs[idx] = err
				return
			}
			if len(pkgs) != 1 || pkgs[0].Name != "bash" {
				t.Errorf("worker %d unexpected pkgs: %+v", idx, pkgs)
			}
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d failed: %v", i, err)
		}
	}
}
