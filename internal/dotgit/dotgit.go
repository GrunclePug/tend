// Package dotgit implements tend's safe dotfiles-repository synchronization and
// deterministic 6-column aurlock/approved table merging.
package dotgit

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

var (
	ErrApprovalConflict = errors.New("conflicting aurlock/approved entries require manual resolution")
	ErrDotBlocked       = errors.New("dotfiles repository blocked")
	shaRe               = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// Repo represents a configured dotfiles git checkout.
type Repo struct {
	Root           string
	GitDir         string
	Branch         string
	Upstream       string // e.g. origin/master
	Remote         string // e.g. origin
	RemoteRef      string // e.g. master
	ApprovedRel    string // slash-separated repo-relative path to aurlock approved file (empty if none)
	ArcusConfigRel string // slash-separated repo-relative path to arcus config dir (empty if none)
	Host           string
	NonInteract    bool
}

// Inspection holds read-only dotfiles readiness information for `tend check`.
type Inspection struct {
	Tracked    bool
	Branch     string
	Commit     string
	Dirty      bool
	DirtyFiles []string
	Blocked    string
}

func resolveRepoSubpath(root, path string) string {
	if _, err := os.Lstat(path); err != nil {
		return ""
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return ""
	}
	rel, err := filepath.Rel(root, filepath.Clean(resolved))
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ""
	}
	return filepath.ToSlash(rel)
}

// Discover opens the git checkout at repoPath and, when resolveAurlockApproved
// is true, checks whether <xdgConfig>/aurlock/approved resolves to a regular
// file inside the repository so approval-only merges and pushes can run.
func Discover(ctx context.Context, repoPath, home, xdgConfig, host string, resolveAurlockApproved, nonInteract bool) (*Repo, error) {
	if strings.TrimSpace(repoPath) == "" {
		return nil, fmt.Errorf("%w: dotfiles path is not configured", ErrDotBlocked)
	}
	if xdgConfig == "" {
		xdgConfig = filepath.Join(home, ".config")
	}
	out, err := runGit(ctx, repoPath, nonInteract, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, fmt.Errorf("cannot locate dotfiles git repo at %s: %w", repoPath, err)
	}
	root := strings.TrimSpace(string(out))
	if rootReal, err := filepath.EvalSymlinks(root); err == nil {
		root = rootReal
	}

	var approvedRel string
	if resolveAurlockApproved {
		approvedLink := filepath.Join(xdgConfig, "aurlock", "approved")
		if _, lerr := os.Lstat(approvedLink); lerr == nil {
			resolved, rerr := filepath.EvalSymlinks(approvedLink)
			if rerr != nil {
				return nil, fmt.Errorf("%w: cannot resolve %s: %v", ErrDotBlocked, approvedLink, rerr)
			}
			rel, relErr := filepath.Rel(root, filepath.Clean(resolved))
			if relErr == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				slashRel := filepath.ToSlash(rel)
				// Only treat it as repo-managed approvals when it is tracked by git.
				if _, trackErr := runGit(ctx, root, nonInteract, "ls-files", "--error-unmatch", "--", ":(literal)"+slashRel); trackErr == nil {
					approvedRel = slashRel
				}
			}
		}
	}

	arcusRel := resolveRepoSubpath(root, filepath.Join(xdgConfig, "arcus"))

	r := &Repo{
		Root:           root,
		ApprovedRel:    approvedRel,
		ArcusConfigRel: arcusRel,
		Host:           host,
		NonInteract:    nonInteract,
	}
	if err := r.Preflight(ctx); err != nil {
		return nil, err
	}
	return r, nil
}

// Inspect performs a read-only readiness check on the dotfiles repository
// without modifying the git index or running hooks.
func Inspect(ctx context.Context, repoPath, home, xdgConfig string, resolveAurlockApproved, nonInteract bool) Inspection {
	if strings.TrimSpace(repoPath) == "" {
		return Inspection{}
	}
	if xdgConfig == "" {
		xdgConfig = filepath.Join(home, ".config")
	}
	out, err := runGit(ctx, repoPath, nonInteract, "--no-optional-locks", "rev-parse", "--show-toplevel")
	if err != nil {
		return Inspection{Blocked: fmt.Sprintf("cannot locate dotfiles git repo at %s", repoPath)}
	}
	root := strings.TrimSpace(string(out))
	if rootReal, err := filepath.EvalSymlinks(root); err == nil {
		root = rootReal
	}
	var approvedRel string
	if resolveAurlockApproved {
		if rel := resolveRepoSubpath(root, filepath.Join(xdgConfig, "aurlock", "approved")); rel != "" {
			if _, trackErr := runGit(ctx, root, nonInteract, "--no-optional-locks", "ls-files", "--error-unmatch", "--", ":(literal)"+rel); trackErr == nil {
				approvedRel = rel
			}
		}
	}
	r := &Repo{
		Root:           root,
		ApprovedRel:    approvedRel,
		ArcusConfigRel: resolveRepoSubpath(root, filepath.Join(xdgConfig, "arcus")),
		NonInteract:    nonInteract,
	}
	ins := Inspection{Tracked: true}
	if headOut, herr := runGit(ctx, root, nonInteract, "--no-optional-locks", "rev-parse", "-q", "--verify", "HEAD"); herr == nil {
		ins.Commit = strings.TrimSpace(string(headOut))
	}
	if brOut, berr := runGit(ctx, root, nonInteract, "--no-optional-locks", "symbolic-ref", "--short", "-q", "HEAD"); berr == nil {
		ins.Branch = strings.TrimSpace(string(brOut))
	} else {
		ins.Blocked = "dotfiles repo is not on a branch"
	}
	if gdOut, gerr := runGit(ctx, root, nonInteract, "--no-optional-locks", "rev-parse", "--absolute-git-dir"); gerr == nil {
		gd := strings.TrimSpace(string(gdOut))
		for _, f := range []string{"rebase-merge", "rebase-apply", "MERGE_HEAD", "CHERRY_PICK_HEAD"} {
			if _, serr := os.Stat(filepath.Join(gd, f)); serr == nil {
				ins.Blocked = fmt.Sprintf("git operation in progress (%s)", f)
				break
			}
		}
	}
	dirtyFiles, derr := r.dirtyFiles(ctx, true)
	if derr != nil && ins.Blocked == "" {
		ins.Blocked = derr.Error()
	}
	if len(dirtyFiles) > 0 {
		ins.Dirty = true
		if len(dirtyFiles) > 25 {
			dirtyFiles = dirtyFiles[:25]
		}
		ins.DirtyFiles = dirtyFiles
	}
	return ins
}

// HasTrackedApprovals reports whether this dotfiles checkout tracks aurlock's
// resolved approvals file.
func (r *Repo) HasTrackedApprovals() bool {
	return r != nil && r.ApprovedRel != ""
}

// Preflight verifies the dotfiles repo is on a tracked branch, has no
// rebase/merge in progress, has no dirty tracked files other than the tracked
// approvals file (when configured), and has no merge commits in @{upstream}..HEAD.
func (r *Repo) Preflight(ctx context.Context) error {
	brOut, err := r.git(ctx, "symbolic-ref", "--short", "-q", "HEAD")
	if err != nil {
		return fmt.Errorf("%w: dotfiles repo is not on a branch", ErrDotBlocked)
	}
	r.Branch = strings.TrimSpace(string(brOut))

	upOut, err := r.git(ctx, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}")
	if err != nil {
		return fmt.Errorf("%w: dotfiles branch %q has no upstream", ErrDotBlocked, r.Branch)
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
		return fmt.Errorf("%w: unpushed merge commits in dotfiles repo", ErrDotBlocked)
	}
	return nil
}

func (r *Repo) checkTrackedCleanExceptApproved(ctx context.Context) error {
	other, err := r.dirtyFiles(ctx, false)
	if err != nil {
		return err
	}
	if len(other) > 0 {
		if r.ApprovedRel != "" {
			return fmt.Errorf("%w: uncommitted changes besides approvals: %s", ErrDotBlocked, strings.Join(other, ", "))
		}
		return fmt.Errorf("%w: uncommitted tracked changes: %s", ErrDotBlocked, strings.Join(other, ", "))
	}
	return nil
}

// dirtyFiles returns dirty tracked files (excluding ApprovedRel) plus untracked
// files inside ArcusConfigRel (which arcus reads live).
func (r *Repo) dirtyFiles(ctx context.Context, noOptionalLocks bool) ([]string, error) {
	gitArgs := func(args ...string) ([]byte, error) {
		if noOptionalLocks {
			args = append([]string{"--no-optional-locks"}, args...)
		}
		return r.git(ctx, args...)
	}
	stOut, err := gitArgs("status", "--porcelain=v1", "-z", "--untracked-files=no")
	if err != nil {
		return nil, err
	}
	var other []string
	seen := map[string]bool{}
	add := func(s string) {
		if !seen[s] {
			seen[s] = true
			other = append(other, s)
		}
	}
	entries := strings.Split(string(stOut), "\x00")
	for i := 0; i < len(entries); i++ {
		entry := entries[i]
		if entry == "" {
			continue
		}
		if len(entry) < 4 {
			add(entry)
			continue
		}
		xy := entry[:2]
		path := entry[3:]
		// Renames/copies emit an extra NUL-terminated old path right after.
		if xy[0] == 'R' || xy[0] == 'C' || xy[1] == 'R' || xy[1] == 'C' {
			add(strings.TrimSpace(xy) + " " + path)
			if i+1 < len(entries) {
				i++
			}
			continue
		}
		// Reject typechanges (e.g. regular file -> symlink) even on approvals.
		if xy[0] == 'T' || xy[1] == 'T' {
			add(path + " (typechange)")
			continue
		}
		if r.ApprovedRel == "" || path != r.ApprovedRel {
			add(strings.TrimSpace(xy) + " " + path)
		}
	}
	// Untracked files inside the arcus config subtree would be read live by
	// arcus and violate the pinned commit SHA.
	if r.ArcusConfigRel != "" {
		unOut, uerr := gitArgs("ls-files", "--others", "--exclude-standard", "-z", "--", ":(literal)"+r.ArcusConfigRel)
		if uerr != nil {
			// Fall back without :(literal) if pathspec is a directory.
			unOut, uerr = gitArgs("ls-files", "--others", "--exclude-standard", "-z", "--", r.ArcusConfigRel)
		}
		if uerr != nil {
			return nil, uerr
		}
		for _, p := range strings.Split(string(unOut), "\x00") {
			if p == "" {
				continue
			}
			add("?? " + p)
		}
	}
	return other, nil
}

func (r *Repo) verifyApprovedRegularFile() error {
	if r.ApprovedRel == "" {
		return nil
	}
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

// Head returns the dotfiles repo's current 40-hex HEAD SHA.
func (r *Repo) Head(ctx context.Context) (string, error) {
	out, err := r.git(ctx, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// CommitApprovals commits changes to the tracked approvals file (if dirty).
// Returns true if a new commit was created.
func (r *Repo) CommitApprovals(ctx context.Context, msg string) (bool, error) {
	if r.ApprovedRel == "" {
		return false, nil
	}
	if err := r.verifyApprovedRegularFile(); err != nil {
		return false, err
	}
	litPath := ":(literal)" + r.ApprovedRel
	if _, err := r.git(ctx, "diff", "--quiet", "HEAD", "--", litPath); err == nil {
		return false, nil
	}
	if msg == "" {
		msg = fmt.Sprintf("aurlock: approvals (%s)", r.Host)
	}
	if _, err := r.git(ctx, "add", "--", litPath); err != nil {
		return false, err
	}
	if _, err := r.git(ctx, "commit", "-q", "-m", msg, "--", litPath); err != nil {
		return false, err
	}
	return true, nil
}

// PullInteractive commits local approvals (when tracked) and syncs onto upstream,
// resolving approved-only conflicts deterministically via MergeApprovalsData.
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

// PullPinned performs non-interactive synchronization onto pinnedSHA: fetches
// remote, verifies pinnedSHA is reachable from upstream, commits dirty approved
// first (when tracked), fast-forwards when ancestor, or replays approved-only
// local commits via deterministic data merge.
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

	localRange := targetSHA + ".." + head
	hasMerge, err := r.rangeHasMerge(ctx, localRange)
	if err != nil {
		return "", err
	}
	if hasMerge {
		return "", fmt.Errorf("%w: merge commits in local history", ErrDotBlocked)
	}

	onlyApproved := false
	if r.ApprovedRel != "" {
		onlyApproved, err = r.rangeTouchesOnlyApproved(ctx, localRange)
		if err != nil {
			return "", err
		}
	}
	if !onlyApproved {
		if !allowNonApprovedRebase {
			return "", fmt.Errorf("%w: local dotfiles history diverged from %s", ErrDotBlocked, targetSHA[:7])
		}
		if _, err := r.git(ctx, "rebase", targetSHA); err != nil {
			_, _ = r.git(ctx, "rebase", "--abort")
			return "", fmt.Errorf("%w: rebase onto %s conflicted (aborted cleanly; resolve by hand)", ErrDotBlocked, targetSHA[:7])
		}
		return r.Head(ctx)
	}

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

// PushResult describes dot-push outcome.
type PushResult struct {
	Status    string // none, committed, pushed, push_skipped, push_failed
	Message   string
	PushedSHA string
}

// PushApprovals commits the tracked approvals file (if dirty) and pushes ONLY
// when every unpushed commit is a non-merge commit touching ONLY that regular
// file. Pushes the exact verified commit SHA with an atomic CAS lease.
func (r *Repo) PushApprovals(ctx context.Context, autoApproved bool) PushResult {
	if r.ApprovedRel == "" {
		return PushResult{Status: "none", Message: "no tracked approvals file in dotfiles repo"}
	}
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

	if hasMerge, err := r.rangeHasMerge(ctx, outRange); err != nil || hasMerge {
		return PushResult{Status: "push_skipped", Message: "unpushed merge commits in dotfiles repo; not pushing"}
	}
	onlyAp, err := r.rangeTouchesOnlyApproved(ctx, outRange)
	if err != nil || !onlyAp {
		return PushResult{Status: "push_skipped", Message: "dotfiles repo has unpushed commits besides approvals; push manually"}
	}

	dstRef := "refs/heads/" + r.RemoteRef

	var pushErr error
	if _, ffErr := r.git(ctx, "merge-base", "--is-ancestor", oldUpstreamSHA, headSHA); ffErr == nil {
		_, pushErr = r.git(ctx, "push", "-q", "--no-follow-tags", "--force-with-lease="+dstRef+":"+oldUpstreamSHA, r.Remote, headSHA+":"+dstRef)
		if pushErr == nil {
			return PushResult{Status: "pushed", Message: "pushed approvals", PushedSHA: headSHA}
		}
	} else {
		pushErr = fmt.Errorf("non-fast-forward: local branch diverged from %s", oldUpstreamSHA[:min(7, len(oldUpstreamSHA))])
	}

	const maxPushRetries = 5
	curBase := oldUpstreamSHA
	curTip := headSHA
retryLoop:
	for attempt := 0; attempt < maxPushRetries; attempt++ {
		errStr := pushErr.Error()
		if !strings.Contains(errStr, "non-fast-forward") && !strings.Contains(errStr, "fetch first") && !strings.Contains(errStr, "stale info") && !strings.Contains(errStr, "rejected") {
			break
		}
		if attempt > 0 {
			wait := time.Duration(120*(attempt)+rand.IntN(120)) * time.Millisecond
			select {
			case <-ctx.Done():
				pushErr = ctx.Err()
				break retryLoop
			case <-time.After(wait):
			}
		}
		if _, ferr := r.git(ctx, "fetch", "-q", r.Remote); ferr != nil {
			pushErr = ferr
			break
		}
		remSHA, rerr := r.revParse(ctx, r.Upstream)
		liveHead, herr := r.Head(ctx)
		if rerr != nil || herr != nil || liveHead != curTip {
			break
		}
		if _, ancErr := r.git(ctx, "merge-base", "--is-ancestor", curBase, remSHA); ancErr != nil {
			break
		}
		remRange := curBase + ".." + remSHA
		locRange := remSHA + ".." + liveHead
		remMerge, merr := r.rangeHasMerge(ctx, remRange)
		remOnlyAp, aerr := r.rangeTouchesOnlyApproved(ctx, remRange)
		locMerge, lmerr := r.rangeHasMerge(ctx, locRange)
		locOnlyAp, laerr := r.rangeTouchesOnlyApproved(ctx, locRange)
		if merr != nil || aerr != nil || remMerge || !remOnlyAp ||
			lmerr != nil || laerr != nil || locMerge || !locOnlyAp {
			break
		}
		newHead, serr := r.replayApprovedOnto(ctx, liveHead, remSHA)
		if serr != nil {
			pushErr = serr
			break
		}
		retryRange := remSHA + ".." + newHead
		_, ff2 := r.git(ctx, "merge-base", "--is-ancestor", remSHA, newHead)
		rMerge2, m2 := r.rangeHasMerge(ctx, retryRange)
		rOnly2, a2 := r.rangeTouchesOnlyApproved(ctx, retryRange)
		if ff2 != nil || m2 != nil || a2 != nil || rMerge2 || !rOnly2 {
			break
		}
		curBase = remSHA
		curTip = newHead
		if _, perr2 := r.git(ctx, "push", "-q", "--no-follow-tags", "--force-with-lease="+dstRef+":"+remSHA, r.Remote, newHead+":"+dstRef); perr2 == nil {
			return PushResult{Status: "pushed", Message: "pushed approvals (merged remote approvals)", PushedSHA: newHead}
		} else {
			pushErr = perr2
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
			if !inO && !inT {
				deleted[k] = true
			} else if inO && inT && sameRowMeaning(oRow, tRow) {
				final[k] = tRow
			} else {
				conflicts = append(conflicts, k)
			}
		}
	}
	if len(conflicts) > 0 {
		return "", fmt.Errorf("%w: %s", ErrApprovalConflict, strings.Join(conflicts, ", "))
	}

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
	if r.ApprovedRel == "" {
		return false, nil
	}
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
		if strings.Contains(err.Error(), "does not exist") || strings.Contains(err.Error(), "exists on disk, but not in") || errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	return string(out), nil
}
