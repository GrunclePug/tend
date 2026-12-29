package app

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/rig/flock"

	"github.com/grunclepug/tend/internal/execsys"
	"github.com/grunclepug/tend/internal/report"
)

const (
	noInhibitors = `echo '{"type":"a(ssssuu)","data":[[["sleep","UPower","Pause","delay",0,1],["handle-power-key","desktop","Own keys","block",1000,2]]]}'`
	rebootOp     = "sudo -n /usr/bin/tend exec-system -proto 1 -op reboot"
)

// newRebootFixture is a machine that may restart, waits for it and has nothing to do.
func newRebootFixture(t *testing.T) *fakeFixture {
	t.Helper()
	f := newFakeFixture(t, "pacman", false)
	f.stubs.Write("busctl", noInhibitors)
	f.rebootFile = filepath.Join(f.base, "reboot.toml")
	f.writeReboot("enabled = true\n")
	f.process("1", "/sbin/init")
	return f
}

// process adds a process of this test's own account.
func (f *fakeFixture) process(pid string, args ...string) {
	f.t.Helper()
	dir := filepath.Join(f.root, "proc", pid)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cmdline"), []byte(strings.Join(args, "\x00")+"\x00"), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeFixture) writeReboot(content string) {
	f.t.Helper()
	if err := os.WriteFile(f.rebootFile, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// shutdownAt has systemd plan a shutdown.
func (f *fakeFixture) shutdownAt(at time.Time) {
	f.t.Helper()
	file := filepath.Join(f.root, "run/systemd/shutdown/scheduled")
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(file, fmt.Appendf(nil, "USEC=%d\nWARN_WALL=1\nMODE=reboot\n", at.UnixMicro()), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeFixture) reboot(args ...string) (int, rebootReport, string) {
	f.t.Helper()
	code, out, stderr := f.run(append([]string{"reboot", "--json"}, args...)...)
	var rep struct {
		rebootReport
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		f.t.Fatalf("exit %d: %v\n%s%s", code, err, out, stderr)
	}
	return code, rep.rebootReport, rep.Error
}

func (f *fakeFixture) rebooted() bool { return strings.Contains(f.calls(), "-op reboot") }

func TestReboot(t *testing.T) {
	f := newRebootFixture(t)
	if code, rep, _ := f.reboot("-n"); code != 0 || rep.Status != "free" || rep.Reason == "" || f.rebooted() {
		t.Errorf("-n: exit %d, %+v, calls:\n%s", code, rep, f.calls())
	}
	if code, rep, _ := f.reboot(); code != 0 || rep.Status != "restarting" || rep.Reason != "running kernel 6.18.0-arch1-1 replaced on disk" || len(rep.Busy) != 0 {
		t.Errorf("exit %d, %+v", code, rep)
	}
	if !slices.Contains(f.stubs.Calls(), rebootOp) {
		t.Errorf("calls:\n%s\nwant %s", f.calls(), rebootOp)
	}
	if _, out, _ := f.run("reboot"); !strings.HasPrefix(out, "restarting in a few seconds (running kernel") {
		t.Errorf("without --json: %q", out)
	}
}

func TestRebootIgnoresItsOwnAccount(t *testing.T) {
	f := newRebootFixture(t)
	f.process("7", "tend", "reboot", "--json")
	if _, rep, _ := f.reboot("-n"); rep.Status != "free" {
		t.Errorf("%+v", rep)
	}
}

func TestRebootWhenRootSeesItFirst(t *testing.T) {
	f := newRebootFixture(t)
	f.stubs.WriteLogged("sudo", `echo "sudo: unable to resolve host" >&2; echo "tend: `+execsys.RebootBusy+`apt: upgrading: 3 left" >&2; exit 1`)
	if code, rep, _ := f.reboot(); code != 0 || rep.Status != "busy" || !slices.Equal(rep.Busy, []report.Busy{{Name: "apt", Reason: "upgrading: 3 left"}}) {
		t.Errorf("exit %d, %+v", code, rep)
	}
}

func TestRebootStopsWhenAsked(t *testing.T) {
	f := newRebootFixture(t)
	stop := make(chan struct{})
	close(stop)
	f.stop = stop
	if code, rep, text := f.reboot(); code != 1 || rep.Status != "blocked" || !strings.Contains(text, "stopped") || f.rebooted() {
		t.Errorf("exit %d, %+v, error %q", code, rep, text)
	}
}

// After `tend reboot` has let go of the lock, no update may start for the few seconds that are left.
func TestNothingStartsBeforeAShutdown(t *testing.T) {
	f := newRebootFixture(t)
	f.shutdownAt(time.Now().Add(4 * time.Second))
	if code, out, _ := f.run("--non-interactive", "--json"); code == 0 || !strings.Contains(out, "the machine is about to go down") || strings.Contains(f.calls(), "pacman-upgrade") {
		t.Errorf("exit %d\n%s\ncalls:\n%s", code, out, f.calls())
	}
	f.shutdownAt(time.Now().Add(time.Hour))
	if _, out, _ := f.run("--non-interactive", "--json"); strings.Contains(out, "about to go down") {
		t.Errorf("an update doesn't start an hour before a planned shutdown:\n%s", out)
	}
}

func TestRebootStaysAway(t *testing.T) {
	for name, tt := range map[string]struct {
		prepare    func(f *fakeFixture)
		wantStatus string
		wantError  string
	}{
		"no file":             {func(f *fakeFixture) { os.Remove(f.rebootFile) }, "off", ""},
		"turned off":          {func(f *fakeFixture) { f.writeReboot("enabled = false\n") }, "off", ""},
		"only a list":         {func(f *fakeFixture) { f.writeReboot("[[busy]]\nname = \"a\"\nrun = [\"true\"]\n") }, "off", ""},
		"mistake in the file": {func(f *fakeFixture) { f.writeReboot("enabled = true\nbussy = []\n") }, "blocked", "bussy"},
		"others may write":    {func(f *fakeFixture) { os.Chmod(f.rebootFile, 0o666) }, "blocked", "only root can change"},
		"not due":             {func(f *fakeFixture) { f.stubs.Write("uname", `echo .`) }, "not_due", ""},
		"unknown kernel":      {func(f *fakeFixture) { f.stubs.Write("uname", `exit 1`) }, "not_due", ""},
		"no sudo rule": {func(f *fakeFixture) {
			f.stubs.WriteLogged("sudo", `echo "sudo: a password is required" >&2; exit 1`)
		}, "blocked", "sudo: a password is required"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRebootFixture(t)
			tt.prepare(f)
			code, rep, text := f.reboot()
			wantCode := 0
			if tt.wantError != "" {
				wantCode = 1
			}
			if code != wantCode || rep.Status != tt.wantStatus || !strings.Contains(text, tt.wantError) {
				t.Errorf("exit %d, %+v, error %q", code, rep, text)
			}
			if tt.wantError != "sudo: a password is required" && f.rebooted() {
				t.Errorf("it restarts anyway:\n%s", f.calls())
			}
		})
	}
	f := newRebootFixture(t)
	for _, args := range [][]string{{"now"}, {"--force"}} {
		if code, rep, _ := f.reboot(args...); code != 1 || rep.Status != "blocked" || f.rebooted() {
			t.Errorf("%v: exit %d, %+v", args, code, rep)
		}
	}
}

func TestRebootBusy(t *testing.T) {
	check := func(name, run string) string {
		return "enabled = true\n[[busy]]\nname = \"" + name + "\"\nrun = " + run + "\n"
	}
	hold := func(t *testing.T, path string) {
		t.Helper()
		lk, err := flock.AcquireBlocking(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { lk.Close() })
	}
	for name, tt := range map[string]struct {
		prepare func(t *testing.T, f *fakeFixture)
		want    []report.Busy
	}{
		"tend": {func(t *testing.T, f *fakeFixture) {
			hold(t, filepath.Join(f.homeDir, ".local", "state", "tend", "tend.lock"))
		}, []report.Busy{{Name: "tend", Reason: "already running (lock held)"}}},
		"arcus": {func(t *testing.T, f *fakeFixture) {
			hold(t, filepath.Join(f.homeDir, ".local", "state", "arcus", ".lock"))
		}, []report.Busy{{Name: "arcus", Reason: "already running (lock held)"}}},
		"pacman": {func(t *testing.T, f *fakeFixture) {
			f.stubs.WriteFile("pacman/db.lck", "")
		}, []report.Busy{{Name: "pacman", Reason: "its database is locked"}}},
		"pacman's lock is out of reach": {func(t *testing.T, f *fakeFixture) {
			f.stubs.Write("pacman-conf", `exit 1`)
		}, []report.Busy{{Name: "pacman", Reason: "can't tell where its database is: pacman-conf: exit status 1"}}},
		"it goes down already": {func(t *testing.T, f *fakeFixture) {
			f.shutdownAt(time.Now().Add(5 * time.Second))
		}, []report.Busy{{Name: "tend", Reason: "the machine is about to go down"}}},
		"told systemd": {func(t *testing.T, f *fakeFixture) {
			f.stubs.Write("busctl", `printf '%s\n' '{"type":"a(ssssuu)","data":[[["shutdown:sleep","apt","upgrading\nnow","block",0,1],["shutdown","session","saving","delay",0,2],["shutdown","backup","copying","block-weak",0,3]]]}'`)
		}, []report.Busy{{Name: "apt", Reason: "upgrading now"}, {Name: "backup", Reason: "copying"}}},
		"systemd doesn't answer": {func(t *testing.T, f *fakeFixture) {
			f.stubs.Write("busctl", `echo "no bus" >&2; exit 1`)
		}, []report.Busy{{Name: "systemd", Reason: "can't tell what a restart would interrupt: busctl: exit status 1: no bus"}}},
		"systemd says something else": {func(t *testing.T, f *fakeFixture) {
			f.stubs.Write("busctl", `echo '{"data":[]}'`)
		}, []report.Busy{{Name: "systemd", Reason: `can't tell what a restart would interrupt: unexpected answer from busctl: "{\"data\":[]}\n"`}}},
		"systemd says nothing": {func(t *testing.T, f *fakeFixture) {
			f.stubs.Write("busctl", `echo '{"data":[null]}'`)
		}, []report.Busy{{Name: "systemd", Reason: `can't tell what a restart would interrupt: unexpected answer from busctl: "{\"data\":[null]}\n"`}}},
		"systemd leaves out a mode": {func(t *testing.T, f *fakeFixture) {
			f.stubs.Write("busctl", `echo '{"data":[[["shutdown","a","b",null]]]}'`)
		}, []report.Busy{{Name: "systemd", Reason: `can't tell what a restart would interrupt: unexpected answer from busctl: "{\"data\":[[[\"shutdown\",\"a\",\"b\",null]]]}\n"`}}},
		"check": {func(t *testing.T, f *fakeFixture) {
			f.stubs.Write("backup-idle", `echo; echo "still copying"; echo more; exit 3`)
			f.writeReboot(check("backup", `["backup-idle"]`))
		}, []report.Busy{{Name: "backup", Reason: "still copying"}}},
		"silent check": {func(t *testing.T, f *fakeFixture) {
			f.stubs.Write("backup-idle", `exit 3`)
			f.writeReboot(check("backup", `["backup-idle"]`))
		}, []report.Busy{{Name: "backup", Reason: "exit status 3"}}},
		"check that prints only a color": {func(t *testing.T, f *fakeFixture) {
			f.stubs.Write("backup-idle", `printf '\033[0m\n'; exit 3`)
			f.writeReboot(check("backup", `["backup-idle"]`))
		}, []report.Busy{{Name: "backup", Reason: "exit status 3"}}},
		"check that prints only a zero byte": {func(t *testing.T, f *fakeFixture) {
			f.stubs.Write("backup-idle", `printf '\000'; exit 3`)
			f.writeReboot(check("backup", `["backup-idle"]`))
		}, []report.Busy{{Name: "backup", Reason: "exit status 3"}}},
		"other accounts can't be seen": {func(t *testing.T, f *fakeFixture) {
			f.root = "/dev/null"
		}, []report.Busy{{Name: "tend", Reason: "can't tell whether another account runs it: open /dev/null/proc/1/cmdline: not a directory"}}},
		"missing check": {func(t *testing.T, f *fakeFixture) {
			f.writeReboot(check("backup", `["not-there"]`))
		}, []report.Busy{{Name: "backup", Reason: `exec: "not-there": executable file not found in $PATH`}}},
		"hanging check": {func(t *testing.T, f *fakeFixture) {
			f.stubs.Write("backup-idle", `trap 'exit 0' TERM; while :; do sleep 0.1; done`)
			f.stubs.PassThrough("sleep")
			f.writeReboot(check("backup", `["backup-idle"]`) + "timeout = \"1s\"\n")
		}, []report.Busy{{Name: "backup", Reason: "no answer within 1s"}}},
		"something that starts during the checks": {func(t *testing.T, f *fakeFixture) {
			f.stubs.Write("slow", `: >"`+filepath.Join(f.stubs.StateDir, "pacman", "db.lck")+`"`)
			f.writeReboot(check("backup", `["slow"]`))
		}, []report.Busy{{Name: "pacman", Reason: "its database is locked"}}},
		"several": {func(t *testing.T, f *fakeFixture) {
			f.stubs.WriteFile("pacman/db.lck", "")
			f.stubs.Write("free", `exit 0`)
			f.stubs.Write("one", `echo "first" >&2; exit 1`)
			f.stubs.Write("two", `echo "second"; exit 1`)
			f.writeReboot("enabled = true\n[[busy]]\nname = \"a\"\nrun = [\"one\"]\n[[busy]]\nname = \"b\"\nrun = [\"free\"]\n[[busy]]\nname = \"c\"\nrun = [\"two\"]\n")
		}, []report.Busy{{Name: "a", Reason: "first"}, {Name: "c", Reason: "second"}, {Name: "pacman", Reason: "its database is locked"}}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRebootFixture(t)
			tt.prepare(t, f)
			for _, args := range [][]string{nil, {"-n"}} {
				code, rep, _ := f.reboot(args...)
				if code != 0 || rep.Status != "busy" || rep.Reason == "" || !slices.Equal(rep.Busy, tt.want) {
					t.Errorf("%v: exit %d, %+v, want %+v", args, code, rep, tt.want)
				}
			}
			if f.rebooted() {
				t.Errorf("it restarts anyway:\n%s", f.calls())
			}
		})
	}
}

func TestCheckSaysWhetherItMayRestart(t *testing.T) {
	f := newRebootFixture(t)
	for content, want := range map[string]bool{"enabled = true\n": true, "enabled = false\n": false, "enabled = maybe\n": true} {
		f.writeReboot(content)
		_, out, _ := f.run("check", "--json")
		var rep report.CheckReport
		if err := json.Unmarshal([]byte(out), &rep); err != nil {
			t.Fatal(err)
		}
		if rep.Features.Reboot != want {
			t.Errorf("%q: features.reboot is %v", content, rep.Features.Reboot)
		}
	}
}
