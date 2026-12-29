package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/rig/flock"
	"github.com/grunclepug/rig/teststub"

	"github.com/grunclepug/tend/internal/execsys"
	"github.com/grunclepug/tend/internal/report"
)

const testApprovedRel = "modules/aurlock/approved"

type fakeFixture struct {
	t         *testing.T
	base      string
	stubs     *teststub.Env
	homeDir   string
	remoteDir string
	dotDir    string
	headSHA   string
	tendBin   string

	rebootFile string
	root       string
	stop       <-chan struct{}
}

func newFakeFixture(t *testing.T, backend string, writeFullConfig bool) *fakeFixture {
	t.Helper()
	base := t.TempDir()
	stubs := teststub.New(t)
	homeDir := filepath.Join(base, "home")
	remoteDir := filepath.Join(base, "remote.git")
	dotDir := filepath.Join(base, "dot")
	for _, d := range []string{filepath.Join(homeDir, ".config", "aurlock"), filepath.Join(homeDir, ".config", "tend"), remoteDir} {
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
	apPath := filepath.Join(dotDir, filepath.FromSlash(testApprovedRel))
	_ = os.MkdirAll(filepath.Dir(apPath), 0o755)
	_ = os.WriteFile(apPath, []byte("foo 1111111111111111111111111111111111111111 1.0-1 alice 2026-01-01 offline\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dotDir, "README.md"), []byte("dot\n"), 0o644)
	gitRun(dotDir, "add", ".")
	gitRun(dotDir, "commit", "-m", "initial")
	gitRun(dotDir, "push", "-u", "origin", "master")
	headSHA := gitRun(dotDir, "rev-parse", "HEAD")

	_ = os.Symlink(apPath, filepath.Join(homeDir, ".config", "aurlock", "approved"))

	f := &fakeFixture{
		t:         t,
		base:      base,
		stubs:     stubs,
		homeDir:   homeDir,
		remoteDir: remoteDir,
		dotDir:    dotDir,
		headSHA:   headSHA,
		tendBin:   BinPathUsr,

		rebootFile: filepath.Join(base, "no-reboot.toml"),
		root:       filepath.Join(base, "root"),
	}

	if writeFullConfig {
		f.writeConfig(`
dotfiles = "` + dotDir + `"
arcus = true
aur = "aurlock"

[[step]]
name = "rustup"
run = ["rustup", "update", "stable"]

[[step]]
name = "tool-a"
run = ["tool-a", "update"]

[[step]]
name = "post-tool"
run = ["post-tool", "sync"]
after = "aur"

[[service]]
name = "myapp"
unit = "myapp.service"
check = ["myapp-stale"]
restart = ["myapp", "service", "restart"]
`)
	}

	stubs.PassThrough("git")
	f.stubs.Write("uname", `echo "6.18.0-arch1-1"`)
	f.stubs.WriteLogged("sudo", `for a in "$@"; do
  if [ "$a" = "probe" ] || [ "$a" = ".probe" ]; then
    echo "ok"
    exit 0
  fi
done
exit 0`)
	f.stubs.WriteLogged("rustup", `exit 0`)
	f.stubs.WriteLogged("tool-a", `exit 0`)
	f.stubs.WriteLogged("post-tool", `exit 0`)
	f.stubs.Write("myapp-stale", `exit 0`)
	f.stubs.WriteLogged("myapp", `exit 0`)
	f.stubs.WriteLogged("arcus", `if [ "$1" = "apply" ] && [ "$2" = "-n" ]; then
  echo '{"plan_hash":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","requires_interactive":false,"steps":[]}'
  exit 0
fi
exit 0`)

	if backend == "pacman" {
		f.stubs.WriteFile("pacman/local/example/desc", "%NAME%\nexample\n")
		f.stubs.WriteExit("pacman-conf", 0, filepath.Join(f.stubs.StateDir, "pacman")+"\n", "")
		f.stubs.WriteLogged("pacman", `if [ "$1" = "-Qu" ]; then exit 1; fi; exit 0`)
		f.stubs.Write("checkupdates", `printf 'ripgrep 14.1.0-1 -> 14.1.1-1\n'`)
		f.stubs.WriteLogged("aurlock", `if [ "$1" = "outdated" ]; then
  echo '{"schema_version":1,"packages":[{"pkgbase":"foo","names":["foo"],"installed_version":"1.0-1","aur_version":"1.1-1","installed_commit":"1111111111111111111111111111111111111111","aur_commit":"2222222222222222222222222222222222222222","approved":false,"clean_bump":true}]}'
  exit 0
fi
if [ "$1" = "upgrade" ]; then
  echo '{"schema_version":1,"upgraded":[],"auto_approved":[],"needs_approval":[{"pkgbase":"foo","names":["foo"],"old_version":"1.0-1","new_version":"1.1-1","commit":"2222222222222222222222222222222222222222","clean_bump":false,"clean_bump_reason":"PKGBUILD:12: unsupported expression in header assignment"}],"up_to_date":[],"failed":[]}'
  exit 0
fi
exit 0`)
	} else {
		f.stubs.WriteLogged("apt-get", `if [ "$1" = "-s" ]; then
  echo 'Inst curl [8.10.0-1] (8.10.1-1 Debian:13/stable [amd64])'
fi
exit 0`)
	}

	stubs.IsolatePATH()
	t.Setenv("HOME", homeDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(homeDir, ".config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(homeDir, ".local", "state"))
	return f
}

func (f *fakeFixture) writeConfig(tomlBody string) {
	f.t.Helper()
	p := filepath.Join(f.homeDir, ".config", "tend", "config.toml")
	if err := os.WriteFile(p, []byte(tomlBody), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeFixture) run(args ...string) (int, string, string) {
	var out, errBuf bytes.Buffer
	code := Run(context.Background(), Env{
		Args:             args,
		Stdin:            strings.NewReader(""),
		ConfigDriftRoot:  f.stubs.StateDir,
		Stdout:           &out,
		Stderr:           &errBuf,
		TTY:              false,
		Version:          "0.2.0",
		TendBin:          f.tendBin,
		RebootFile:       f.rebootFile,
		Root:             f.root,
		StopAfterStage:   f.stop,
		Hostname:         func() (string, error) { return "testbox", nil },
		InsideUnitCgroup: func(string) bool { return false },
	})
	return code, out.String(), errBuf.String()
}

func (f *fakeFixture) calls() string {
	return strings.Join(f.stubs.Calls(), "\n")
}

func TestSubcommandHelp(t *testing.T) {
	for _, tt := range []struct {
		cmd      string
		flag     string
		operands string
	}{
		{cmd: "run", flag: "--non-interactive"},
		{cmd: "check", flag: "--rescan"},
		{cmd: "diff-aur", flag: "--max-bytes", operands: "<pkgbase> <commit>"},
		{cmd: "advise-aur", flag: "--json", operands: "<pkgbase> <commit>"},
		{cmd: "approve-aur", flag: "--install", operands: "<pkgbase> <commit>"},
		{cmd: "restart", flag: "--json", operands: "<service>"},
		{cmd: "reboot", flag: "-n"},
		{cmd: "containers", flag: "--json"},
		{cmd: "update", flag: "-n"},
	} {
		t.Run(tt.cmd, func(t *testing.T) {
			var out, stderr bytes.Buffer
			code := Run(context.Background(), Env{
				Args:   []string{tt.cmd, "--help"},
				Stdout: &out,
				Stderr: &stderr,
				Getenv: func(key string) string {
					t.Fatalf("help unexpectedly read %s", key)
					return ""
				},
			})
			if code != exitOK || stderr.Len() != 0 {
				t.Fatalf("exit=%d, stderr=%q", code, stderr.String())
			}
			usage := out.String()
			if !strings.HasPrefix(usage, "usage: tend "+tt.cmd+" ") ||
				!strings.Contains(usage, tt.flag) || !strings.Contains(usage, tt.operands) {
				t.Fatalf("unexpected usage:\n%s", usage)
			}
		})
	}
}

func TestRunIgnoresRelativeXDGPaths(t *testing.T) {
	f := newFakeFixture(t, "pacman", false)
	t.Chdir(t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "relative-config")
	t.Setenv("XDG_STATE_HOME", "relative-state")
	f.writeConfig(`
[[step]]
name = "fixture-step"
run = ["fixture-step"]
`)
	f.stubs.WriteLogged("fixture-step", "exit 0")

	code, stdout, stderr := f.run("run", "--only", "fixture-step", "--run-id", "xdg-fallback")
	if code != exitOK || !strings.Contains(f.calls(), "fixture-step") {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q, calls=%q", code, stdout, stderr, f.calls())
	}
	statePath := filepath.Join(f.homeDir, ".local", "state", "tend", "runs", "xdg-fallback.json")
	if _, err := os.Stat(statePath); err != nil {
		t.Fatalf("reading saved run under HOME: %v", err)
	}
	if _, err := os.Stat("relative-state"); !os.IsNotExist(err) {
		t.Fatalf("relative state path should be unused, got %v", err)
	}
}

func TestRunIDIsUsedOnce(t *testing.T) {
	f := newFakeFixture(t, "pacman", false)
	f.writeConfig("[[step]]\nname = \"fixture-step\"\nrun = [\"fixture-step\"]\n")
	f.stubs.WriteLogged("fixture-step", "exit 0")
	args := []string{"run", "--only", "fixture-step", "--non-interactive", "--json", "--run-id", "job-1"}
	if code, stdout, stderr := f.run(args...); code != exitOK {
		t.Fatalf("first run: exit=%d, stdout=%q, stderr=%q", code, stdout, stderr)
	}
	path := filepath.Join(f.homeDir, ".local", "state", "tend", "runs", "job-1.json")
	first, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	code, stdout, _ := f.run(args...)
	if code != exitFail || !strings.Contains(stdout, `"status": "blocked"`) || !strings.Contains(stdout, `\"job-1\" is taken`) {
		t.Errorf("second run: exit=%d, stdout=%q", code, stdout)
	}
	if n := strings.Count(f.calls(), "fixture-step"); n != 1 {
		t.Errorf("the step ran %d times, want 1", n)
	}
	if now, err := os.ReadFile(path); err != nil || !bytes.Equal(now, first) {
		t.Errorf("the first report has changed (%v):\n%s", err, now)
	}
}

func TestCheckWithoutStateHome(t *testing.T) {
	f := newFakeFixture(t, "pacman", false)
	t.Chdir(t.TempDir())
	t.Setenv("HOME", "relative-home")
	t.Setenv("XDG_STATE_HOME", "")

	code, stdout, stderr := f.run("check", "--json")
	if code != exitOK || stderr != "" {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout, stderr)
	}
	var rep report.CheckReport
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.PackagesCount != 1 || rep.LockHeld || rep.RunState != nil {
		t.Fatalf("unexpected check report: %+v", rep)
	}
	if entries, err := os.ReadDir("."); err != nil || len(entries) != 0 {
		t.Fatalf("checking working directory: entries=%v, err=%v", entries, err)
	}
}

func TestZeroConfigRunsPackagesAndChecksOnly(t *testing.T) {
	f := newFakeFixture(t, "pacman", false)
	code, stdout, stderr := f.run("run", "--non-interactive", "--json", "--run-id", "zero-1")
	if code != 0 {
		t.Fatalf("code=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	var rep report.RunReport
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if rep.SchemaVersion != 2 || rep.Status != "completed" {
		t.Fatalf("unexpected report: %+v", rep)
	}
	var stages []string
	for _, s := range rep.Stages {
		stages = append(stages, s.Stage)
	}
	want := "preflight,packages,post-checks"
	if got := strings.Join(stages, ","); got != want {
		t.Fatalf("zero-config stages = %q, want %q", got, want)
	}
	calls := f.calls()
	if strings.Contains(calls, "arcus") || strings.Contains(calls, "aurlock") || strings.Contains(calls, "rustup") {
		t.Fatalf("zero-config should not invoke optional integrations:\n%s", calls)
	}
}

func TestArchFullNonInteractivePipelineOrderAndOutputs(t *testing.T) {
	f := newFakeFixture(t, "pacman", true)
	code, stdout, stderr := f.run("run", "--non-interactive", "--json", "--run-id", "job-42", "--dot-rev", f.headSHA)
	if code != 0 {
		t.Fatalf("code=%d, stderr=%s\nstdout=%s", code, stderr, stdout)
	}

	var rep report.RunReport
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		t.Fatalf("unmarshal report: %v\nstdout=%s", err, stdout)
	}
	if rep.SchemaVersion != 2 || rep.Status != "completed" || rep.RunID != "job-42" || rep.OSBackend != "pacman" {
		t.Fatalf("unexpected report header: %+v", rep)
	}
	if len(rep.NeedsApproval) != 1 || rep.NeedsApproval[0].PkgBase != "foo" || rep.NeedsApproval[0].CleanBumpReason == "" {
		t.Fatalf("expected 1 needs_approval for foo with clean_bump_reason, got %+v", rep.NeedsApproval)
	}

	// Verify stage ordering:
	// pacman-upgrade -> rustup -> tool-a -> arcus -> AUR .probe -> aurlock (--tend-bin /usr/bin/tend) -> post-tool
	calls := f.calls()
	idxPac := strings.Index(calls, "-op pacman-upgrade")
	idxRust := strings.Index(calls, "rustup update stable")
	idxToolA := strings.Index(calls, "tool-a update")
	idxArcus := strings.Index(calls, "arcus apply -n --json")
	idxAURProbe := strings.Index(calls, "-k -n /usr/bin/tend exec-system -proto 1 -op pacman-install-aur -- .probe")
	idxAurlock := strings.Index(calls, "aurlock upgrade --json --non-interactive --tend-bin /usr/bin/tend")
	idxPostTool := strings.Index(calls, "post-tool sync")
	if !(idxPac >= 0 && idxPac < idxRust && idxRust < idxToolA && idxToolA < idxArcus && idxArcus < idxAURProbe && idxAURProbe < idxAurlock && idxAurlock < idxPostTool) {
		t.Fatalf("wrong stage order in calls:\n%s", calls)
	}

	// Verify tend check --json --run-id job-42 returns schema 2 + features + tend_bin + steps.
	cCode, cOut, cErr := f.run("check", "--json", "--probe-sudo", "--run-id", "job-42")
	if cCode != 0 {
		t.Fatalf("check failed: %d %s", cCode, cErr)
	}
	var chk report.CheckReport
	if err := json.Unmarshal([]byte(cOut), &chk); err != nil {
		t.Fatalf("unmarshal check: %v", err)
	}
	if chk.SchemaVersion != 2 || chk.TendBin != BinPathUsr || !chk.Features.Dotfiles || !chk.Features.DotFetch || !chk.Features.Arcus || chk.Features.AUR != "aurlock" {
		t.Fatalf("unexpected check metadata: %+v", chk)
	}
	if chk.PackagesCount != 1 || len(chk.AUROutdated) != 1 || chk.RunState == nil || chk.RunState.RunID != "job-42" || chk.SudoReady == nil || !*chk.SudoReady {
		t.Fatalf("unexpected check report: %+v", chk)
	}
	if len(chk.Steps) != 3 {
		t.Fatalf("expected 3 detected steps, got %v", chk.Steps)
	}
}

func TestInvalidConfigReportsConfigErrorAndBlocksRun(t *testing.T) {
	f := newFakeFixture(t, "pacman", false)
	f.writeConfig("unknown_option = true\n")

	code, stdout, _ := f.run("run", "--non-interactive", "--json")
	if code == 0 || !strings.Contains(stdout, "unknown config key") {
		t.Fatalf("expected blocked run on invalid config, got code=%d out=%s", code, stdout)
	}

	cCode, cOut, _ := f.run("check", "--json")
	if cCode != 0 {
		t.Fatalf("expected check --json exit 0 with config_error, got %d out=%s", cCode, cOut)
	}
	var chk report.CheckReport
	if err := json.Unmarshal([]byte(cOut), &chk); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(chk.ConfigError, "unknown config key") {
		t.Fatalf("expected config_error in check report, got %+v", chk)
	}
}

func TestFlagFeatureGuards(t *testing.T) {
	f := newFakeFixture(t, "pacman", false)
	if code, out, _ := f.run("run", "--non-interactive", "--json", "--dot-rev", f.headSHA); code == 0 || !strings.Contains(out, "--dot-rev") {
		t.Fatalf("expected --dot-rev rejected when dotfiles disabled: code=%d out=%s", code, out)
	}
	if code, out, _ := f.run("run", "--non-interactive", "--json", "--plan-hash", strings.Repeat("a", 64)); code == 0 || !strings.Contains(out, "--plan-hash") {
		t.Fatalf("expected --plan-hash rejected when arcus disabled: code=%d out=%s", code, out)
	}
	if code, out, _ := f.run("run", "--non-interactive", "--json", "--approve-clean"); code == 0 || !strings.Contains(out, "--approve-clean") {
		t.Fatalf("expected --approve-clean rejected when aur != aurlock: code=%d out=%s", code, out)
	}
}

func TestPackagesFailureSkipsStepsArcusAURButRunsPushAndChecks(t *testing.T) {
	f := newFakeFixture(t, "pacman", true)
	f.stubs.WriteLogged("sudo", `for a in "$@"; do
  if [ "$a" = "probe" ]; then echo "ok"; exit 0; fi
  if [ "$a" = "pacman-upgrade" ]; then
    echo "pacman failed" >&2
    exit 1
  fi
done
exit 0`)

	code, stdout, _ := f.run("run", "--non-interactive", "--json", "--dot-rev", f.headSHA)
	if code == 0 {
		t.Fatal("expected non-zero exit when packages fails")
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
	for _, skipped := range []string{"rustup", "tool-a", "arcus", "aur", "post-tool"} {
		if byStage[skipped] != report.OutcomeSkipped {
			t.Errorf("stage %s = %s, want skipped", skipped, byStage[skipped])
		}
	}
	if byStage["dot-push"] == report.OutcomeSkipped || byStage["post-checks"] == report.OutcomeSkipped {
		t.Errorf("expected dot-push and post-checks to run even after packages failure: %+v", byStage)
	}
}

func TestSkipPackagesBlocksAURWhenPacmanQuNonEmptyAndAurlockAliasWorks(t *testing.T) {
	f := newFakeFixture(t, "pacman", true)
	f.stubs.Write("pacman", `if [ "$1" = "-Qu" ]; then echo "glibc 2.40-1 -> 2.41-1"; exit 0; fi; exit 0`)

	code, stdout, _ := f.run("run", "--non-interactive", "--json", "--skip", "packages", "--dot-rev", f.headSHA)
	if code != 0 {
		t.Fatalf("unexpected exit %d: %s", code, stdout)
	}
	var rep report.RunReport
	_ = json.Unmarshal([]byte(stdout), &rep)
	var aurOutcome report.Outcome
	for _, s := range rep.Stages {
		if s.Stage == "aur" {
			aurOutcome = s.Outcome
		}
	}
	if aurOutcome != report.OutcomeBlocked {
		t.Fatalf("aur outcome = %s, want blocked on pending pacman -Qu", aurOutcome)
	}

	// Legacy --skip packages,aurlock alias still skips the aur stage cleanly.
	code2, stdout2, _ := f.run("run", "--non-interactive", "--json", "--skip", "packages,aurlock", "--dot-rev", f.headSHA)
	if code2 != 0 {
		t.Fatalf("alias skip failed: %d %s", code2, stdout2)
	}
	var rep2 report.RunReport
	_ = json.Unmarshal([]byte(stdout2), &rep2)
	for _, s := range rep2.Stages {
		if s.Stage == "aur" && s.Outcome != report.OutcomeSkipped {
			t.Fatalf("expected aur skipped via aurlock alias, got %+v", s)
		}
	}
}

func TestYaySkippedInNonInteractiveMode(t *testing.T) {
	f := newFakeFixture(t, "pacman", false)
	f.writeConfig("aur = \"yay\"\n")
	f.stubs.WriteLogged("yay", `exit 0`)

	code, stdout, _ := f.run("run", "--non-interactive", "--json")
	if code != 0 {
		t.Fatalf("code=%d out=%s", code, stdout)
	}
	var rep report.RunReport
	_ = json.Unmarshal([]byte(stdout), &rep)
	for _, s := range rep.Stages {
		if s.Stage == "aur" && s.Outcome != report.OutcomeSkipped {
			t.Fatalf("expected yay skipped unattended, got %+v", s)
		}
	}
	if strings.Contains(f.calls(), "yay") {
		t.Fatalf("yay must never execute unattended:\n%s", f.calls())
	}
}

func TestAptFailureSummary(t *testing.T) {
	const (
		busy    = execsys.AptBusyNotice
		warning = "W: Target Packages (Packages) is configured multiple times\n"
	)
	for _, tt := range []struct {
		name, stderr, want string
		outcome            report.Outcome
	}{
		{"error", "E: Failed to fetch x\nE: Some index files failed\ntend: apt-get update: exit status 100\n", "E: Failed to fetch x", report.OutcomeFailed},
		{"after a notice and warnings", busy + warning + "E: Failed to fetch x\n" + warning + "tend: apt-get update: exit status 100\n", "E: Failed to fetch x", report.OutcomeFailed},
		{"no message from apt", busy + warning + "tend: apt-get upgrade: signal: killed\n", "tend: apt-get upgrade: signal: killed", report.OutcomeFailed},
		{"killed while waiting", busy, "exit status 1", report.OutcomeFailed},
		{"refused after a sudo warning", "sudo: unable to resolve host x\ntend: exec-system: refusing apt-upgrade\n", "tend: exec-system: refusing apt-upgrade", report.OutcomeBlocked},
		{"refused", "tend: exec-system: refusing apt-upgrade\n", "tend: exec-system: refusing apt-upgrade", report.OutcomeFailed},
		{"sudo", "sudo: a password is required\n", "sudo: a password is required", report.OutcomeBlocked},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeFixture(t, "apt", false)
			f.stubs.Write("sudo", `case "$*" in *probe) echo ok; exit 0 ;; esac
cat >&2 <<'EOT'
`+tt.stderr+`EOT
exit 1`)
			f.stubs.PassThrough("cat")

			code, stdout, stderr := f.run("run", "--non-interactive", "--json")
			if code == 0 {
				t.Fatalf("expected a failed run: %s", stdout)
			}
			var rep report.RunReport
			if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
				t.Fatal(err)
			}
			i := slices.IndexFunc(rep.Stages, func(s report.StageResult) bool { return s.Stage == "packages" })
			if i < 0 || rep.Stages[i].Outcome != tt.outcome || rep.Stages[i].Summary != tt.want {
				t.Errorf("packages stage in %+v, want %s: %q", rep.Stages, tt.outcome, tt.want)
			}
			if !strings.Contains(stderr, tt.stderr) {
				t.Errorf("stderr not passed on: %q", stderr)
			}
		})
	}
}

func TestArcusPlanHashMismatchBecomesNeedsReview(t *testing.T) {
	f := newFakeFixture(t, "apt", true)
	f.stubs.WriteLogged("arcus", `if [ "$1" = "apply" ] && [ "$2" = "-n" ]; then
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
	if strings.Contains(f.calls(), "arcus apply --non-interactive") {
		t.Fatalf("arcus apply --non-interactive should NOT run on plan-hash mismatch:\n%s", f.calls())
	}
}

func TestApproveAURPartialUpgradeGuardAndPushWhenSudoMissing(t *testing.T) {
	f := newFakeFixture(t, "pacman", true)
	commit := "2222222222222222222222222222222222222222"

	f.stubs.Write("pacman", `if [ "$1" = "-Qu" ]; then echo "linux 6.18-1 -> 6.19-1"; exit 0; fi; exit 0`)
	code, stdout, _ := f.run("approve-aur", "--install", "--json", "--", "foo", commit)
	if code == 0 || !strings.Contains(stdout, `"status": "blocked"`) {
		t.Fatalf("expected blocked on pacman -Qu, got code=%d out=%s", code, stdout)
	}

	f.stubs.Write("pacman", `if [ "$1" = "-Qu" ]; then exit 1; fi; exit 0`)
	f.stubs.Write("sudo", `echo "sudo: a password is required" >&2; exit 1`)
	apFile := filepath.Join(f.dotDir, filepath.FromSlash(testApprovedRel))
	f.stubs.Write("aurlock", `if [ "$1" = "approve" ]; then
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

func TestGenericServiceRestartAndCgroupGuard(t *testing.T) {
	f := newFakeFixture(t, "pacman", true)

	// Refuses inside unit cgroup.
	var out, errBuf bytes.Buffer
	code := Run(context.Background(), Env{
		Args:             []string{"restart", "--json", "myapp"},
		Stdout:           &out,
		Stderr:           &errBuf,
		Version:          "0.2.0",
		TendBin:          BinPathUsr,
		InsideUnitCgroup: func(unit string) bool { return unit == "myapp.service" },
	})
	if code == 0 || !strings.Contains(out.String(), "inside myapp.service") {
		t.Fatalf("expected refusal inside myapp.service, got code=%d out=%s", code, out.String())
	}

	// Refuses unconfigured service name.
	if code2, out2, _ := f.run("restart", "--json", "unknown-svc"); code2 == 0 || !strings.Contains(out2, "not configured") {
		t.Fatalf("expected refusal for unknown service, got code=%d out=%s", code2, out2)
	}

	// Succeeds outside cgroup and executes configured restart argv.
	code3, out3, err3 := f.run("restart", "--json", "myapp")
	if code3 != 0 || !strings.Contains(out3, `"status": "completed"`) {
		t.Fatalf("expected restart success, got code=%d err=%s out=%s", code3, err3, out3)
	}
	if !strings.Contains(f.calls(), "myapp service restart") {
		t.Fatalf("expected configured restart argv invoked, calls:\n%s", f.calls())
	}
}

func TestUpdateRefusesPackageManagedUsrBinTend(t *testing.T) {
	f := newFakeFixture(t, "pacman", false)
	f.tendBin = BinPathUsr
	code, _, stderr := f.run("update", "-n")
	if code == 0 || !strings.Contains(stderr, "package-managed") {
		t.Fatalf("expected update refused for /usr/bin/tend, got code=%d stderr=%s", code, stderr)
	}
}

func TestRequiredStepFailureFailsRunAndOptionalStepWarns(t *testing.T) {
	f := newFakeFixture(t, "pacman", false)
	f.writeConfig(`
[[step]]
name = "opt-warn"
run = ["opt-warn"]

[[step]]
name = "req-fail"
run = ["req-fail"]
required = true
`)
	f.stubs.Write("opt-warn", `echo "minor issue" >&2; exit 1`)
	f.stubs.Write("req-fail", `echo "boom" >&2; exit 1`)

	code, stdout, _ := f.run("run", "--non-interactive", "--json")
	if code == 0 {
		t.Fatalf("expected non-zero exit when required step fails: %s", stdout)
	}
	var rep report.RunReport
	_ = json.Unmarshal([]byte(stdout), &rep)
	if rep.Status != "failed" {
		t.Fatalf("status=%q, want failed", rep.Status)
	}

	// With only optional step failing, run still completes.
	f.writeConfig(`
[[step]]
name = "opt-warn"
run = ["opt-warn"]
`)
	code2, stdout2, _ := f.run("run", "--non-interactive", "--json")
	if code2 != 0 {
		t.Fatalf("expected exit 0 when only optional step warns: %d %s", code2, stdout2)
	}
}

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

func TestInterruptedRunReportsInterruptedAndExitsNonZero(t *testing.T) {
	f := newFakeFixture(t, "pacman", true)
	var out, errBuf bytes.Buffer
	stopCh := make(chan struct{})
	close(stopCh)
	code := Run(context.Background(), Env{
		Args:             []string{"run", "--non-interactive", "--json", "--dot-rev", f.headSHA},
		Stdin:            strings.NewReader(""),
		ConfigDriftRoot:  f.stubs.StateDir,
		Stdout:           &out,
		Stderr:           &errBuf,
		TTY:              false,
		Version:          "0.2.0",
		TendBin:          BinPathUsr,
		StopAfterStage:   stopCh,
		Hostname:         func() (string, error) { return "testbox", nil },
		InsideUnitCgroup: func(string) bool { return false },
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

func TestCheckRescanFlagAndHumanOutput(t *testing.T) {
	f := newFakeFixture(t, "pacman", true)
	countFile := filepath.Join(f.base, "cr-calls")
	modeFile := filepath.Join(f.base, "cr-mode")
	if err := os.WriteFile(modeFile, []byte("foreign\tpkg-a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.stubs.Write("checkrebuild", "#!/bin/sh\necho x >> "+countFile+"\nwhile IFS= read -r line; do printf '%s\\n' \"$line\"; done < "+modeFile+"\n")

	runCheck := func(args ...string) (int, string, string) {
		var out, errBuf bytes.Buffer
		code := Run(context.Background(), Env{
			Args:             append([]string{"check"}, args...),
			ConfigDriftRoot:  f.stubs.StateDir,
			Stdin:            strings.NewReader(""),
			Stdout:           &out,
			Stderr:           &errBuf,
			TTY:              false,
			Version:          "0.2.1",
			TendBin:          BinPathUsr,
			Hostname:         func() (string, error) { return "testbox", nil },
			InsideUnitCgroup: func(string) bool { return false },
		})
		return code, out.String(), errBuf.String()
	}

	// 1. Human check prints rebuild findings.
	code, stdout, stderr := runCheck()
	if code != 0 {
		t.Fatalf("tend check: code=%d stderr=%s", code, stderr)
	}
	if !strings.Contains(stdout, "checkrebuild findings: 1") || !strings.Contains(stdout, "checkrebuild -v") ||
		!strings.Contains(stdout, "pkg-a  (if confirmed, aurlock install pkg-a") {
		t.Fatalf("expected rebuild output in human tend check, got:\n%s", stdout)
	}

	// 2. --rescan forces a fresh scan even when cache would otherwise hit, and prints 0 when clean.
	if err := os.WriteFile(modeFile, []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	f.stubs.WriteFile("sample.pacnew", "pending")
	code, stdout, stderr = runCheck("--rescan")
	if code != 0 {
		t.Fatalf("tend check --rescan: code=%d stderr=%s", code, stderr)
	}
	if idx := strings.Index(stdout, "checkrebuild findings: 0"); idx < 0 || idx > strings.Index(stdout, "sample.pacnew") {
		t.Fatalf("expected explicit zero before config files on human --rescan, got:\n%s", stdout)
	}
	rawCalls, _ := os.ReadFile(countFile)
	if calls := len(strings.Split(strings.TrimSpace(string(rawCalls)), "\n")); calls != 2 {
		t.Fatalf("expected --rescan to invoke checkrebuild a second time, got %d calls", calls)
	}

	// 3. When tend.lock is held, --rescan respects the safety skip and reports it in JSON & human output.
	tendLock := filepath.Join(f.homeDir, ".local", "state", "tend", "tend.lock")
	lk, err := flock.Acquire(tendLock)
	if err != nil {
		t.Fatal(err)
	}
	defer lk.Close()

	code, stdout, stderr = runCheck("--rescan", "--json")
	if code != 0 {
		t.Fatalf("tend check --rescan --json (locked): code=%d stderr=%s", code, stderr)
	}
	var rep report.CheckReport
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		t.Fatalf("unmarshal check json: %v\n%s", err, stdout)
	}
	if !rep.LockHeld || rep.Advisories.RebuildSkipped == "" {
		t.Fatalf("expected lock_held=true and rebuild_skipped set, got lock_held=%v adv=%+v", rep.LockHeld, rep.Advisories)
	}
	code, stdout, stderr = runCheck("--rescan")
	if code != 0 || !strings.Contains(stdout, "skipped while tend.lock is held") || strings.Contains(stdout, "findings: 0") {
		t.Fatalf("locked rescan: code=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
	rawCalls, _ = os.ReadFile(countFile)
	if calls := len(strings.Split(strings.TrimSpace(string(rawCalls)), "\n")); calls != 2 {
		t.Fatalf("expected locked --rescan not to invoke checkrebuild (want 2, got %d)", calls)
	}
	_ = lk.Close()

	// 4. A skipped scan must never be reported as clean.
	if err := os.Remove(filepath.Join(f.stubs.BinDir, "checkrebuild")); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr = runCheck("--rescan")
	if code != 0 || !strings.Contains(stdout, "checkrebuild not installed") || strings.Contains(stdout, "findings: 0") {
		t.Fatalf("missing scanner: code=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
	f.writeConfig("checks = false\n")
	code, stdout, stderr = runCheck("--rescan")
	if code != 0 {
		t.Fatalf("tend check --rescan (checks=false): code=%d stderr=%s", code, stderr)
	}
	if strings.Contains(stdout, "checkrebuild findings: 0") || !strings.Contains(stdout, "rebuild check: not applicable") {
		t.Fatalf("expected 'rebuild check: not applicable' when checks=false, got:\n%s", stdout)
	}
}

func TestAppendUserLocalBin(t *testing.T) {
	home := t.TempDir()
	localBin := filepath.Join(home, ".local", "bin")
	// Missing ~/.local/bin leaves PATH unchanged.
	base := []string{"HOME=" + home, "PATH=/usr/local/bin:/usr/bin"}
	if got := appendUserLocalBin(base, home); got[1] != "PATH=/usr/local/bin:/usr/bin" {
		t.Fatalf("missing dir should not alter PATH: %v", got)
	}
	if err := os.MkdirAll(localBin, 0o755); err != nil {
		t.Fatal(err)
	}
	// Existing ~/.local/bin is appended (never prepended ahead of /usr/bin).
	got := appendUserLocalBin(base, home)
	want := "PATH=/usr/local/bin:/usr/bin:" + localBin
	if got[1] != want {
		t.Fatalf("PATH = %q, want %q", got[1], want)
	}
	// Already-present ~/.local/bin is not duplicated.
	if dup := appendUserLocalBin(got, home); dup[1] != want {
		t.Fatalf("duplicate append: got %q, want %q", dup[1], want)
	}
}

func TestRunApplySafeArcusAndStageCheckpoints(t *testing.T) {
	f := newFakeFixture(t, "pacman", true)
	arcusArgsFile := filepath.Join(t.TempDir(), "arcus-args")
	arcusModeFile := filepath.Join(t.TempDir(), "arcus-mode")
	_ = os.WriteFile(arcusModeFile, []byte("ok"), 0o644)

	f.stubs.Write("arcus", fmt.Sprintf(`echo "$@" >> %q
if [ "$1" = "apply" ] && [ "$2" = "-n" ] && [ "$3" = "--json" ]; then
  printf '{"plan_hash":"%s","requires_interactive":false,"steps":[{"stage":8,"stage_name":"system setup","description":"update foo"}]}'
  exit 0
fi
if [ "$1" = "apply" ] && [ "$2" = "--non-interactive" ] && [ "$3" = "--safe-dot-rev" ]; then
  read mode < %q
  if [ "$mode" = "needs_review" ]; then
    echo "needs review (plan_hash=%s): removes packages (foo)" >&2
    exit 1
  fi
  exit 0
fi
exit 0`, arcusArgsFile, strings.Repeat("a", 64), arcusModeFile, strings.Repeat("b", 64)))

	code, stdout, stderr := f.run("run", "--non-interactive", "--json", "--run-id", "safe-run-1", "--dot-rev", f.headSHA, "--apply-safe-arcus")
	if code != 0 {
		t.Fatalf("tend run --apply-safe-arcus failed: code=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	var rep report.RunReport
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		t.Fatalf("unmarshal run report: %v", err)
	}
	var foundArcus bool
	for _, st := range rep.Stages {
		if st.Stage == "arcus" && st.Outcome == report.OutcomeOK {
			foundArcus = true
		}
	}
	if !foundArcus {
		t.Fatalf("expected arcus stage OK, got %+v", rep.Stages)
	}
	argsRaw, _ := os.ReadFile(arcusArgsFile)
	if !strings.Contains(string(argsRaw), "apply --non-interactive --safe-dot-rev "+f.headSHA) {
		t.Fatalf("expected --safe-dot-rev %s in arcus args, got:\n%s", f.headSHA, string(argsRaw))
	}
	// Verify per-stage run state persisted on disk.
	saved, err := report.ReadRunState(filepath.Join(f.homeDir, ".local", "state", "tend"), "safe-run-1", false)
	if err != nil || saved == nil || len(saved.Stages) < 3 {
		t.Fatalf("expected persisted run state with stages, got %+v err=%v", saved, err)
	}

	// Refusal maps cleanly to needs_review.
	_ = os.WriteFile(arcusModeFile, []byte("needs_review"), 0o644)
	code, stdout, stderr = f.run("run", "--non-interactive", "--json", "--run-id", "safe-run-2", "--dot-rev", f.headSHA, "--apply-safe-arcus")
	if code != 0 {
		t.Fatalf("tend run needs_review should complete cleanly, got code=%d stderr=%s", code, stderr)
	}
	rep = report.RunReport{}
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		t.Fatalf("unmarshal run report 2: %v", err)
	}
	var foundNR bool
	for _, st := range rep.Stages {
		if st.Stage == "arcus" && st.Outcome == report.OutcomeNeedsReview && strings.Contains(st.Summary, "removes packages") {
			foundNR = true
		}
	}
	if !foundNR {
		t.Fatalf("expected arcus needs_review stage, got %+v", rep.Stages)
	}

	// Verify tend check --json reports canonical dirty_files.
	_ = os.WriteFile(filepath.Join(f.dotDir, "README.md"), []byte("dirty\n"), 0o644)
	code, stdout, stderr = f.run("check", "--json")
	if code != 0 {
		t.Fatalf("tend check --json: code=%d stderr=%s", code, stderr)
	}
	var chk report.CheckReport
	if err := json.Unmarshal([]byte(stdout), &chk); err != nil {
		t.Fatalf("unmarshal check report: %v", err)
	}
	if chk.Dot == nil || !chk.Dot.Dirty || len(chk.Dot.DirtyFiles) != 1 || !strings.Contains(chk.Dot.DirtyFiles[0], "README.md") {
		t.Fatalf("expected dirty README.md in check report Dot, got %+v", chk.Dot)
	}
}

func TestFailedReportWritesAreReported(t *testing.T) {
	const (
		progressMsg = "could not save run progress"
		summaryMsg  = "Warning: this run's report was not saved: "
	)
	for _, tc := range []struct {
		name         string
		brokenBefore bool   // a file sits where the runs directory belongs
		step         string // body of a step that runs halfway
		packagesExit int
		wantStatus   string
		wantLogged   bool
		wantUnsaved  bool
	}{
		{name: "saved", step: "exit 0", wantStatus: "completed"},
		{name: "never writable", brokenBefore: true, step: "exit 0", wantStatus: "completed", wantLogged: true, wantUnsaved: true},
		{name: "breaks halfway", step: `mv "$RUNS" "$RUNS.old" && : > "$RUNS"`, wantStatus: "completed", wantLogged: true, wantUnsaved: true},
		{name: "recovers halfway", brokenBefore: true, step: `mv "$RUNS" "$RUNS.old"`, wantStatus: "completed", wantLogged: true},
		{name: "failed update", brokenBefore: true, step: "exit 0", packagesExit: 1, wantStatus: "failed", wantLogged: true, wantUnsaved: true},
	} {
		for _, jsonOut := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/json=%v", tc.name, jsonOut), func(t *testing.T) {
				f := newFakeFixture(t, "pacman", false)
				f.stubs.PassThrough("mv")
				stateDir := filepath.Join(f.homeDir, ".local", "state", "tend")
				runs := filepath.Join(stateDir, "runs")
				if tc.brokenBefore {
					if err := os.MkdirAll(stateDir, 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(runs, nil, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				f.writeConfig("[[step]]\nname = \"halfway\"\nrun = [\"halfway\"]\n")
				f.stubs.Write("halfway", fmt.Sprintf("RUNS=%q\n%s", runs, tc.step))
				f.stubs.WriteLogged("sudo", fmt.Sprintf(`case "$*" in *probe) echo ok ;; *) exit %d ;; esac`, tc.packagesExit))

				args := []string{"run", "--non-interactive", "--run-id", "saved-run"}
				if jsonOut {
					args = append(args, "--json")
				}
				code, stdout, stderr := f.run(args...)

				wantCode := exitOK
				if tc.wantStatus != "completed" {
					wantCode = exitFail
				}
				if code != wantCode {
					t.Errorf("exit = %d, want %d", code, wantCode)
				}
				if got := strings.Count(stderr, progressMsg); got > 1 || (got == 1) != tc.wantLogged {
					t.Errorf("progress warnings = %d, want logged %v:\n%s", got, tc.wantLogged, stderr)
				}
				if n := strings.Count(f.calls(), "-op pacman-upgrade"); n != 1 {
					t.Errorf("package transaction ran %d times, want 1", n)
				}

				if jsonOut {
					var rep report.RunReport
					if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
						t.Fatalf("stdout is not valid JSON: %v\n%s", err, stdout)
					}
					if rep.Status != tc.wantStatus {
						t.Errorf("status = %q, want %q", rep.Status, tc.wantStatus)
					}
					if strings.Contains(stdout, `"run_state_error"`) != tc.wantUnsaved ||
						tc.wantUnsaved && !strings.Contains(rep.RunStateError, runs+": not a directory") {
						t.Errorf("run_state_error = %q, want unsaved %v", rep.RunStateError, tc.wantUnsaved)
					}
				} else if !strings.Contains(stdout, "summary ("+tc.wantStatus) || strings.Contains(stdout, summaryMsg) != tc.wantUnsaved {
					t.Errorf("want status %q and unsaved %v in summary:\n%s", tc.wantStatus, tc.wantUnsaved, stdout)
				}

				saved, err := report.ReadRunState(stateDir, "saved-run", false)
				if tc.wantUnsaved {
					if saved != nil {
						t.Errorf("unexpected saved report: %+v", saved)
					}
				} else if err != nil || saved == nil || saved.Status != tc.wantStatus || saved.FinishedAt == nil || saved.RunStateError != "" {
					t.Errorf("saved report = %+v, err = %v", saved, err)
				}
			})
		}
	}
}
