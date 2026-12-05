package osbackend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/grunclepug/tend/internal/lock"
	"github.com/grunclepug/tend/internal/report"
)

const (
	rebuildCacheSchemaVersion = 1
	rebuildCacheFilename      = "rebuild-cache.json"
	rebuildScanLockFilename   = "rebuild-scan.lock"
	rebuildCacheTTL           = 7 * 24 * time.Hour
)

type rebuildResult struct {
	Items   []report.RebuildItem
	Stale   bool
	Skipped string
	Error   string
}

type rawRebuildEntry struct {
	Kind    string `json:"kind"`
	Package string `json:"package"`
}

type rebuildCacheEntry struct {
	SchemaVersion int               `json:"schema_version"`
	Fingerprint   string            `json:"fingerprint"`
	CheckedAt     time.Time         `json:"checked_at"`
	Items         []rawRebuildEntry `json:"items"`
}

type rebuildEnv struct {
	PacmanDBDir string
	PacmanConf  string
	LdSoCache   string
	Now         func() time.Time
}

func defaultRebuildEnv(ctx context.Context) rebuildEnv {
	return rebuildEnv{
		PacmanDBDir: resolvePacmanDBDir(ctx),
		PacmanConf:  "/etc/pacman.conf",
		LdSoCache:   "/etc/ld.so.cache",
		Now:         time.Now,
	}
}

func resolvePacmanDBDir(ctx context.Context) string {
	const fallback = "/var/lib/pacman"
	if _, err := exec.LookPath("pacman-conf"); err != nil {
		return fallback
	}
	pCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, _, err := runBoundedOutput(pCtx, "pacman-conf", []string{"DBPath"}, []string{"LC_ALL=C"}, nil)
	if err != nil {
		return fallback
	}
	dir := strings.TrimSpace(out)
	if dir == "" {
		return fallback
	}
	return filepath.Clean(dir)
}

func isLiveRebuildSkipped(opts AdvisoryOpts) bool {
	if opts.SkipLiveRebuild {
		return true
	}
	return opts.SkipLiveRebuildFn != nil && opts.SkipLiveRebuildFn()
}

func checkRebuildArch(ctx context.Context, opts AdvisoryOpts) rebuildResult {
	return checkRebuildArchWithEnv(ctx, opts, defaultRebuildEnv(ctx))
}

func checkRebuildArchWithEnv(ctx context.Context, opts AdvisoryOpts, env rebuildEnv) rebuildResult {
	binPath, err := exec.LookPath("checkrebuild")
	if err != nil {
		return rebuildResult{}
	}
	if abs, aerr := filepath.Abs(binPath); aerr == nil {
		binPath = abs
	}
	nowFn := env.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	var cachePath string
	var cached rebuildCacheEntry
	var hasCache bool
	if opts.StateDir != "" {
		cachePath = filepath.Join(opts.StateDir, rebuildCacheFilename)
		cached, hasCache = readRebuildCache(cachePath)
	}

	// Safety skips always win (including over --rescan): never run a live
	// checkrebuild scan while tend.lock or pacman's db.lck is held.
	if isLiveRebuildSkipped(opts) {
		return skippedRebuildResult("skipped while tend.lock is held", cached, hasCache, nowFn().UTC(), opts)
	}
	if pacmanDBLocked(env.PacmanDBDir) {
		return skippedRebuildResult("skipped while pacman db.lck is present", cached, hasCache, nowFn().UTC(), opts)
	}

	// Fast path: warm cache hits stay lock-free unless --rescan was requested.
	if !opts.ForceRescan && hasCache {
		fp := computeRebuildFingerprint(env, binPath)
		if fp != "" && cached.Fingerprint == fp && cachedWithinTTL(cached, hasCache, nowFn().UTC()) {
			return rebuildResult{Items: formatRebuildItems(cached.Items, opts.ArcusEnabled, opts.AURHelper)}
		}
	}

	if err := ctx.Err(); err != nil {
		return errorRebuildResult("checkrebuild: "+err.Error(), cached, hasCache, nowFn().UTC(), opts)
	}

	// Single-flight cold scans and rescans across concurrent tend processes.
	if opts.StateDir != "" {
		lk, lerr := lock.AcquireContext(ctx, filepath.Join(opts.StateDir, rebuildScanLockFilename))
		if lerr != nil {
			if errors.Is(lerr, context.Canceled) || errors.Is(lerr, context.DeadlineExceeded) || ctx.Err() != nil {
				cached, hasCache = readRebuildCache(cachePath)
				return errorRebuildResult("rebuild scan lock wait: "+lerr.Error(), cached, hasCache, nowFn().UTC(), opts)
			}
			// Non-busy filesystem error (e.g. unwritable state dir): fail open to
			// an unlocked scan rather than dropping rebuild advisories.
		} else {
			defer lk.Close()
		}
	}

	// Re-check cancellation, lock state, fingerprint, and cache freshness after
	// acquiring the single-flight lock using a fresh clock sample.
	if cachePath != "" {
		cached, hasCache = readRebuildCache(cachePath)
	}
	if err := ctx.Err(); err != nil {
		return errorRebuildResult("checkrebuild: "+err.Error(), cached, hasCache, nowFn().UTC(), opts)
	}
	if isLiveRebuildSkipped(opts) {
		return skippedRebuildResult("skipped while tend.lock is held", cached, hasCache, nowFn().UTC(), opts)
	}
	if pacmanDBLocked(env.PacmanDBDir) {
		return skippedRebuildResult("skipped while pacman db.lck is present", cached, hasCache, nowFn().UTC(), opts)
	}

	fpBefore := computeRebuildFingerprint(env, binPath)
	if !opts.ForceRescan && hasCache && fpBefore != "" && cached.Fingerprint == fpBefore && cachedWithinTTL(cached, hasCache, nowFn().UTC()) {
		return rebuildResult{Items: formatRebuildItems(cached.Items, opts.ArcusEnabled, opts.AURHelper)}
	}

	// Run checkrebuild with:
	// - Stdin = nil (/dev/null): avoids non-TTY hook mode (`[ -t 0 ] || mapfile`).
	// - LD_LIBRARY_PATH scrubbed + Dir = "/": `/usr/bin/checkrebuild` expands
	//   `LD_LIBRARY_PATH="$LD_LIBRARY_PATH:$(dirname "$1")"` with a leading colon,
	//   which makes glibc ld.so search CWD; pinning Dir="/" keeps scans CWD-invariant.
	// - `nice -n 10` (when available): prevents all-core `parallel ldd` from
	//   starving concurrent service/arcus checks or desktop sessions.
	execName := binPath
	var execArgs []string
	if niceBin, nerr := exec.LookPath("nice"); nerr == nil {
		execName = niceBin
		execArgs = []string{"-n", "10", binPath}
	}
	res := runBoundedOutputInDir(ctx, "/", execName, execArgs, nil, []string{"LD_LIBRARY_PATH"})
	if res.Err != nil || ctx.Err() != nil {
		var msg string
		switch {
		case ctx.Err() != nil:
			msg = "checkrebuild: " + ctx.Err().Error()
		case strings.TrimSpace(res.Stderr) != "":
			line, _, _ := strings.Cut(strings.TrimSpace(res.Stderr), "\n")
			msg = "checkrebuild: " + strings.TrimSpace(line)
		default:
			msg = "checkrebuild: " + res.Err.Error()
		}
		return errorRebuildResult(msg, cached, hasCache, nowFn().UTC(), opts)
	}
	if res.StdoutTruncated {
		return errorRebuildResult("checkrebuild: output exceeded 4 MiB limit", cached, hasCache, nowFn().UTC(), opts)
	}

	rawItems := parseRawRebuildOutput(res.Stdout)
	if !res.WaitDelay && cachePath != "" && fpBefore != "" && !pacmanDBLocked(env.PacmanDBDir) {
		fpAfter := computeRebuildFingerprint(env, binPath)
		if fpAfter == fpBefore {
			_ = writeRebuildCache(cachePath, rebuildCacheEntry{
				SchemaVersion: rebuildCacheSchemaVersion,
				Fingerprint:   fpBefore,
				CheckedAt:     nowFn().UTC(),
				Items:         rawItems,
			})
		}
	}
	return rebuildResult{Items: formatRebuildItems(rawItems, opts.ArcusEnabled, opts.AURHelper)}
}

func cachedWithinTTL(entry rebuildCacheEntry, hasCache bool, now time.Time) bool {
	if !hasCache {
		return false
	}
	age := now.Sub(entry.CheckedAt)
	return age >= 0 && age <= rebuildCacheTTL
}

func skippedRebuildResult(reason string, cached rebuildCacheEntry, hasCache bool, now time.Time, opts AdvisoryOpts) rebuildResult {
	if cachedWithinTTL(cached, hasCache, now) {
		return rebuildResult{
			Items:   formatRebuildItems(cached.Items, opts.ArcusEnabled, opts.AURHelper),
			Stale:   true,
			Skipped: reason,
		}
	}
	return rebuildResult{
		Stale:   hasCache,
		Skipped: reason,
	}
}

func errorRebuildResult(msg string, cached rebuildCacheEntry, hasCache bool, now time.Time, opts AdvisoryOpts) rebuildResult {
	msg = report.SanitizeSummary(msg, 240)
	if cachedWithinTTL(cached, hasCache, now) {
		return rebuildResult{
			Items: formatRebuildItems(cached.Items, opts.ArcusEnabled, opts.AURHelper),
			Stale: true,
			Error: msg,
		}
	}
	return rebuildResult{
		Stale: hasCache,
		Error: msg,
	}
}

func pacmanDBLocked(pacmanDBDir string) bool {
	if pacmanDBDir == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(pacmanDBDir, "db.lck"))
	return err == nil
}

// computeRebuildFingerprint builds a deterministic pure-Go SHA-256 fingerprint
// covering installed Arch package metadata (catching same-version rebuilds via
// each package's local/<pkg>/desc mtime/size/inode), sync repo DBs,
// /etc/pacman.conf, /etc/ld.so.cache, and the resolved checkrebuild binary.
func computeRebuildFingerprint(env rebuildEnv, checkrebuildBin string) string {
	if env.PacmanDBDir == "" {
		return ""
	}
	localDir := filepath.Join(env.PacmanDBDir, "local")
	entries, err := os.ReadDir(localDir)
	if err != nil {
		return ""
	}
	h := sha256.New()
	fmt.Fprintf(h, "schema:%d\n", rebuildCacheSchemaVersion)

	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	for _, name := range names {
		descPath := filepath.Join(localDir, name, "desc")
		if fi, serr := os.Lstat(descPath); serr == nil {
			var ino uint64
			if st, ok := fi.Sys().(*syscall.Stat_t); ok {
				ino = st.Ino
			}
			fmt.Fprintf(h, "local:%s:%d:%d:%d\n", name, fi.ModTime().UnixNano(), fi.Size(), ino)
		} else if dfi, derr := os.Lstat(filepath.Join(localDir, name)); derr == nil {
			fmt.Fprintf(h, "localdir:%s:%d\n", name, dfi.ModTime().UnixNano())
		}
	}

	syncDir := filepath.Join(env.PacmanDBDir, "sync")
	if syncEntries, serr := os.ReadDir(syncDir); serr == nil {
		syncNames := make([]string, 0, len(syncEntries))
		for _, e := range syncEntries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".db") {
				syncNames = append(syncNames, e.Name())
			}
		}
		slices.Sort(syncNames)
		for _, name := range syncNames {
			if fi, fiErr := os.Lstat(filepath.Join(syncDir, name)); fiErr == nil {
				fmt.Fprintf(h, "sync:%s:%d:%d\n", name, fi.ModTime().UnixNano(), fi.Size())
			}
		}
	}

	if env.PacmanConf != "" {
		if fi, serr := os.Stat(env.PacmanConf); serr == nil {
			fmt.Fprintf(h, "conf:%d:%d\n", fi.ModTime().UnixNano(), fi.Size())
		}
	}
	if env.LdSoCache != "" {
		if fi, serr := os.Stat(env.LdSoCache); serr == nil {
			fmt.Fprintf(h, "ldcache:%d:%d\n", fi.ModTime().UnixNano(), fi.Size())
		}
	}
	if checkrebuildBin != "" {
		if fi, serr := os.Stat(checkrebuildBin); serr == nil {
			fmt.Fprintf(h, "bin:%s:%d:%d\n", checkrebuildBin, fi.ModTime().UnixNano(), fi.Size())
		}
	}

	return hex.EncodeToString(h.Sum(nil))
}

func parseRawRebuildOutput(out string) []rawRebuildEntry {
	items := make([]rawRebuildEntry, 0)
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		items = append(items, rawRebuildEntry{Kind: f[0], Package: f[1]})
	}
	return items
}

func formatRebuildItems(raw []rawRebuildEntry, arcusEnabled bool, aurHelper string) []report.RebuildItem {
	if len(raw) == 0 {
		return nil
	}
	items := make([]report.RebuildItem, 0, len(raw))
	for _, r := range raw {
		var hint string
		if strings.EqualFold(r.Kind, "foreign") {
			switch aurHelper {
			case "aurlock":
				hint = "aurlock install " + r.Package
				if arcusEnabled {
					hint += " (or arcus rebuild " + r.Package + " for own builds)"
				}
			case "yay", "paru":
				hint = aurHelper + " -S --rebuild " + r.Package
				if arcusEnabled {
					hint += " (or arcus rebuild " + r.Package + " for own builds)"
				}
			default:
				if arcusEnabled {
					hint = "arcus rebuild " + r.Package
				} else {
					hint = "rebuild " + r.Package
				}
			}
		} else {
			if arcusEnabled {
				hint = "arcus rebuild " + r.Package
			} else {
				hint = "rebuild " + r.Package
			}
		}
		items = append(items, report.RebuildItem{Package: r.Package, Hint: hint})
	}
	return items
}

func readRebuildCache(path string) (rebuildCacheEntry, bool) {
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		return rebuildCacheEntry{}, false
	}
	var entry rebuildCacheEntry
	if err := json.Unmarshal(data, &entry); err != nil {
		return rebuildCacheEntry{}, false
	}
	if entry.SchemaVersion != rebuildCacheSchemaVersion || entry.Fingerprint == "" || entry.CheckedAt.IsZero() || entry.Items == nil {
		return rebuildCacheEntry{}, false
	}
	return entry, true
}

func writeRebuildCache(path string, entry rebuildCacheEntry) error {
	if entry.Items == nil {
		entry.Items = make([]rawRebuildEntry, 0)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(entry, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dir, ".rebuild-cache-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}
