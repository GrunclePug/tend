package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/grunclepug/rig/flock"
	"github.com/grunclepug/rig/teststub"
	"github.com/grunclepug/rig/tty"

	"github.com/grunclepug/tend/internal/report"
)

type reviewInput struct {
	beforeRead func()
	io.Reader
}

func (in reviewInput) Read(p []byte) (int, error) {
	in.beforeRead()
	return in.Reader.Read(p)
}

func TestReviewAfterCompletedRun(t *testing.T) {
	f := newFakeFixture(t, "pacman", false)
	f.stubs.Write("uname", "exit 1")
	f.stubs.WriteExit("checkrebuild", 0, "foreign example-bin\n", "")
	f.stubs.WriteExit("diff", 1, "-old\n+sensitive\x1b[2J\r\u009b\u202e\n", "")
	installed := f.stubs.WriteFile("a config", "old")
	pending := f.stubs.WriteFile("a config.pacnew", "sensitive")
	f.stubs.WriteFile("b", "new")
	f.stubs.WriteFile("b.pacsave", "saved")
	state := filepath.Join(f.homeDir, ".local", "state", "tend")
	var out, stderr bytes.Buffer
	in := reviewInput{
		Reader: strings.NewReader("0\ninvalid\n1\n2\n\n"),
		beforeRead: func() {
			if flock.IsHeld(filepath.Join(state, "tend.lock")) || !strings.Contains(out.String(), "summary (completed") {
				t.Fatal("review started before the summary and lock release")
			}
			rep, err := report.ReadRunState(state, "review", false)
			if err != nil || rep == nil || rep.Status != "completed" || rep.FinishedAt == nil {
				t.Fatalf("missing final report at prompt: %+v, %v", rep, err)
			}
		},
	}
	code := Run(t.Context(), Env{
		Args: []string{"--only", "post-checks", "--run-id", "review"}, TendBin: f.tendBin,
		Stdin: in, Stdout: &out, Stderr: &stderr, TTY: true, StdoutTTY: true, ConfigDriftRoot: f.stubs.StateDir,
	})
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	got := out.String()
	for _, want := range []string{"needs_review", "config files to review: 2", "checkrebuild findings: 1", "checkrebuild -v",
		"Bundled libraries", "optional components", "if confirmed", "Choose a number", "+sensitive\\x1b[2J\\r\\u009b\\u202e"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %s", want, got)
		}
	}
	calls := f.stubs.CallsFor("diff")
	if len(calls) != 2 || !strings.HasSuffix(calls[0], "-- "+installed+" "+pending) || !strings.HasSuffix(calls[1], "/b.pacsave") {
		t.Fatalf("unexpected comparisons: %v", calls)
	}
	data, err := os.ReadFile(filepath.Join(state, "runs", "review.json"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("+sensitive")) || strings.Contains(stderr.String(), "+sensitive") {
		t.Fatal("diff leaked to saved state or stderr")
	}
	if strings.Contains(got, "need rebuild") || strings.Contains(got, "needing rebuild") {
		t.Fatalf("scanner finding presented as a required rebuild: %s", got)
	}
}

func TestReviewGates(t *testing.T) {
	f := newFakeFixture(t, "apt", false)
	f.stubs.WriteFile("example", "old")
	f.stubs.WriteFile("example.dpkg-dist", "new")
	f.stubs.WriteExit("sudo", 1, "", "")
	stop := make(chan struct{})
	close(stop)
	for _, tc := range []struct {
		name string
		args string
	}{
		{"check", "check"}, {"check JSON", "check --json"}, {"run JSON", "--only post-checks --json"},
		{"noninteractive", "--only post-checks --non-interactive"}, {"nonterminal input", "--only post-checks"},
		{"redirected output", "--only post-checks"}, {"skipped", "--only services"},
		{"failed", "run"}, {"interrupted", "--only post-checks"},
		{"enter", "--only post-checks"}, {"eof", "--only post-checks"}, {"missing diff", "--only post-checks"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, stderr bytes.Buffer
			diff := f.stubs.WriteExit("diff", 1, "secret\n", "")
			env := Env{
				Args: strings.Fields(tc.args), Stdin: strings.NewReader("1\n"), Stdout: &out, Stderr: &stderr,
				TTY: true, StdoutTTY: true, TendBin: f.tendBin, ConfigDriftRoot: f.stubs.StateDir,
			}
			wantCode := exitOK
			switch tc.name {
			case "nonterminal input":
				env.TTY = false
			case "redirected output":
				env.StdoutTTY = false
			case "failed":
				wantCode = exitFail
			case "interrupted":
				wantCode, env.StopAfterStage = exitFail, stop
			case "enter":
				env.Stdin = strings.NewReader("\n1\n")
			case "eof":
				env.Stdin = strings.NewReader("1")
			case "missing diff":
				if err := os.Remove(diff); err != nil {
					t.Fatal(err)
				}
			}
			if code := Run(t.Context(), env); code != wantCode {
				t.Fatalf("exit %d: %s\n%s", code, stderr.String(), out.String())
			}
			got := out.String()
			if tc.name != "skipped" && !strings.Contains(got, "example.dpkg-dist") {
				t.Errorf("missing config path in %s", got)
			}
			if strings.Contains(tc.args, "--json") && !json.Valid(out.Bytes()) {
				t.Errorf("invalid JSON: %s", got)
			}
			if strings.Contains(got, "View diff") != (tc.name == "enter" || tc.name == "eof") ||
				strings.Contains(got, "secret") || len(f.stubs.CallsFor("diff")) != 0 {
				t.Fatalf("unexpected review: %s", got)
			}
			if tc.name == "missing diff" && !strings.Contains(got, "diff not installed") {
				t.Fatalf("missing diagnostic: %s", got)
			}
			if tc.name == "eof" && !strings.HasSuffix(got, "\n") {
				t.Fatalf("unfinished prompt: %q", got)
			}
		})
	}
}

func TestReviewStopsAfterInput(t *testing.T) {
	f := newFakeFixture(t, "pacman", false)
	f.stubs.WriteFile("example", "old")
	f.stubs.WriteFile("example.pacnew", "new")
	f.stubs.WriteExit("diff", 1, "secret\n", "")
	stop := make(chan struct{})
	in := reviewInput{beforeRead: func() { close(stop) }, Reader: strings.NewReader("1\n")}
	var out bytes.Buffer
	code := Run(t.Context(), Env{
		Args: []string{"--only", "post-checks"}, Stdin: in, Stdout: &out,
		TTY: true, StdoutTTY: true, ConfigDriftRoot: f.stubs.StateDir, TendBin: f.tendBin, StopAfterStage: stop,
	})
	if code != exitOK || !strings.Contains(out.String(), "View diff") || len(f.stubs.CallsFor("diff")) != 0 {
		t.Fatalf("interruption during review: exit %d, %s", code, out.String())
	}
}

func TestReviewNumberedBackups(t *testing.T) {
	f := newFakeFixture(t, "pacman", false)
	f.stubs.WriteExit("diff", 1, "-new\n+old\n", "")
	installed := f.stubs.WriteFile("app.conf", "new")
	backup := f.stubs.WriteFile("app.conf.pacsave.1", "old")
	f.stubs.WriteFile("gone.conf.pacsave.2", "old")
	var out bytes.Buffer
	code := Run(t.Context(), Env{
		Args: []string{"--only", "post-checks"}, Stdin: strings.NewReader("1\n\n"), Stdout: &out,
		TTY: true, StdoutTTY: true, TendBin: f.tendBin, ConfigDriftRoot: f.stubs.StateDir,
	})
	got := out.String()
	calls := f.stubs.CallsFor("diff")
	if code != exitOK || len(calls) != 1 || !strings.HasSuffix(calls[0], "-- "+installed+" "+backup) ||
		!strings.Contains(got, `Cannot compare file 2 ("no installed counterpart")`) {
		t.Fatalf("exit %d, diff calls %v: %s", code, calls, got)
	}
}

func TestPartialConfigList(t *testing.T) {
	f := newFakeFixture(t, "pacman", false)
	for i := range 64 {
		f.stubs.WriteFile(fmt.Sprintf("%02d.pacnew", i), "")
	}
	const notice, summary = "more files may need review", "config files to review: 64"
	check := func(partial bool) {
		t.Helper()
		_, human, _ := f.run("check")
		_, run, _ := f.run("--only", "post-checks")
		if strings.Contains(human, notice) != partial || strings.Contains(run, notice) != partial ||
			!strings.Contains(run, summary) || strings.Contains(run, summary+" (incomplete list)") != partial {
			t.Errorf("want partial %v, got check:\n%s\nrun:\n%s", partial, human, run)
		}
		for _, args := range [][]string{{"check", "--json"}, {"--only", "post-checks", "--json"}} {
			_, out, _ := f.run(args...)
			var rep struct {
				Advisories map[string]json.RawMessage `json:"advisories"`
			}
			if err := json.Unmarshal([]byte(out), &rep); err != nil {
				t.Fatal(err)
			}
			var files []string
			if err := json.Unmarshal(rep.Advisories["pacnew_files"], &files); err != nil || len(files) != 64 {
				t.Errorf("%v: %d files, %v", args, len(files), err)
			}
			if got, ok := rep.Advisories["pacnew_partial"]; ok != partial || partial && string(got) != "true" {
				t.Errorf("%v: pacnew_partial %q, want present %v", args, got, partial)
			}
		}
	}
	check(false)
	f.stubs.WriteFile("zz.pacnew", "")
	check(true)
}

func TestStaleRebuildFindings(t *testing.T) {
	var out bytes.Buffer
	r := runner{stdout: tty.NewSafeWriter(&out)}
	r.printFileAdvisories(report.Advisories{
		RebuildStale: true, RebuildError: "scanner failed",
		RebuildPackages: []report.RebuildItem{{Package: "example"}},
	})
	got := out.String()
	if !strings.Contains(got, "scanner failed") || !strings.Contains(got, "checkrebuild findings: 1 (stale)") ||
		!strings.Contains(got, "  example\n") || strings.Contains(got, "if confirmed") {
		t.Fatalf("stale results without a hint: %s", got)
	}
}

func TestReviewSkipsUnusableFiles(t *testing.T) {
	f := newFakeFixture(t, "pacman", false)
	f.stubs.WriteExit("diff", 1, "unexpected", "")
	f.stubs.WriteFile("missing.pacsave", "saved")
	path := f.stubs.WriteFile("odd\n\x1b\u009b", "live")
	if err := os.Symlink(path, path+".pacnew"); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	code := Run(t.Context(), Env{
		Args: []string{"--only", "post-checks"}, Stdin: strings.NewReader("2\n"), Stdout: &out,
		TTY: true, StdoutTTY: true, TendBin: f.tendBin, ConfigDriftRoot: f.stubs.StateDir,
	})
	got := out.String()
	if code != exitOK || strings.Contains(got, "View diff") || strings.ContainsAny(got, "\x1b\u009b") ||
		!strings.Contains(got, "odd\\n\\x1b\\u009b") || !strings.Contains(got, "no installed counterpart") ||
		!strings.Contains(got, "not a regular file") || len(f.stubs.CallsFor("diff")) != 0 {
		t.Fatalf("exit %d: %s", code, got)
	}
}

func TestConfigPairUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read mode 000 files")
	}
	stubs := teststub.New(t)
	stubs.WriteFile("private", "live")
	path := stubs.WriteFile("private.pacnew", "pending")
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := configPair(path); err == nil || !strings.Contains(err.Error(), "cannot read") {
		t.Fatalf("unreadable file: %v", err)
	}
}

func TestConfigDiffResults(t *testing.T) {
	stubs := teststub.New(t)
	stubs.IsolatePATH()
	for _, tc := range []struct {
		exit              int
		out, stderr, want string
	}{
		{0, "", "", "No differences"},
		{1, "-\xe9\n+\xe8\n", "", "-\\xe9\n+\\xe8\n"},
		{1, strings.Repeat("+line\n", 201), "", "[diff truncated]"},
		{1, strings.Repeat("x", 65537), "", "[diff truncated]"},
		{2, "discard", "bad\x1b[2J\u009b", "bad\\x1b[2J\\u009b"},
	} {
		stubs.WriteExit("diff", tc.exit, tc.out, tc.stderr)
		var out bytes.Buffer
		r := runner{stdout: tty.NewSafeWriter(&out)}
		r.showConfigDiff(t.Context(), "installed", "saved")
		if !strings.Contains(out.String(), tc.want) || strings.Contains(out.String(), "discard") {
			t.Errorf("exit %d: got %.120q, want %q", tc.exit, out.String(), tc.want)
		}
	}
}
