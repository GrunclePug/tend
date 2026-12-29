package app

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"github.com/grunclepug/rig/tty"
)

// runTTY is run on a terminal on which nobody types anything.
func (f *fakeFixture) runTTY(args ...string) (int, string) {
	var out, errBuf bytes.Buffer
	code := Run(f.t.Context(), Env{
		Args: args, Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errBuf, TTY: true,
		ConfigDriftRoot: f.stubs.StateDir, TendBin: f.tendBin, RebootFile: f.rebootFile, Root: f.root,
		StopAfterStage: f.stop, Hostname: func() (string, error) { return "testbox", nil },
		InsideUnitCgroup: func(string) bool { return false },
	})
	return code, errBuf.String()
}

func TestPacmanAsksOnlyAboutSurprises(t *testing.T) {
	const sync, unasked, asked = "sudo pacman -Sy", "sudo pacman -Su --noconfirm", "sudo pacman -Su"
	for _, tc := range []struct {
		name string
		plan string // of pacman -Sup
		fail string // a case branch of the fakes
		want []string
		why  string
		code int
	}{
		{name: "upgrades", plan: "new-dep|1-1||glibc\nlinux|2-1||new-dep>=1 glibc\nfoo|3-1|not-installed old-lib-git|", want: []string{sync, unasked}},
		{name: "nothing to do", want: []string{sync, unasked}},
		{name: "replaces", plan: "linux|2-1||\nnew-lib|1-1|other old-lib<2|", want: []string{sync, asked}, why: "new-lib replaces old-lib"},
		{name: "older", plan: "old-lib|1-1||\nlinux|2-1||old-lib=1", want: []string{sync, asked}, why: "old-lib 1-1 isn't an update"},
		{name: "older than the update", plan: "linux|1-9||", want: []string{sync, asked}, why: "linux 1-9 isn't an update"},
		{name: "one of several", plan: "prov-a|1-1||\nlinux|2-1||virt", want: []string{sync, asked}, why: "prov-a is new, and may be one of several"},
		{name: "one of several, needed by its own dependency", plan: "prov-a-data|1-1||prov-a\nprov-a|1-1||prov-a-data\nlinux|2-1||virt",
			want: []string{sync, asked}, why: "prov-a"},
		{name: "new through a new one", plan: "b|1-1||\na|1-1||b\nlinux|2-1||a", want: []string{sync, unasked}},
		{name: "unreadable", plan: ":: something new", want: []string{sync, asked}, why: "unexpected line"},
		{name: "held but needed", fail: "pacman:-Sup", want: []string{sync, asked}, why: "can't tell what the upgrade would do: pacman -Sup: error: broken"},
		{name: "failing list", plan: "linux|2-1||", fail: "pacman:-Qq", want: []string{sync, asked}, why: "can't tell"},
		{name: "failing updates", plan: "linux|2-1||", fail: "pacman:-Qu", want: []string{sync, asked}, why: "can't tell"},
		{name: "conflict", fail: "sudo:*-Su*--noconfirm", want: []string{sync, unasked, asked}, why: "conflicts with an installed package"},
		{name: "other failure", fail: "sudo:*-Su*", want: []string{sync, unasked}, code: exitFail},
		{name: "failing sync", fail: "sudo:*-Sy", want: []string{sync}, code: exitFail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeFixture(t, "pacman", false)
			fail := func(tool, message string) string {
				name, pattern, _ := strings.Cut(tc.fail, ":")
				if name != tool {
					return ""
				}
				return "case \"$*\" in " + pattern + "*) echo '" + message + "' >&2; exit 1 ;; esac\n"
			}
			message := "error: failed to prepare transaction (conflicting dependencies)"
			if tc.name != "conflict" {
				message = "error: failed to commit transaction (conflicting files)"
			}
			f.stubs.WriteLogged("sudo", fail("sudo", message)+"exit 0")
			updates := "printf 'linux 1-1 -> 2-1\\nfoo 2-1 -> 3-1 [ignored]\\n'"
			if tc.plan == "" {
				updates = "exit 1"
			}
			f.stubs.WriteLogged("pacman", fail("pacman", "error: broken")+`case $1 in
-Sup) printf %s '`+tc.plan+`' ;;
-Qq) printf 'linux\nold-lib\nfoo\n' ;;
-Qu) `+updates+` ;;
esac`)
			code, stderr := f.runTTY("--only", "packages")
			var got []string
			for _, c := range f.stubs.CallsFor("sudo") {
				if strings.Contains(c, "pacman -S") {
					got = append(got, "sudo "+strings.TrimPrefix(c, "sudo "))
				}
			}
			if !slices.Equal(got, tc.want) || code != tc.code {
				t.Errorf("exit %d, calls %q, want %d, %q\n%s", code, got, tc.code, tc.want, stderr)
			}
			if asks := strings.Contains(stderr, "pacman asks, because "); asks != (tc.why != "") || !strings.Contains(stderr, tc.why) {
				t.Errorf("reason: want %q in\n%s", tc.why, stderr)
			}
		})
	}
}

// pacman's errors show up while it runs, and it can't die from a broken pipe if
// tend ends before it does.
func TestPacmanErrorsDoNotGoThroughAPipe(t *testing.T) {
	f := newFakeFixture(t, "pacman", false)
	saw := filepath.Join(f.stubs.StateDir, "saw")
	f.stubs.Write("sudo", `case "$*" in *-Su*) ;; *) exit 0 ;; esac
echo "warning: from pacman" >&2
if [ -p /proc/self/fd/2 ]; then echo "a pipe"; else echo "a file"; fi
for i in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20; do
	[ -e '`+saw+`' ] && { echo "seen while it ran"; break; }
	/bin/sleep 0.1
done`)
	var stdout, stderr bytes.Buffer
	r := &runner{env: Env{Stdin: strings.NewReader(""), Stdout: &stdout, Stderr: writerFunc(func(p []byte) (int, error) {
		if bytes.Contains(p, []byte("from pacman")) {
			_ = os.WriteFile(saw, nil, 0o644)
		}
		stderr.Write(p)
		return 0, io.ErrClosedPipe // like a terminal that is gone
	})}}
	if conflict, err := r.pacmanUnasked(); conflict || err != nil {
		t.Fatal(conflict, err)
	}
	if got := stdout.String(); got != "a file\nseen while it ran\n" {
		t.Errorf("pacman's stderr was %q", got)
	}
	if got := stderr.String(); got != "warning: from pacman\n" {
		t.Errorf("shown %q", got)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// An interrupt that pacman didn't see still stops before the upgrade.
func TestInterruptBeforeTheUpgrade(t *testing.T) {
	f := newFakeFixture(t, "pacman", false)
	stop := make(chan struct{})
	close(stop)
	r := &runner{env: Env{Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard, StopAfterStage: stop},
		stderr: tty.NewSafeWriter(io.Discard)}
	if err := r.upgradePacman(t.Context()); err == nil {
		t.Error("the upgrade went on")
	}
	if got := f.stubs.CallsFor("sudo"); len(got) != 1 {
		t.Errorf("calls %q", got)
	}
}

func TestAptUpgradeDoesNotAsk(t *testing.T) {
	f := newFakeFixture(t, "apt", false)
	if code, stderr := f.runTTY("--only", "packages"); code != exitOK {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if calls := f.calls(); !slices.Contains(strings.Split(calls, "\n"), "sudo apt-get upgrade --with-new-pkgs --no-auto-remove -y") {
		t.Errorf("calls:\n%s", calls)
	}
}

func TestArcusAsksOnlyAboutSurprises(t *testing.T) {
	for _, tc := range []struct{ name, help, update, want string }{
		{"current", "usage: arcus apply [-y | --yes-to-routine]", "", "arcus apply --yes-to-routine"},
		{"without the flag", "usage: arcus apply [-y]", "", "arcus apply"},
		{"outdated", "--yes-to-routine", "Update arcus from 1 to 2", "arcus update -y|arcus apply --yes-to-routine"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeFixture(t, "pacman", true)
			f.stubs.WriteLogged("arcus", `case "$*" in
"apply --help") echo '`+tc.help+`' >&2 ;;
"update -n") echo '`+tc.update+`' ;;
esac`)
			if code, stderr := f.runTTY("--only", "arcus"); code != exitOK {
				t.Fatalf("exit %d: %s", code, stderr)
			}
			var got []string
			for _, c := range f.stubs.CallsFor("arcus") {
				if c = "arcus " + strings.TrimPrefix(c, "arcus "); strings.Contains(c, "apply") && !strings.Contains(c, "--help") || strings.HasSuffix(c, "update -y") || strings.HasSuffix(c, "update") {
					got = append(got, c)
				}
			}
			if strings.Join(got, "|") != tc.want {
				t.Errorf("calls %q, want %q", got, tc.want)
			}
		})
	}
}

// What an unattended run starts hasn't changed.
func TestUnattendedUpgradeStaysAsItWas(t *testing.T) {
	for backend, op := range map[string]string{"pacman": "pacman-upgrade", "apt": "apt-upgrade"} {
		f := newFakeFixture(t, backend, false)
		for _, args := range [][]string{{"--only", "packages", "--non-interactive"}, {"--only", "packages", "--json"}, {"--only", "packages"}} {
			f.stubs.ResetLog()
			if code, _, stderr := f.run(args...); code != exitOK {
				t.Fatalf("%v: exit %d: %s", args, code, stderr)
			}
			exec := " " + BinPathUsr + " exec-system -proto 1 -op "
			calls := f.calls()
			if strings.Count(calls, "exec-system") != 2 || !strings.Contains(calls, exec+"probe") || !strings.Contains(calls, "-n"+exec+op) ||
				strings.Contains(calls, "-Su") || strings.Contains(calls, "upgrade --with-new-pkgs") {
				t.Errorf("%s %v:\n%s", backend, args, calls)
			}
		}
	}
}

func TestProceed(t *testing.T) {
	r := &runner{stdout: tty.NewSafeWriter(io.Discard)}
	for input, want := range map[string]bool{"\n": true, "y\n": true, " Yes\n": true, "n\n": false, "x\n": false, "": false, "y": true} {
		r.env.Stdin = strings.NewReader(input)
		if got := r.proceed(); got != want {
			t.Errorf("proceed with %q = %v, want %v", input, got, want)
		}
	}

	// What was typed before the question doesn't count.
	ptmx, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Skip(err)
	}
	defer ptmx.Close()
	var n, unlock uint32
	for req, arg := range map[uintptr]*uint32{syscall.TIOCGPTN: &n, syscall.TIOCSPTLCK: &unlock} {
		if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, ptmx.Fd(), req, uintptr(unsafe.Pointer(arg))); errno != 0 {
			t.Fatal(errno)
		}
	}
	terminal, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer terminal.Close()
	ptmx.WriteString("\n\n")
	out, w := io.Pipe()
	go func() {
		_, _ = io.ReadFull(out, make([]byte, len("Proceed? [Y/n] ")))
		ptmx.WriteString("n\n")
	}()
	r.env.Stdin, r.stdout = terminal, tty.NewSafeWriter(w)
	if r.proceed() {
		t.Error("an Enter from before the question counted")
	}
}
