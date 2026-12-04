package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/grunclepug/tend/internal/dotgit"
	"github.com/grunclepug/tend/internal/report"
)

type fakeFixture struct {
	t         *testing.T
	base      string
	binDir    string
	homeDir   string
	remoteDir string
	dotDir    string
	logFile   string
	headSHA   string
}

func newFakeFixture(t *testing.T, backend string) *fakeFixture {
	t.Helper()
	base := t.TempDir()
	binDir := filepath.Join(base, "bin")
	homeDir := filepath.Join(base, "home")
	remoteDir := filepath.Join(base, "remote.git")
	dotDir := filepath.Join(base, "dot")
	logFile := filepath.Join(base, "calls.log")
	for _, d := range []string{binDir, filepath.Join(homeDir, ".config", "aurlock"), remoteDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	gitRun := func(dir string, args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
			"LC_ALL=C",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	gitRun(remoteDir, "init", "--bare", "-b", "master")
	gitRun(base, "clone", remoteDir, dotDir)
	gitRun(dotDir, "checkout", "-b", "master")
	gitRun(dotDir, "config", "user.name", "Test")
	gitRun(dotDir, "config", "user.email", "test@example.com")
	apPath := filepath.Join(dotDir, filepath.FromSlash(dotgit.CanonicalApprovedRel))
	_ = os.MkdirAll(filepath.Dir(apPath), 0o755)
	_ = os.WriteFile(apPath, []byte("foo 1111111111111111111111111111111111111111 1.0-1 alice 2026-01-01 offline\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(dotDir, "config", "arcus"), 0o755)
	_ = os.WriteFile(filepath.Join(dotDir, "config", "arcus", "README.md"), []byte("dot\n"), 0o644)
	gitRun(dotDir, "add", ".")
	gitRun(dotDir, "commit", "-m", "initial")
	gitRun(dotDir, "push", "-u", "origin", "master")
	headSHA := gitRun(dotDir, "rev-parse", "HEAD")

	_ = os.Symlink(filepath.Join(dotDir, "config", "arcus"), filepath.Join(homeDir, ".config", "arcus"))
	_ = os.Symlink(apPath, filepath.Join(homeDir, ".config", "aurlock", "approved"))

	f := &fakeFixture{
		t:         t,
		base:      base,
		binDir:    binDir,
		homeDir:   homeDir,
		remoteDir: remoteDir,
		dotDir:    dotDir,
		logFile:   logFile,
		headSHA:   headSHA,
	}

	// Install git wrapper pointing to real git so isolated PATH finds git.
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal("git required for tests")
	}
	f.writeBin("git", `exec `+realGit+` "$@"`)
	f.writeBin("uname", `echo "6.18.0-arch1-1"`)
	f.writeBin("sudo", `echo "sudo $*" >> `+logFile+`; exit 0`)
	f.writeBin("rustup", `echo "rustup $*" >> `+logFile+`; exit 0`)
	f.writeBin("claude", `echo "claude $*" >> `+logFile+`; exit 0`)
	f.writeBin("arcus", `echo "arcus $*" >> `+logFile+`
if [ "$1" = "apply" ] && [ "$2" = "-n" ]; then
  echo '{"plan_hash":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","requires_interactive":false,"steps":[]}'
  exit 0
fi
exit 0`)

	if backend == "pacman" {
		f.writeBin("pacman", `echo "pacman $*" >> `+logFile+`; if [ "$1" = "-Qu" ]; then exit 1; fi; exit 0`)
		f.writeBin("checkupdates", `printf 'ripgrep 14.1.0-1 -> 14.1.1-1\n'`)
		f.writeBin("aurlock", `echo "aurlock $*" >> `+logFile+`
if [ "$1" = "outdated" ]; then
  echo '{"schema_version":1,"packages":[{"pkgbase":"foo","names":["foo"],"installed_version":"1.0-1","aur_version":"1.1-1","installed_commit":"1111111111111111111111111111111111111111","aur_commit":"2222222222222222222222222222222222222222","approved":false,"clean_bump":true}]}'
  exit 0
fi
if [ "$1" = "upgrade" ]; then
  echo '{"schema_version":1,"upgraded":[],"auto_approved":[],"needs_approval":[{"pkgbase":"foo","names":["foo"],"old_version":"1.0-1","new_version":"1.1-1","commit":"2222222222222222222222222222222222222222","clean_bump":false}],"up_to_date":[],"failed":[]}'
  exit 0
fi
exit 0`)
	} else {
		f.writeBin("apt-get", `echo "apt-get $*" >> `+logFile+`
if [ "$1" = "-s" ]; then
  echo 'Inst curl [8.10.0-1] (8.10.1-1 Debian:13/stable [amd64])'
fi
exit 0`)
	}

	// Put ONLY binDir + minimal /usr/bin? Wait: use binDir alone plus real sh/printf so real pacman/apt-get on host don't bleed in!
	t.Setenv("PATH", binDir)
	t.Setenv("HOME", homeDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(homeDir, ".config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(homeDir, ".local", "state"))
	return f
}

func (f *fakeFixture) writeBin(name, body string) {
	f.t.Helper()
	p := filepath.Join(f.binDir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeFixture) run(args ...string) (int, string, string) {
	var out, errBuf bytes.Buffer
	code := Run(context.Background(), Env{
		Args:           args,
		Stdin:          strings.NewReader(""),
		Stdout:         &out,
		Stderr:         &errBuf,
		TTY:            false,
		Version:        "0.1.0",
		TendBin:        "/usr/local/bin/tend",
		Hostname:       func() (string, error) { return "testbox", nil },
		InsideT3Cgroup: func() bool { return false },
	})
	return code, out.String(), errBuf.String()
}

func (f *fakeFixture) calls() string {
	data, _ := os.ReadFile(f.logFile)
	return string(data)
}

func TestArchFullNonInteractivePipelineOrderAndOutputs(t *testing.T) {
	f := newFakeFixture(t, "pacman")
	code, stdout, stderr := f.run("run", "--non-interactive", "--json", "--run-id", "job-42", "--dot-rev", f.headSHA)
	if code != 0 {
		t.Fatalf("code=%d, stderr=%s\nstdout=%s", code, stderr, stdout)
	}

	var rep report.RunReport
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		t.Fatalf("unmarshal report: %v\nstdout=%s", err, stdout)
	}
	if rep.Status != "completed" || rep.RunID != "job-42" || rep.OSBackend != "pacman" {
		t.Fatalf("unexpected report header: %+v", rep)
	}
	if len(rep.NeedsApproval) != 1 || rep.NeedsApproval[0].PkgBase != "foo" {
		t.Fatalf("expected 1 needs_approval for foo, got %+v", rep.NeedsApproval)
	}

	// Verify stage ordering in actual execution log:
	// sudo probe -> pacman-upgrade -> rustup -> claude -> arcus -> AUR .probe -> aurlock!
	calls := f.calls()
	idxPac := strings.Index(calls, "-op pacman-upgrade")
	idxRust := strings.Index(calls, "rustup update stable")
	idxClaude := strings.Index(calls, "claude update")
	idxArcus := strings.Index(calls, "arcus apply -n -json")
	idxAURProbe := strings.Index(calls, "-k -n /usr/local/bin/tend exec-system -proto 1 -op pacman-install-aur -- .probe")
	idxAurlock := strings.Index(calls, "aurlock upgrade --json --non-interactive --tend-helper")
	if !(idxPac >= 0 && idxPac < idxRust && idxRust < idxClaude && idxClaude < idxArcus && idxArcus < idxAURProbe && idxAURProbe < idxAurlock) {
		t.Fatalf("wrong stage order in calls:\n%s", calls)
	}

	// Verify tend check --json --run-id job-42 recovers the completed run!
	cCode, cOut, cErr := f.run("check", "--json", "--probe-sudo", "--run-id", "job-42")
	if cCode != 0 {
		t.Fatalf("check failed: %d %s", cCode, cErr)
	}
	var chk report.CheckReport
	if err := json.Unmarshal([]byte(cOut), &chk); err != nil {
		t.Fatalf("unmarshal check: %v", err)
	}
	if chk.PackagesCount != 1 || len(chk.AUROutdated) != 1 || chk.RunState == nil || chk.RunState.RunID != "job-42" || chk.SudoReady == nil || !*chk.SudoReady {
		t.Fatalf("unexpected check report: %+v", chk)
	}
}

func TestStage2FailureSkips3Through6ButRuns7And8(t *testing.T) {
	f := newFakeFixture(t, "pacman")
	f.writeBin("sudo", `echo "sudo $*" >> `+f.logFile+`
for a in "$@"; do
  if [ "$a" = "pacman-upgrade" ]; then
    echo "pacman failed" >&2
    exit 1
  fi
done
exit 0`)

	code, stdout, _ := f.run("run", "--non-interactive", "--json", "--dot-rev", f.headSHA)
	if code == 0 {
		t.Fatal("expected non-zero exit when Stage 2 fails")
	}
	var rep report.RunReport
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if rep.Status != "failed" {
		t.Fatalf("status=%q, want failed", rep.Status)
	}
	byStage := map[string]report.Outcome{}
	for _, s := range rep.Stages {
		byStage[s.Stage] = s.Outcome
	}
	for _, skipped := range []string{"rustup", "tools", "arcus", "aurlock"} {
		if byStage[skipped] != report.OutcomeSkipped {
			t.Errorf("stage %s = %s, want skipped", skipped, byStage[skipped])
		}
	}
	if byStage["dot-push"] == report.OutcomeSkipped || byStage["post-checks"] == report.OutcomeSkipped {
		t.Errorf("expected dot-push and post-checks to run even after Stage 2 failure: %+v", byStage)
	}
}

func TestSkipPackagesBlocksAurlockWhenPacmanQuNonEmpty(t *testing.T) {
	f := newFakeFixture(t, "pacman")
	f.writeBin("pacman", `if [ "$1" = "-Qu" ]; then echo "glibc 2.40-1 -> 2.41-1"; exit 0; fi; exit 0`)

	code, stdout, _ := f.run("run", "--non-interactive", "--json", "--skip", "packages", "--dot-rev", f.headSHA)
	if code != 0 {
		t.Fatalf("unexpected exit %d: %s", code, stdout)
	}
	var rep report.RunReport
	_ = json.Unmarshal([]byte(stdout), &rep)
	var aurOutcome report.Outcome
	for _, s := range rep.Stages {
		if s.Stage == "aurlock" {
			aurOutcome = s.Outcome
		}
	}
	if aurOutcome != report.OutcomeBlocked {
		t.Fatalf("aurlock outcome = %s, want blocked on pending pacman -Qu", aurOutcome)
	}
}

func TestArcusPlanHashMismatchBecomesNeedsReview(t *testing.T) {
	f := newFakeFixture(t, "apt")
	f.writeBin("arcus", `echo "arcus $*" >> `+f.logFile+`
if [ "$1" = "apply" ] && [ "$2" = "-n" ]; then
  echo '{"plan_hash":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","requires_interactive":false,"steps":[{"stage_name":"files","description":"deploy"}]}'
  exit 0
fi
exit 0`)

	code, stdout, _ := f.run("run", "--non-interactive", "--json", "--dot-rev", f.headSHA, "--plan-hash", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	if code != 0 {
		t.Fatalf("expected exit 0 on plan-hash needs_review, got %d: %s", code, stdout)
	}
	var rep report.RunReport
	_ = json.Unmarshal([]byte(stdout), &rep)
	var arcusOutcome report.Outcome
	for _, s := range rep.Stages {
		if s.Stage == "arcus" {
			arcusOutcome = s.Outcome
		}
	}
	if arcusOutcome != report.OutcomeNeedsReview {
		t.Fatalf("arcus outcome = %s, want needs_review", arcusOutcome)
	}
	if strings.Contains(f.calls(), "-non-interactive") {
		t.Fatalf("arcus apply -non-interactive should NOT run on plan-hash mismatch:\n%s", f.calls())
	}
}

func TestApproveAURPartialUpgradeGuardAndPushWhenSudoMissing(t *testing.T) {
	f := newFakeFixture(t, "pacman")
	commit := "2222222222222222222222222222222222222222"

	// 1. Partial-upgrade guard blocks BEFORE mutating approved when pacman -Qu has updates.
	f.writeBin("pacman", `if [ "$1" = "-Qu" ]; then echo "linux 6.18-1 -> 6.19-1"; exit 0; fi; exit 0`)
	code, stdout, _ := f.run("approve-aur", "--install", "--json", "--", "foo", commit)
	if code == 0 || !strings.Contains(stdout, `"status": "blocked"`) {
		t.Fatalf("expected blocked on pacman -Qu, got code=%d out=%s", code, stdout)
	}

	// 2. When pacman -Qu is clean but sudo probe fails (host lacks AUR sudoers),
	// approval is still recorded & pushed while install_state reports blocked!
	f.writeBin("pacman", `if [ "$1" = "-Qu" ]; then exit 1; fi; exit 0`)
	f.writeBin("sudo", `echo "sudo: a password is required" >&2; exit 1`)
	apFile := filepath.Join(f.dotDir, filepath.FromSlash(dotgit.CanonicalApprovedRel))
	f.writeBin("aurlock", `if [ "$1" = "approve" ]; then
  echo "foo 2222222222222222222222222222222222222222 1.1-1 alice 2026-02-01 offline" > `+apFile+`
  echo '{"schema_version":1,"pkgbase":"foo","commit":"2222222222222222222222222222222222222222"}'
  exit 0
fi
exit 0`)

	code, stdout, _ = f.run("approve-aur", "--install", "--json", "--", "foo", commit)
	if code != 0 {
		t.Fatalf("expected exit 0 when approval recorded+pushed and install blocked, got %d: %s", code, stdout)
	}
	var apRep approveAURReport
	if err := json.Unmarshal([]byte(stdout), &apRep); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !apRep.Approved || apRep.InstallState != "blocked" || apRep.Approvals.Status != "pushed" {
		t.Fatalf("unexpected approveAURReport: %+v", apRep)
	}
}

func TestRestartT3RefusesInsideCgroup(t *testing.T) {
	_ = newFakeFixture(t, "pacman")
	var out, errBuf bytes.Buffer
	code := Run(context.Background(), Env{
		Args:           []string{"restart-t3", "--json"},
		Stdout:         &out,
		Stderr:         &errBuf,
		InsideT3Cgroup: func() bool { return true },
	})
	if code == 0 || !strings.Contains(out.String(), "inside t3code.service") {
		t.Fatalf("expected refusal inside t3code.service, got code=%d out=%s", code, out.String())
	}
}

type epipeWriter struct{}

func (epipeWriter) Write([]byte) (int, error) {
	return 0, syscall.EPIPE
}

func TestSafeWriterAbsorbsEPIPE(t *testing.T) {
	sw := newSafeWriter(epipeWriter{})
	if n, err := sw.Write([]byte("hello")); err != nil || n != 5 {
		t.Fatalf("expected EPIPE absorbed, got n=%d err=%v", n, err)
	}
	// Non-EPIPE errors still propagate.
	errOther := errors.New("disk full")
	sw2 := newSafeWriter(errWriter{errOther})
	if _, err := sw2.Write([]byte("x")); !errors.Is(err, errOther) {
		t.Fatalf("expected disk full error, got %v", err)
	}
}

type errWriter struct{ err error }

func (e errWriter) Write([]byte) (int, error) { return 0, e.err }

func TestRunCapturedIgnoresWaitDelayOnExitZero(t *testing.T) {
	r := &runner{waitDelay: 150 * time.Millisecond}
	stdout, _, err := r.runCapturedUncancellable(nil, "/bin/sh", []string{"-c", "echo ok; (sleep 5) >/dev/null 2>&1 & (sleep 5) & exit 0"})
	if err != nil {
		t.Fatalf("expected nil error when child exits 0 despite leaked stdout FD, got: %v", err)
	}
	if strings.TrimSpace(stdout) != "ok" {
		t.Fatalf("stdout = %q, want ok", stdout)
	}
}

func TestPacmanQuErrorBlocksInsteadOfNoUpdates(t *testing.T) {
	f := newFakeFixture(t, "pacman")
	f.writeBin("pacman", `if [ "$1" = "-Qu" ]; then echo "error: unable to lock database" >&2; exit 1; fi; exit 0`)
	code, stdout, _ := f.run("run", "--non-interactive", "--json", "--skip", "packages", "--dot-rev", f.headSHA)
	if code != 0 {
		t.Fatalf("unexpected exit %d: %s", code, stdout)
	}
	var rep report.RunReport
	_ = json.Unmarshal([]byte(stdout), &rep)
	var aurOutcome report.Outcome
	for _, s := range rep.Stages {
		if s.Stage == "aurlock" {
			aurOutcome = s.Outcome
		}
	}
	if aurOutcome != report.OutcomeBlocked {
		t.Fatalf("aurlock outcome = %s, want blocked when pacman -Qu errors on stderr", aurOutcome)
	}
}

func TestMixedAURFailureNotMaskedBySudoStderr(t *testing.T) {
	f := newFakeFixture(t, "pacman")
	f.writeBin("aurlock", `if [ "$1" = "upgrade" ]; then
  echo "note: sudo not allowed in build log" >&2
  echo '{"schema_version":1,"upgraded":[],"auto_approved":[],"needs_approval":[],"up_to_date":[],"failed":[{"pkgbase":"badpkg","error":"makepkg failed with exit status 4"}]}'
  exit 1
fi
exit 0`)
	code, stdout, _ := f.run("run", "--non-interactive", "--json", "--dot-rev", f.headSHA)
	if code == 0 {
		t.Fatalf("expected non-zero exit for makepkg failure despite sudo word in stderr, got stdout=%s", stdout)
	}
	var rep report.RunReport
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Status != "failed" {
		t.Fatalf("status=%q, want failed", rep.Status)
	}
	for _, s := range rep.Stages {
		if s.Stage == "aurlock" && s.Outcome != report.OutcomeFailed {
			t.Fatalf("aurlock outcome=%s, want failed", s.Outcome)
		}
	}
}

func TestApproveAURBuildFailureNotMaskedBySudoStderrOrNotAllowed(t *testing.T) {
	f := newFakeFixture(t, "pacman")
	commit := "2222222222222222222222222222222222222222"
	apFile := filepath.Join(f.dotDir, filepath.FromSlash(dotgit.CanonicalApprovedRel))
	f.writeBin("aurlock", `if [ "$1" = "approve" ]; then
  echo "foo 2222222222222222222222222222222222222222 1.1-1 alice 2026-02-01 offline" > `+apFile+`
  echo '{"schema_version":1,"pkgbase":"foo","commit":"2222222222222222222222222222222222222222"}'
  exit 0
fi
if [ "$1" = "upgrade" ]; then
  echo "sudo: unrelated stderr mention" >&2
  echo '{"schema_version":1,"upgraded":[],"auto_approved":[],"needs_approval":[],"up_to_date":[],"failed":[{"pkgbase":"foo","error":"pkgver is not allowed to contain colons"}]}'
  exit 1
fi
exit 0`)

	code, stdout, _ := f.run("approve-aur", "--install", "--json", "--", "foo", commit)
	if code == 0 {
		t.Fatalf("expected non-zero exit when approve-aur build fails, got stdout=%s", stdout)
	}
	var apRep approveAURReport
	if err := json.Unmarshal([]byte(stdout), &apRep); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if apRep.Status != "failed" || apRep.InstallState != "failed" {
		t.Fatalf("expected status=failed install_state=failed, got %+v", apRep)
	}
}

func TestInterruptedRunReportsInterruptedAndExitsNonZero(t *testing.T) {
	f := newFakeFixture(t, "pacman")
	var out, errBuf bytes.Buffer
	stopCh := make(chan struct{})
	close(stopCh)
	code := Run(context.Background(), Env{
		Args:           []string{"run", "--non-interactive", "--json", "--dot-rev", f.headSHA},
		Stdin:          strings.NewReader(""),
		Stdout:         &out,
		Stderr:         &errBuf,
		TTY:            false,
		Version:        "0.1.0",
		TendBin:        "/usr/local/bin/tend",
		StopAfterStage: stopCh,
		Hostname:       func() (string, error) { return "testbox", nil },
		InsideT3Cgroup: func() bool { return false },
	})
	if code == 0 {
		t.Fatalf("expected non-zero exit for interrupted run, got stdout=%s", out.String())
	}
	var rep report.RunReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal report: %v\n%s", err, out.String())
	}
	if rep.Status != "interrupted" {
		t.Fatalf("status=%q, want interrupted", rep.Status)
	}
	for _, s := range rep.Stages {
		if s.Stage == "dot-pull" && s.Outcome != report.OutcomeSkipped {
			t.Fatalf("expected dot-pull to be skipped when already interrupted, got %+v", s)
		}
	}
}
