package dotgit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const testApprovedRel = "modules/aurlock/approved"

func TestMergeApprovalsData(t *testing.T) {
	base := "# header comment\nfoo 1111111111111111111111111111111111111111 1.0-1 alice 2026-01-01 offline\nbar 2222222222222222222222222222222222222222 2.0-1 bob 2026-01-01 offline\n"

	ours := "# header comment\nfoo aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa 1.1-1 alice 2026-02-01 offline\nbar 2222222222222222222222222222222222222222 2.0-1 bob 2026-01-01 offline\nbaz 3333333333333333333333333333333333333333 3.0-1 carol 2026-02-01 offline\n"
	theirs := "# header comment\nfoo 1111111111111111111111111111111111111111 1.0-1 alice 2026-01-01 offline\nbar bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb 2.1-1 bob 2026-02-02 offline\n"
	merged, err := MergeApprovalsData(base, ours, theirs)
	if err != nil {
		t.Fatalf("disjoint merge failed: %v", err)
	}
	for _, want := range []string{"foo aaaaaaaa", "bar bbbbbbbb", "baz 33333333"} {
		if !strings.Contains(merged, want) {
			t.Errorf("merged missing %q:\n%s", want, merged)
		}
	}

	oursSame := "# header comment\nfoo aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa 1.1-1 alice 2026-02-01 offline\nbar 2222222222222222222222222222222222222222 2.0-1 bob 2026-01-01 offline\n"
	theirsSame := "# header comment\nfoo aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa 1.1-1 alice 2026-02-02 offline\nbar 2222222222222222222222222222222222222222 2.0-1 bob 2026-01-01 offline\n"
	merged, err = MergeApprovalsData(base, oursSame, theirsSame)
	if err != nil {
		t.Fatalf("identical-meaning merge failed: %v", err)
	}
	if merged != theirsSame {
		t.Errorf("expected convergence to theirs:\ngot:\n%s\nwant:\n%s", merged, theirsSame)
	}

	oursDiffCommit := "# header comment\nfoo aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa 1.1-1 alice 2026-02-01 offline\nbar 2222222222222222222222222222222222222222 2.0-1 bob 2026-01-01 offline\n"
	theirsDiffCommit := "# header comment\nfoo cccccccccccccccccccccccccccccccccccccccc 1.2-1 alice 2026-02-02 offline\nbar 2222222222222222222222222222222222222222 2.0-1 bob 2026-01-01 offline\n"
	if _, err := MergeApprovalsData(base, oursDiffCommit, theirsDiffCommit); !errors.Is(err, ErrApprovalConflict) {
		t.Fatalf("expected ErrApprovalConflict for different commits, got %v", err)
	}

	theirsOnline := "# header comment\nfoo aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa 1.1-1 alice 2026-02-02 online\nbar 2222222222222222222222222222222222222222 2.0-1 bob 2026-01-01 offline\n"
	if _, err := MergeApprovalsData(base, oursSame, theirsOnline); !errors.Is(err, ErrApprovalConflict) {
		t.Fatalf("expected ErrApprovalConflict for offline vs online grant, got %v", err)
	}

	oursDeleted := "# header comment\nbar 2222222222222222222222222222222222222222 2.0-1 bob 2026-01-01 offline\n"
	if _, err := MergeApprovalsData(base, oursDeleted, theirsSame); !errors.Is(err, ErrApprovalConflict) {
		t.Fatalf("expected ErrApprovalConflict for delete vs modify, got %v", err)
	}
}

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		"LC_ALL=C",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func setupDotFixture(t *testing.T) (remoteDir, cloneA, cloneB, homeA string) {
	t.Helper()
	base := t.TempDir()
	remoteDir = filepath.Join(base, "remote.git")
	if err := os.MkdirAll(remoteDir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, remoteDir, "init", "--bare", "-b", "master")

	cloneA = filepath.Join(base, "dot-a")
	gitRun(t, base, "clone", remoteDir, cloneA)
	gitRun(t, cloneA, "checkout", "-b", "master")
	gitRun(t, cloneA, "config", "user.name", "Test")
	gitRun(t, cloneA, "config", "user.email", "test@example.com")

	apPath := filepath.Join(cloneA, filepath.FromSlash(testApprovedRel))
	if err := os.MkdirAll(filepath.Dir(apPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(apPath, []byte("foo 1111111111111111111111111111111111111111 1.0-1 alice 2026-01-01 offline\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cloneA, "README.md"), []byte("dot\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, cloneA, "add", ".")
	gitRun(t, cloneA, "commit", "-m", "initial")
	gitRun(t, cloneA, "push", "-u", "origin", "master")

	cloneB = filepath.Join(base, "dot-b")
	gitRun(t, base, "clone", remoteDir, cloneB)
	gitRun(t, cloneB, "config", "user.name", "Test")
	gitRun(t, cloneB, "config", "user.email", "test@example.com")

	homeA = filepath.Join(base, "home-a")
	if err := os.MkdirAll(filepath.Join(homeA, ".config", "aurlock"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(apPath, filepath.Join(homeA, ".config", "aurlock", "approved")); err != nil {
		t.Fatal(err)
	}
	return remoteDir, cloneA, cloneB, homeA
}

func TestDotGitPullPinnedAndPushGuards(t *testing.T) {
	ctx := context.Background()
	remote, cloneA, cloneB, homeA := setupDotFixture(t)

	// 1. Discover dynamically resolves tracked approved path inside configured repo.
	repo, err := Discover(ctx, cloneA, homeA, filepath.Join(homeA, ".config"), "host-a", true, true)
	if err != nil {
		t.Fatalf("Discover failed: %v", err)
	}
	if repo.ApprovedRel != testApprovedRel {
		t.Fatalf("ApprovedRel = %q, want %q", repo.ApprovedRel, testApprovedRel)
	}

	// 2. Clone B pushes a new commit; Clone A has a local approval edit -> PullPinned replays approval.
	manifestB := filepath.Join(cloneB, "README.md")
	_ = os.WriteFile(manifestB, []byte("dot v2\n"), 0o644)
	gitRun(t, cloneB, "add", ".")
	gitRun(t, cloneB, "commit", "-m", "update readme")
	gitRun(t, cloneB, "push")
	pinnedSHA := gitRun(t, cloneB, "rev-parse", "HEAD")

	apA := filepath.Join(cloneA, filepath.FromSlash(testApprovedRel))
	_ = os.WriteFile(apA, []byte("foo 1111111111111111111111111111111111111111 1.0-1 alice 2026-01-01 offline\nbar 2222222222222222222222222222222222222222 2.0-1 bob 2026-02-01 offline\n"), 0o644)

	head, err := repo.PullPinned(ctx, pinnedSHA)
	if err != nil {
		t.Fatalf("PullPinned with local approval failed: %v", err)
	}
	if head == pinnedSHA {
		t.Fatalf("expected replayed local approval commit atop %s", pinnedSHA)
	}

	// 3. Clone B pushes a different approval concurrently -> Clone A PushApprovals retries via data merge.
	apB := filepath.Join(cloneB, filepath.FromSlash(testApprovedRel))
	_ = os.WriteFile(apB, []byte("foo 1111111111111111111111111111111111111111 1.0-1 alice 2026-01-01 offline\nbaz 3333333333333333333333333333333333333333 3.0-1 carol 2026-02-01 offline\n"), 0o644)
	gitRun(t, cloneB, "add", ".")
	gitRun(t, cloneB, "commit", "-m", "aurlock: approvals (host-b)")
	gitRun(t, cloneB, "push")

	pres := repo.PushApprovals(ctx, false)
	if pres.Status != "pushed" {
		t.Fatalf("PushApprovals retry = %+v, want pushed", pres)
	}
	mergedText, _ := os.ReadFile(apA)
	if !strings.Contains(string(mergedText), "bar 2222") || !strings.Contains(string(mergedText), "baz 3333") {
		t.Fatalf("expected both bar and baz after push retry merge:\n%s", mergedText)
	}

	// 4. Push guard refuses when a non-approved local commit exists.
	_ = os.WriteFile(filepath.Join(cloneA, "README.md"), []byte("unpushed local edit\n"), 0o644)
	gitRun(t, cloneA, "add", ".")
	gitRun(t, cloneA, "commit", "-m", "local readme edit")
	pres2 := repo.PushApprovals(ctx, false)
	if pres2.Status != "push_skipped" {
		t.Fatalf("expected push_skipped for non-approved commit, got %+v", pres2)
	}

	// 5. Push retry refuses to clobber unrelated tracked edits made during a run.
	gitRun(t, cloneA, "reset", "--hard", "origin/master")
	gitRun(t, cloneB, "pull", "--ff-only")
	_ = os.WriteFile(apA, []byte("foo 1111111111111111111111111111111111111111 1.0-1 alice 2026-01-01 offline\nqux 4444444444444444444444444444444444444444 4.0-1 dave 2026-02-01 offline\n"), 0o644)
	_ = os.WriteFile(apB, []byte("foo 1111111111111111111111111111111111111111 1.0-1 alice 2026-01-01 offline\nquux 5555555555555555555555555555555555555555 5.0-1 eve 2026-02-01 offline\n"), 0o644)
	gitRun(t, cloneB, "add", ".")
	gitRun(t, cloneB, "commit", "-m", "aurlock: approvals (host-b 2)")
	gitRun(t, cloneB, "push")
	readmeA := filepath.Join(cloneA, "README.md")
	_ = os.WriteFile(readmeA, []byte("unsaved user work!\n"), 0o644)
	presConcurrent := repo.PushApprovals(ctx, false)
	if presConcurrent.Status == "pushed" {
		t.Fatalf("expected push retry to refuse resetting over concurrent tracked edits, got %+v", presConcurrent)
	}
	stillThere, _ := os.ReadFile(readmeA)
	if string(stillThere) != "unsaved user work!\n" {
		t.Fatalf("concurrent tracked edit was destroyed! got %q", string(stillThere))
	}

	// 5b. Push refuses to undo an upstream rollback.
	gitRun(t, cloneA, "checkout", "--", "README.md")
	gitRun(t, cloneA, "reset", "--hard", "origin/master")
	gitRun(t, cloneB, "pull", "--ff-only")
	_ = os.WriteFile(filepath.Join(cloneB, "README.md"), []byte("shared commit\n"), 0o644)
	gitRun(t, cloneB, "add", ".")
	gitRun(t, cloneB, "commit", "-m", "shared commit")
	gitRun(t, cloneB, "push")
	gitRun(t, cloneA, "pull", "--ff-only")
	rolledBackTip := gitRun(t, cloneB, "rev-parse", "HEAD~1")
	gitRun(t, cloneB, "reset", "--hard", "HEAD~1")
	gitRun(t, cloneB, "push", "--force")
	_ = os.WriteFile(apA, []byte("foo 1111111111111111111111111111111111111111 1.0-1 alice 2026-01-01 offline\nrb 8888888888888888888888888888888888888888 8.0-1 heidi 2026-02-01 offline\n"), 0o644)
	presRB := repo.PushApprovals(ctx, false)
	if presRB.Status == "pushed" {
		t.Fatalf("expected push to refuse undoing upstream rollback, got %+v", presRB)
	}
	remoteNow := gitRun(t, remote, "rev-parse", "refs/heads/master")
	if remoteNow != rolledBackTip {
		t.Fatalf("remote tip changed from %s to %s", rolledBackTip, remoteNow)
	}

	// 6. Approved symlink outside repo yields pull-only repo (HasTrackedApprovals == false) without error.
	gitRun(t, cloneA, "reset", "--hard", "origin/master")
	outside := filepath.Join(homeA, "external-approved")
	_ = os.WriteFile(outside, []byte(""), 0o644)
	_ = os.Remove(filepath.Join(homeA, ".config", "aurlock", "approved"))
	_ = os.Symlink(outside, filepath.Join(homeA, ".config", "aurlock", "approved"))
	pullOnly, err := Discover(ctx, cloneA, homeA, filepath.Join(homeA, ".config"), "host-a", true, true)
	if err != nil {
		t.Fatalf("Discover pull-only failed: %v", err)
	}
	if pullOnly.HasTrackedApprovals() {
		t.Fatalf("expected HasTrackedApprovals=false for outside symlink, got %q", pullOnly.ApprovedRel)
	}
	if res := pullOnly.PushApprovals(ctx, false); res.Status != "none" {
		t.Fatalf("pull-only PushApprovals = %+v, want none", res)
	}
}

func TestInspectArcusUntrackedAndConcurrentPushRetries(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	remote := filepath.Join(tmp, "remote.git")
	gitRun(t, tmp, "init", "--bare", "-b", "master", remote)

	seed := filepath.Join(tmp, "seed")
	gitRun(t, tmp, "clone", remote, seed)
	gitRun(t, seed, "config", "user.name", "Tester")
	gitRun(t, seed, "config", "user.email", "t@example.com")
	apRel := filepath.Join("config", "arcus", "modules", "aurlock", "home", ".config", "aurlock", "approved")
	if err := os.MkdirAll(filepath.Dir(filepath.Join(seed, apRel)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, apRel), []byte("base 1111111111111111111111111111111111111111 1.0-1 a 2026-01-01 offline\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, seed, "add", ".")
	gitRun(t, seed, "commit", "-m", "init")
	gitRun(t, seed, "push", "-u", "origin", "master")

	// Set up 4 parallel host clones.
	type hostClone struct {
		dir  string
		home string
		repo *Repo
	}
	clones := make([]hostClone, 4)
	for i := range clones {
		dir := filepath.Join(tmp, fmt.Sprintf("clone-%d", i))
		home := filepath.Join(tmp, fmt.Sprintf("home-%d", i))
		gitRun(t, tmp, "clone", remote, dir)
		gitRun(t, dir, "config", "user.name", fmt.Sprintf("Host%d", i))
		gitRun(t, dir, "config", "user.email", fmt.Sprintf("h%d@example.com", i))
		_ = os.MkdirAll(filepath.Join(home, ".config", "aurlock"), 0o755)
		_ = os.Symlink(filepath.Join(dir, apRel), filepath.Join(home, ".config", "aurlock", "approved"))
		_ = os.Symlink(filepath.Join(dir, "config", "arcus"), filepath.Join(home, ".config", "arcus"))
		r, err := Discover(ctx, dir, home, filepath.Join(home, ".config"), fmt.Sprintf("host-%d", i), true, true)
		if err != nil {
			t.Fatalf("Discover clone %d: %v", i, err)
		}
		clones[i] = hostClone{dir: dir, home: home, repo: r}
	}

	// 1. Inspect ignores unrelated scratch file, flags untracked file inside config/arcus/.
	scratch := filepath.Join(clones[0].dir, "notes.tmp")
	_ = os.WriteFile(scratch, []byte("scratch\n"), 0o644)
	ins := Inspect(ctx, clones[0].dir, clones[0].home, filepath.Join(clones[0].home, ".config"), true, true)
	if !ins.Tracked || ins.Dirty {
		t.Fatalf("unrelated scratch file should not mark dirty: %+v", ins)
	}
	untrackedArcus := filepath.Join(clones[0].dir, "config", "arcus", "stray.toml")
	_ = os.WriteFile(untrackedArcus, []byte("x\n"), 0o644)
	ins = Inspect(ctx, clones[0].dir, clones[0].home, filepath.Join(clones[0].home, ".config"), true, true)
	if !ins.Dirty || len(ins.DirtyFiles) != 1 || !strings.Contains(ins.DirtyFiles[0], "config/arcus/stray.toml") {
		t.Fatalf("expected untracked config/arcus file in DirtyFiles, got %+v", ins)
	}
	_ = os.Remove(untrackedArcus)
	_ = os.Remove(scratch)

	// 2. Four hosts append distinct clean approvals and push concurrently via CAS retries.
	errs := make(chan error, len(clones))
	for i, c := range clones {
		apFile := filepath.Join(c.dir, apRel)
		sha := strings.Repeat(fmt.Sprintf("%x", i+2), 40)
		line := fmt.Sprintf("pkg%d %s 1.%d-1 m%d 2026-02-01 offline\n", i, sha, i, i)
		cur, _ := os.ReadFile(apFile)
		_ = os.WriteFile(apFile, append(cur, []byte(line)...), 0o644)
		go func(idx int, r *Repo) {
			res := r.PushApprovals(ctx, true)
			if res.Status != "pushed" || len(res.PushedSHA) != 40 {
				errs <- fmt.Errorf("host %d push failed: %+v", idx, res)
				return
			}
			errs <- nil
		}(i, c.repo)
	}
	for range clones {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}

	// Verify all 4 entries merged cleanly on remote master.
	gitRun(t, seed, "pull", "--ff-only")
	merged, err := os.ReadFile(filepath.Join(seed, apRel))
	if err != nil {
		t.Fatal(err)
	}
	for i := range clones {
		want := fmt.Sprintf("pkg%d ", i)
		if !strings.Contains(string(merged), want) {
			t.Fatalf("merged approvals missing %q:\n%s", want, string(merged))
		}
	}
}
