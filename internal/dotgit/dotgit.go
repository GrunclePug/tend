// Package dotgit implements tend's safe dot-repository synchronization and
// deterministic 6-column aurlock/approved table merging.
package dotgit

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const CanonicalApprovedRel = "config/arcus/modules/aurlock/home/.config/aurlock/approved"

var (
	ErrApprovalConflict = errors.New("conflicting aurlock/approved entries require manual resolution")
	ErrDotBlocked       = errors.New("dot repository blocked")
	shaRe               = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// Repo represents the user's dot git checkout discovered from ~/.config/arcus.
type Repo struct {
	Root        string
	GitDir      string
	Branch      string
	Upstream    string // e.g. origin/master
	Remote      string // e.g. origin
	RemoteRef   string // e.g. master
	ApprovedRel string
	Host        string
	NonInteract bool
}

// Discover locates dot through ~/.config/arcus and verifies that
// ~/.config/aurlock/approved (if present) points to the canonical tracked file.
func Discover(ctx context.Context, home, xdgConfig, host string, nonInteract bool) (*Repo, error) {
	if xdgConfig == "" {
		xdgConfig = filepath.Join(home, ".config")
	}
	arcusCfg := filepath.Join(xdgConfig, "arcus")
	out, err := runGit(ctx, arcusCfg, nonInteract, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, fmt.Errorf("cannot locate dot repo via %s: %w", arcusCfg, err)
	}
	root := strings.TrimSpace(string(out))
	rootReal, err := filepath.EvalSymlinks(root)
	if err == nil {
		root = rootReal
	}

	// Verify ~/.config/aurlock/approved (when present) resolves to the canonical path inside dot.
	approvedLink := filepath.Join(xdgConfig, "aurlock", "approved")
	if _, lerr := os.Lstat(approvedLink); lerr == nil {
		resolved, rerr := filepath.EvalSymlinks(approvedLink)
		if rerr != nil {
			return nil, fmt.Errorf("%w: cannot resolve %s: %v", ErrDotBlocked, approvedLink, rerr)
		}
		want := filepath.Join(root, filepath.FromSlash(CanonicalApprovedRel))
		if filepath.Clean(resolved) != filepath.Clean(want) {
			return nil, fmt.Errorf("%w: %s resolves to %s (expected %s)", ErrDotBlocked, approvedLink, resolved, want)
		}
	}

	r := &Repo{
		Root:        root,
		ApprovedRel: CanonicalApprovedRel,
		Host:        host,
		NonInteract: nonInteract,
	}
	if err := r.Preflight(ctx); err != nil {
		return nil, err
	}
	return r, nil
}

// Preflight verifies dot is on a tracked branch, has no rebase/merge in
// progress, has no dirty files other than canonical approved, and has no merge
// commits in the outgoing range.
func (r *Repo) Preflight(ctx context.Context) error {
	brOut, err := r.git(ctx, "symbolic-ref", "--short", "-q", "HEAD")
	if err != nil {
		return fmt.Errorf("%w: dot is not on a branch", ErrDotBlocked)
	}
	r.Branch = strings.TrimSpace(string(brOut))

	upOut, err := r.git(ctx, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}")
	if err != nil {
		return fmt.Errorf("%w: dot branch %q has no upstream", ErrDotBlocked, r.Branch)
	}
	r.Upstream = strings.TrimSpace(string(upOut))
	if rem, ref, ok := strings.Cut(r.Upstream, "/"); ok {
		r.Remote, r.RemoteRef = rem, ref
	} else {
		return fmt.Errorf("%w: unexpected upstream %q", ErrDotBlocked, r.Upstream)
	}

	gdOut, err := r.git(ctx, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	r.GitDir = strings.TrimSpace(string(gdOut))
	for _, f := range []string{"rebase-merge", "rebase-apply", "MERGE_HEAD", "CHERRY_PICK_HEAD"} {
		if _, err := os.Stat(filepath.Join(r.GitDir, f)); err == nil {
			return fmt.Errorf("%w: git operation in progress (%s)", ErrDotBlocked, f)
		}
	}

	// Check tracked staged/unstaged modifications only (--untracked-files=no so
	// local scratch files never block updates; porcelain v1 -z).
	if err := r.checkTrackedCleanExceptApproved(ctx); err != nil {
		return err
	}
	if err := r.verifyApprovedRegularFile(); err != nil {
		return err
	}

	// Reject merge commits already present in @{upstream}..HEAD.
	if hasMerge, err := r.rangeHasMerge(ctx, "@{upstream}..HEAD"); err != nil {
		return err
	} else if hasMerge {
		return fmt.Errorf("%w: unpushed merge commits in dot", ErrDotBlocked)
	}
	return nil
}

func (r *Repo) checkTrackedCleanExceptApproved(ctx context.Context) error {
	stOut, err := r.git(ctx, "status", "--porcelain=v1", "-z", "--untracked-files=no")
	if err != nil {
		return err
	}
	var other []string
	entries := strings.Split(string(stOut), "\x00")
	for i := 0; i < len(entries); i++ {
		entry := entries[i]
		if entry == "" {
			continue
		}
		if len(entry) < 4 {
			other = append(other, entry)
			continue
		}
		xy := entry[:2]
		path := entry[3:]
		// Renames/copies emit an extra NUL-terminated old path right after.
		if xy[0] == 'R' || xy[0] == 'C' || xy[1] == 'R' || xy[1] == 'C' {
			other = append(other, path)
			if i+1 < len(entries) {
				i++
			}
			continue
		}
		// Reject typechanges (e.g. regular file -> symlink) even on canonical approved!
		if xy[0] == 'T' || xy[1] == 'T' {
			other = append(other, path+" (typechange)")
			continue
		}
		if path != r.ApprovedRel {
			other = append(other, path)
		}
	}
	if len(other) > 0 {
		return fmt.Errorf("%w: uncommitted changes besides approvals: %s", ErrDotBlocked, strings.Join(other, ", "))
	}
	return nil
}

func (r *Repo) verifyApprovedRegularFile() error {
	p := filepath.Join(r.Root, filepath.FromSlash(r.ApprovedRel))
	lst, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: stat %s: %v", ErrDotBlocked, r.ApprovedRel, err)
	}
	if !lst.Mode().IsRegular() {
		return fmt.Errorf("%w: %s is not a regular file", ErrDotBlocked, r.ApprovedRel)
	}
	return nil
}

// Head returns dot's current 40-hex HEAD SHA.
func (r *Repo) Head(ctx context.Context) (string, error) {
	out, err := r.git(ctx, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// CommitApprovals commits changes to canonical approved (if dirty).
// Returns true if a new commit was created.
func (r *Repo) CommitApprovals(ctx context.Context, msg string) (bool, error) {
	if err := r.verifyApprovedRegularFile(); err != nil {
		return false, err
	}
	// Check if approved has staged or unstaged diff vs HEAD.
	if _, err := r.git(ctx, "diff", "--quiet", "HEAD", "--", r.ApprovedRel); err == nil {
		return false, nil
	}
	if msg == "" {
		msg = fmt.Sprintf("aurlock: approvals (%s)", r.Host)
	}
	if _, err := r.git(ctx, "add", "--", r.ApprovedRel); err != nil {
		return false, err
	}
	if _, err := r.git(ctx, "commit", "-q", "-m", msg, "--", r.ApprovedRel); err != nil {
		return false, err
	}
	return true, nil
}

// PullInteractive commits local approvals and rebases onto upstream, resolving
// approved-only conflicts deterministically via MergeApprovalsData.
func (r *Repo) PullInteractive(ctx context.Context) (string, error) {
	if _, err := r.CommitApprovals(ctx, ""); err != nil {
		return "", fmt.Errorf("commit local approvals: %w", err)
	}
	if _, err := r.git(ctx, "fetch", "-q", r.Remote); err != nil {
		return "", fmt.Errorf("fetch %s: %w", r.Remote, err)
	}
	upSHA, err := r.revParse(ctx, r.Upstream)
	if err != nil {
		return "", err
	}
	head, err := r.syncOntoTarget(ctx, upSHA, true)
	if err != nil {
		return "", err
	}
	if err := r.verifyApprovedRegularFile(); err != nil {
		return "", err
	}
	return head, nil
}

// PullPinned performs non-interactive Stage 1 synchronization onto pinnedSHA:
// fetches remote, verifies pinnedSHA is reachable from upstream, commits dirty
// approved first, fast-forwards when ancestor, or replays approved-only local
// commits via deterministic data merge.
func (r *Repo) PullPinned(ctx context.Context, pinnedSHA string) (string, error) {
	if !shaRe.MatchString(pinnedSHA) {
		return "", fmt.Errorf("%w: invalid --dot-rev %q", ErrDotBlocked, pinnedSHA)
	}
	if _, err := r.CommitApprovals(ctx, ""); err != nil {
		return "", fmt.Errorf("commit local approvals: %w", err)
	}
	if _, err := r.git(ctx, "fetch", "-q", r.Remote); err != nil {
		return "", fmt.Errorf("fetch %s: %w", r.Remote, err)
	}
	if _, err := r.git(ctx, "cat-file", "-e", pinnedSHA+"^{commit}"); err != nil {
		return "", fmt.Errorf("%w: pinned commit %s not found after fetch", ErrDotBlocked, pinnedSHA)
	}
	if !r.isAncestor(ctx, pinnedSHA, r.Upstream) {
		return "", fmt.Errorf("%w: pinned commit %s is not reachable from %s", ErrDotBlocked, pinnedSHA[:7], r.Upstream)
	}
	head, err := r.syncOntoTarget(ctx, pinnedSHA, false)
	if err != nil {
		return "", err
	}
	if err := r.verifyApprovedRegularFile(); err != nil {
		return "", err
	}
	return head, nil
}

func (r *Repo) syncOntoTarget(ctx context.Context, targetSHA string, allowNonApprovedRebase bool) (string, error) {
	head, err := r.Head(ctx)
	if err != nil {
		return "", err
	}
	if head == targetSHA {
		return head, nil
	}
	// Case 1: HEAD is ancestor of targetSHA -> fast-forward and verify exact HEAD == targetSHA.
	if r.isAncestor(ctx, head, targetSHA) {
		if _, err := r.git(ctx, "merge", "--ff-only", targetSHA); err != nil {
			return "", fmt.Errorf("%w: fast-forward to %s failed: %v", ErrDotBlocked, targetSHA[:7], err)
		}
		after, err := r.Head(ctx)
		if err != nil {
			return "", err
		}
		if after != targetSHA {
			return "", fmt.Errorf("%w: post-merge HEAD %s != target %s", ErrDotBlocked, after[:7], targetSHA[:7])
		}
		return after, nil
	}

	// Check if ALL local commits not in targetSHA are non-merge approved-only commits.
	localRange := targetSHA + ".." + head
	hasMerge, err := r.rangeHasMerge(ctx, localRange)
	if err != nil {
		return "", err
	}
	if hasMerge {
		return "", fmt.Errorf("%w: merge commits in local history", ErrDotBlocked)
	}
	onlyApproved, err := r.rangeTouchesOnlyApproved(ctx, localRange)
	if err != nil {
		return "", err
	}
	if !onlyApproved {
		if !allowNonApprovedRebase {
			return "", fmt.Errorf("%w: local dot history diverged from %s with non-approval commits", ErrDotBlocked, targetSHA[:7])
		}
		// Interactive mode: try standard git rebase; abort cleanly on conflict.
		if _, err := r.git(ctx, "rebase", targetSHA); err != nil {
			_, _ = r.git(ctx, "rebase", "--abort")
			return "", fmt.Errorf("%w: rebase onto %s conflicted (aborted cleanly; resolve by hand)", ErrDotBlocked, targetSHA[:7])
		}
		return r.Head(ctx)
	}

	// Local commits touch ONLY approved: replay via deterministic table data merge!
	return r.replayApprovedOnto(ctx, head, targetSHA)
}

func (r *Repo) replayApprovedOnto(ctx context.Context, localHead, targetSHA string) (string, error) {
	mbOut, err := r.git(ctx, "merge-base", localHead, targetSHA)
	if err != nil {
		return "", fmt.Errorf("%w: no merge base between %s and %s", ErrDotBlocked, localHead[:7], targetSHA[:7])
	}
	baseSHA := strings.TrimSpace(string(mbOut))

	baseText, err := r.showFileAt(ctx, baseSHA, r.ApprovedRel)
	if err != nil {
		return "", err
	}
	oursText, err := r.showFileAt(ctx, localHead, r.ApprovedRel)
	if err != nil {
		return "", err
	}
	theirsText, err := r.showFileAt(ctx, targetSHA, r.ApprovedRel)
	if err != nil {
		return "", err
	}
	merged, err := MergeApprovalsData(baseText, oursText, theirsText)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrDotBlocked, err)
	}

	// Re-check that no unrelated tracked edits were made during the run before
	// moving HEAD, and use `git reset --keep` so concurrent tracked edits are
	// never destroyed.
	if err := r.checkTrackedCleanExceptApproved(ctx); err != nil {
		return "", err
	}
	if _, err := r.git(ctx, "reset", "--keep", targetSHA); err != nil {
		return "", fmt.Errorf("%w: reset --keep to %s failed: %v", ErrDotBlocked, targetSHA[:7], err)
	}
	if err := r.verifyApprovedRegularFile(); err != nil {
		return "", err
	}
	if merged == theirsText {
		return targetSHA, nil
	}
	dst := filepath.Join(r.Root, filepath.FromSlash(r.ApprovedRel))
	if err := writeFileAtomic(dst, []byte(merged), 0o644); err != nil {
		return "", err
	}
	if _, err := r.CommitApprovals(ctx, fmt.Sprintf("aurlock: approvals (%s)", r.Host)); err != nil {
		return "", err
	}
	return r.Head(ctx)
}

// PushResult describes Stage 7 dot-push outcome.
type PushResult struct {
	Status  string // none, committed, pushed, push_skipped, push_failed
	Message string
}

// PushApprovals commits canonical approved (if dirty) and pushes ONLY when
// every unpushed commit is a non-merge commit touching ONLY canonical approved
// as a regular file. Pushes the exact verified commit SHA (never mutable HEAD).
// On non-FF rejection, retries ONLY if incoming remote commits touch ONLY approved.
func (r *Repo) PushApprovals(ctx context.Context, autoApproved bool) PushResult {
	msg := fmt.Sprintf("aurlock: approvals (%s)", r.Host)
	if autoApproved {
		msg = fmt.Sprintf("aurlock: auto-approvals (%s)", r.Host)
	}
	committed, err := r.CommitApprovals(ctx, msg)
	if err != nil {
		return PushResult{Status: "push_failed", Message: fmt.Sprintf("commit approvals: %v", err)}
	}
	headSHA, err := r.Head(ctx)
	if err != nil {
		return PushResult{Status: "push_failed", Message: err.Error()}
	}
	// Resolve the upstream tracking ref ONCE and bind both the history checks
	// and the atomic push CAS lease to that exact immutable SHA.
	oldUpstreamSHA, uerr := r.revParse(ctx, r.Upstream)
	if uerr != nil {
		return PushResult{Status: "push_failed", Message: uerr.Error()}
	}
	outRange := oldUpstreamSHA + ".." + headSHA
	countOut, err := r.git(ctx, "rev-list", "--count", outRange)
	if err != nil {
		return PushResult{Status: "push_failed", Message: err.Error()}
	}
	if strings.TrimSpace(string(countOut)) == "0" {
		return PushResult{Status: "none", Message: "nothing to push"}
	}

	// Strict guard: refuse merge commits or any commit touching files outside approved (or mode changes).
	if hasMerge, err := r.rangeHasMerge(ctx, outRange); err != nil || hasMerge {
		return PushResult{Status: "push_skipped", Message: "unpushed merge commits in dot; not pushing"}
	}
	onlyAp, err := r.rangeTouchesOnlyApproved(ctx, outRange)
	if err != nil || !onlyAp {
		return PushResult{Status: "push_skipped", Message: "dot has unpushed commits besides approvals; push manually"}
	}

	dstRef := "refs/heads/" + r.RemoteRef

	// Atomic compare-and-swap fast-forward push: verify headSHA is a descendant of
	// oldUpstreamSHA first, then push with --force-with-lease=<dstRef>:<oldUpstreamSHA>.
	// Git's server-side CAS rejects the push atomically if the remote branch was
	// rolled back, deleted, or advanced concurrently (no ls-remote TOCTOU window).
	var pushErr error
	if _, ffErr := r.git(ctx, "merge-base", "--is-ancestor", oldUpstreamSHA, headSHA); ffErr == nil {
		_, pushErr = r.git(ctx, "push", "-q", "--no-follow-tags", "--force-with-lease="+dstRef+":"+oldUpstreamSHA, r.Remote, headSHA+":"+dstRef)
		if pushErr == nil {
			return PushResult{Status: "pushed", Message: "pushed approvals"}
		}
	} else {
		pushErr = fmt.Errorf("non-fast-forward: local branch diverged from %s", oldUpstreamSHA[:min(7, len(oldUpstreamSHA))])
	}

	// Retry once on non-fast-forward / stale-lease ONLY if:
	// 1. Local HEAD has not moved concurrently (curHead == headSHA),
	// 2. Remote fast-forwarded from oldUpstreamSHA (no remote rollback/force-push),
	// 3. Remote delta (oldUpstreamSHA..remSHA) has no merges & touches ONLY approved,
	// 4. Local delta against remote (remSHA..curHead) has no merges & touches ONLY approved,
	// 5. Replayed newHead is a strict descendant of remSHA and pushed with atomic CAS lease.
	errStr := pushErr.Error()
	if strings.Contains(errStr, "non-fast-forward") || strings.Contains(errStr, "fetch first") || strings.Contains(errStr, "stale info") || strings.Contains(errStr, "rejected") {
		if _, ferr := r.git(ctx, "fetch", "-q", r.Remote); ferr == nil {
			remSHA, rerr := r.revParse(ctx, r.Upstream)
			curHead, herr := r.Head(ctx)
			if rerr == nil && herr == nil && curHead == headSHA {
				if _, ancErr := r.git(ctx, "merge-base", "--is-ancestor", oldUpstreamSHA, remSHA); ancErr == nil {
					remRange := oldUpstreamSHA + ".." + remSHA
					locRange := remSHA + ".." + curHead
					remMerge, merr := r.rangeHasMerge(ctx, remRange)
					remOnlyAp, aerr := r.rangeTouchesOnlyApproved(ctx, remRange)
					locMerge, lmerr := r.rangeHasMerge(ctx, locRange)
					locOnlyAp, laerr := r.rangeTouchesOnlyApproved(ctx, locRange)
					if merr == nil && aerr == nil && !remMerge && remOnlyAp &&
						lmerr == nil && laerr == nil && !locMerge && locOnlyAp {
						if newHead, serr := r.replayApprovedOnto(ctx, curHead, remSHA); serr == nil {
							retryRange := remSHA + ".." + newHead
							_, ff2 := r.git(ctx, "merge-base", "--is-ancestor", remSHA, newHead)
							rMerge2, m2 := r.rangeHasMerge(ctx, retryRange)
							rOnly2, a2 := r.rangeTouchesOnlyApproved(ctx, retryRange)
							if ff2 == nil && m2 == nil && a2 == nil && !rMerge2 && rOnly2 {
								if _, perr2 := r.git(ctx, "push", "-q", "--no-follow-tags", "--force-with-lease="+dstRef+":"+remSHA, r.Remote, newHead+":"+dstRef); perr2 == nil {
									return PushResult{Status: "pushed", Message: "pushed approvals (merged remote approvals)"}
								}
							}
						}
					}
				}
			}
		}
	}
	if committed {
		return PushResult{Status: "push_failed", Message: fmt.Sprintf("committed locally but push failed: %v", pushErr)}
	}
	return PushResult{Status: "push_failed", Message: fmt.Sprintf("push failed: %v", pushErr)}
}

// --- Deterministic 6-column aurlock/approved data merge ---

type approvalRow struct {
	raw     string
	pkgbase string
	commit  string
	version string
	maint   string
	date    string
	network string
}

func parseApprovalTable(text string) (lines []string, rows map[string]approvalRow, order []string, err error) {
	rows = map[string]approvalRow{}
	sc := bufio.NewScanner(strings.NewReader(text))
	for i := 1; sc.Scan(); i++ {
		raw := sc.Text()
		lines = append(lines, raw)
		body := raw
		if idx := strings.IndexByte(body, '#'); idx >= 0 {
			body = body[:idx]
		}
		f := strings.Fields(body)
		if len(f) == 0 {
			continue
		}
		if len(f) != 6 {
			return nil, nil, nil, fmt.Errorf("line %d: expected 6 fields, got %d", i, len(f))
		}
		row := approvalRow{
			raw: raw, pkgbase: f[0], commit: f[1], version: f[2], maint: f[3], date: f[4], network: f[5],
		}
		if _, dup := rows[row.pkgbase]; !dup {
			order = append(order, row.pkgbase)
		}
		rows[row.pkgbase] = row
	}
	return lines, rows, order, sc.Err()
}

func sameRowMeaning(a, b approvalRow) bool {
	return a.commit == b.commit && a.network == b.network
}

func sameRowExact(a, b approvalRow) bool {
	return a.commit == b.commit && a.version == b.version && a.maint == b.maint && a.date == b.date && a.network == b.network
}

// MergeApprovalsData merges 6-column aurlock/approved files cleanly as data.
//   - Single-side change (add/modify/delete) -> take changed side.
//   - Both sides changed same pkgbase to the same commit AND same network grant -> keep theirs.
//   - Any other dual-side change (different commits, conflicting network grants,
//     delete-vs-modify, add-vs-add with different data) -> fail closed with ErrApprovalConflict.
func MergeApprovalsData(baseText, oursText, theirsText string) (string, error) {
	_, baseRows, _, err := parseApprovalTable(baseText)
	if err != nil {
		return "", fmt.Errorf("parse base approved: %w", err)
	}
	_, ourRows, ourOrder, err := parseApprovalTable(oursText)
	if err != nil {
		return "", fmt.Errorf("parse local approved: %w", err)
	}
	theirLines, theirRows, theirOrder, err := parseApprovalTable(theirsText)
	if err != nil {
		return "", fmt.Errorf("parse target approved: %w", err)
	}

	keys := map[string]bool{}
	for k := range baseRows {
		keys[k] = true
	}
	for k := range ourRows {
		keys[k] = true
	}
	for k := range theirRows {
		keys[k] = true
	}

	// Compute desired final state per pkgbase.
	final := map[string]approvalRow{}
	deleted := map[string]bool{}
	var conflicts []string

	sortedKeys := make([]string, 0, len(keys))
	for k := range keys {
		sortedKeys = append(sortedKeys, k)
	}
	slices.Sort(sortedKeys)

	for _, k := range sortedKeys {
		bRow, inB := baseRows[k]
		oRow, inO := ourRows[k]
		tRow, inT := theirRows[k]

		oChanged := (inB != inO) || (inB && !sameRowExact(bRow, oRow))
		tChanged := (inB != inT) || (inB && !sameRowExact(bRow, tRow))

		switch {
		case !oChanged && !tChanged:
			if inT {
				final[k] = tRow
			}
		case oChanged && !tChanged:
			if inO {
				final[k] = oRow
			} else {
				deleted[k] = true
			}
		case !oChanged && tChanged:
			if inT {
				final[k] = tRow
			} else {
				deleted[k] = true
			}
		default:
			// Both sides changed k!
			if !inO && !inT {
				deleted[k] = true
			} else if inO && inT && sameRowMeaning(oRow, tRow) {
				// Same commit & same network grant (e.g. different approval date): keep target/theirs.
				final[k] = tRow
			} else {
				conflicts = append(conflicts, k)
			}
		}
	}
	if len(conflicts) > 0 {
		return "", fmt.Errorf("%w: %s", ErrApprovalConflict, strings.Join(conflicts, ", "))
	}

	// Render preserving target's comments and line order, updating modified rows
	// in place and appending newly added local rows at the end.
	emitted := map[string]bool{}
	var outLines []string
	for _, raw := range theirLines {
		body := raw
		if idx := strings.IndexByte(body, '#'); idx >= 0 {
			body = body[:idx]
		}
		f := strings.Fields(body)
		if len(f) == 0 {
			outLines = append(outLines, raw)
			continue
		}
		k := f[0]
		if deleted[k] {
			continue
		}
		if row, ok := final[k]; ok {
			outLines = append(outLines, row.raw)
			emitted[k] = true
		}
	}
	// Append any rows added locally (preserving ourOrder, then theirOrder).
	for _, k := range append(ourOrder, theirOrder...) {
		if emitted[k] || deleted[k] {
			continue
		}
		if row, ok := final[k]; ok {
			outLines = append(outLines, row.raw)
			emitted[k] = true
		}
	}
	if len(outLines) == 0 {
		return "", nil
	}
	return strings.Join(outLines, "\n") + "\n", nil
}

// --- Git helpers ---

func (r *Repo) git(ctx context.Context, args ...string) ([]byte, error) {
	return runGit(ctx, r.Root, r.NonInteract, args...)
}

func runGit(ctx context.Context, dir string, nonInteract bool, args ...string) ([]byte, error) {
	full := append([]string{"-C", dir}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	env := append(os.Environ(), "LC_ALL=C")
	if nonInteract {
		env = append(env, "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=true", "GIT_SSH_COMMAND=ssh -o BatchMode=yes")
	}
	cmd.Env = env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return out, fmt.Errorf("git %s: %s", args[0], msg)
	}
	return out, nil
}

func (r *Repo) revParse(ctx context.Context, rev string) (string, error) {
	out, err := r.git(ctx, "rev-parse", rev)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func (r *Repo) isAncestor(ctx context.Context, a, b string) bool {
	_, err := r.git(ctx, "merge-base", "--is-ancestor", a, b)
	return err == nil
}

func (r *Repo) rangeHasMerge(ctx context.Context, revRange string) (bool, error) {
	out, err := r.git(ctx, "rev-list", "--merges", revRange)
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(out)) != "", nil
}

func (r *Repo) rangeTouchesOnlyApproved(ctx context.Context, revRange string) (bool, error) {
	// Inspect every commit individually with NUL-delimited raw mode+path records
	// so neither filenames with whitespace/quotes nor symlink typechanges (120000)
	// can ever slip past the approved-only guard.
	out, err := r.git(ctx, "-c", "core.quotePath=false", "log", "--format=", "--raw", "--no-renames", "-z", revRange)
	if err != nil {
		return false, err
	}
	parts := bytes.Split(out, []byte{0})
	for i := 0; i < len(parts); i++ {
		meta := strings.TrimSpace(string(parts[i]))
		if meta == "" {
			continue
		}
		if !strings.HasPrefix(meta, ":") {
			return false, nil
		}
		// Format: ":<oldMode> <newMode> <oldOID> <newOID> <status>" followed by NUL + path.
		fields := strings.Fields(meta[1:])
		if len(fields) < 5 || i+1 >= len(parts) {
			return false, nil
		}
		oldMode, newMode, status := fields[0], fields[1], fields[4]
		i++
		p := string(parts[i])
		if p != r.ApprovedRel {
			return false, nil
		}
		// Reject typechanges (e.g. regular file <-> symlink 120000) and non-regular modes.
		if status != "M" && status != "A" {
			return false, nil
		}
		if newMode != "100644" && newMode != "100755" {
			return false, nil
		}
		if status == "M" && oldMode != "100644" && oldMode != "100755" {
			return false, nil
		}
	}
	return true, nil
}

func writeFileAtomic(dst string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".approved-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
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
	return os.Rename(tmpPath, dst)
}

func (r *Repo) showFileAt(ctx context.Context, rev, rel string) (string, error) {
	out, err := r.git(ctx, "show", rev+":"+rel)
	if err != nil {
		// Missing approved file in an older commit is treated as empty table.
		if strings.Contains(err.Error(), "does not exist") || strings.Contains(err.Error(), "exists on disk, but not in") || errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	return string(out), nil
}
