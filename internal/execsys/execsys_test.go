package execsys

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/grunclepug/tend/internal/config"
	"github.com/grunclepug/tend/internal/report"
)

func TestParseArgsStrict(t *testing.T) {
	good := []struct {
		args []string
		op   string
		ops  []string
	}{
		{[]string{"-proto", "1", "-op", "probe"}, "probe", nil},
		{[]string{"-proto", "1", "-op", "pacman-upgrade"}, "pacman-upgrade", nil},
		{[]string{"-proto", "1", "-op", "apt-upgrade"}, "apt-upgrade", nil},
		{[]string{"-proto", "1", "-op", "containers"}, "containers", nil},
		{[]string{"-proto", "1", "-op", "reboot"}, "reboot", nil},
		{[]string{"-proto", "1", "-op", "pacman-deps", "--", "python>=3.12", "glibc>=1:2.39", "libfoo.so=2-64", "libFLAC.so=12-64", "libQt6Core.so"}, "pacman-deps", []string{"python>=3.12", "glibc>=1:2.39", "libfoo.so=2-64", "libFLAC.so=12-64", "libQt6Core.so"}},
		{[]string{"-proto", "1", "-op", "pacman-remove", "--", "pkg-a", "pkg_b"}, "pacman-remove", []string{"pkg-a", "pkg_b"}},
		{[]string{"-proto", "1", "-op", "pacman-install-aur", "--", "foo/foo-1.0-1-x86_64.pkg.tar.zst"}, "pacman-install-aur", []string{"foo/foo-1.0-1-x86_64.pkg.tar.zst"}},
	}
	for _, tc := range good {
		got, err := systemArgs.Parse(tc.args)
		if err != nil {
			t.Errorf("systemArgs.Parse(%v) unexpected err: %v", tc.args, err)
			continue
		}
		if got.Op != tc.op || !reflect.DeepEqual(got.Operands, tc.ops) {
			t.Errorf("systemArgs.Parse(%v) = %+v, want op=%s ops=%v", tc.args, got, tc.op, tc.ops)
		}
	}

	bad := [][]string{
		nil,
		{"-op", "probe"},
		{"-proto", "2", "-op", "probe"},
		{"-proto", "1", "-op", "probe", "extra"},
		{"-proto", "1", "-op", "pacman-upgrade", "--", "foo"},
		{"-proto", "1", "-op", "reboot", "--", "now"},
		{"-proto", "1", "-op", "containers", "--", "web"},
		// Repeated -op override attempt (must be rejected!).
		{"-proto", "1", "-op", "pacman-deps", "-op", "pacman-upgrade", "--", "foo"},
		{"-proto", "1", "-op", "pacman-deps", "foo"}, // missing --
		{"-proto", "1", "-op", "pacman-deps", "--"},  // empty operands
		{"-proto", "1", "-op", "pacman-deps", "--", "-Sy"},
		{"-proto", "1", "-op", "pacman-remove", "--", "--noconfirm"},
		{"-proto", "1", "-op", "pacman-install-aur", "--", "--overwrite=*"},
		{"-proto", "1", "-op", "unknown"},
	}
	for _, args := range bad {
		if got, err := systemArgs.Parse(args); err == nil {
			t.Errorf("systemArgs.Parse(%v) succeeded with %+v, want error", args, got)
		}
	}
}

func fakeDeps(t *testing.T, home string) (Deps, *[][]string, *[]string) {
	t.Helper()
	uid := os.Getuid()
	if uid == 0 {
		uid = 1000
	}
	uidStr := strconv.Itoa(uid)
	var calls [][]string
	var envs []string
	var out, errBuf bytes.Buffer
	d := Deps{
		GetEUID: func() int { return 0 },
		Getenv: func(k string) string {
			switch k {
			case "SUDO_USER":
				return "alice"
			case "SUDO_UID":
				return uidStr
			}
			return ""
		},
		LookupUID: func(id string) (*user.User, error) {
			if id != uidStr {
				return nil, user.UnknownUserIdError(0)
			}
			return &user.User{Uid: uidStr, Username: "alice", HomeDir: home}, nil
		},
		IsProxmox:    func() bool { return false },
		AptFetching:  func() bool { return false },
		StageBaseDir: t.TempDir(),
		RunCmd: func(name string, args []string, extraEnv []string, stderr io.Writer) error {
			calls = append(calls, append([]string{name}, args...))
			envs = append(envs, extraEnv...)
			return nil
		},
		Stdout: &out,
		Stderr: &errBuf,
	}
	return d, &calls, &envs
}

func TestRunOpsValidationAndCommands(t *testing.T) {
	home := t.TempDir()
	d, calls, envs := fakeDeps(t, home)

	// Non-root must fail.
	dNonRoot := d
	dNonRoot.GetEUID = func() int { return 1000 }
	if err := RunWithDeps([]string{"-proto", "1", "-op", "probe"}, dNonRoot); err == nil {
		t.Fatal("expected error when euid != 0")
	}

	// Probe succeeds.
	if err := RunWithDeps([]string{"-proto", "1", "-op", "probe"}, d); err != nil {
		t.Fatalf("probe failed: %v", err)
	}

	// pacman-upgrade.
	*calls = nil
	if err := RunWithDeps([]string{"-proto", "1", "-op", "pacman-upgrade"}, d); err != nil {
		t.Fatalf("pacman-upgrade: %v", err)
	}
	wantPac := [][]string{{"pacman", "-Syu", "--noconfirm"}}
	if !reflect.DeepEqual(*calls, wantPac) {
		t.Fatalf("calls = %v, want %v", *calls, wantPac)
	}

	// apt-upgrade on Debian/Ubuntu sets UCF/needrestart/dpkg flags.
	*calls, *envs = nil, nil
	if err := RunWithDeps([]string{"-proto", "1", "-op", "apt-upgrade"}, d); err != nil {
		t.Fatalf("apt-upgrade: %v", err)
	}
	if len(*calls) != 2 || (*calls)[0][0] != "apt-get" || (*calls)[0][1] != "update" || (*calls)[0][2] != "--error-on=any" {
		t.Fatalf("unexpected apt update call: %v", *calls)
	}
	if !strings.Contains(strings.Join((*calls)[1], " "), "--with-new-pkgs") || !strings.Contains(strings.Join((*calls)[1], " "), "DPkg::Lock::Timeout=120") {
		t.Fatalf("unexpected apt upgrade call: %v", (*calls)[1])
	}
	envJoined := strings.Join(*envs, " ")
	for _, want := range []string{"DEBIAN_FRONTEND=noninteractive", "UCF_FORCE_CONFFOLD=1", "NEEDRESTART_MODE=l"} {
		if !strings.Contains(envJoined, want) {
			t.Errorf("apt env missing %s in %q", want, envJoined)
		}
	}

	// apt-upgrade refuses Proxmox.
	dPVE := d
	dPVE.IsProxmox = func() bool { return true }
	if err := RunWithDeps([]string{"-proto", "1", "-op", "apt-upgrade"}, dPVE); err == nil || !strings.Contains(err.Error(), "Proxmox") {
		t.Fatalf("expected Proxmox refusal, got %v", err)
	}

	// pacman-deps accepts versioned specs, uppercase .so sonames, and .probe sentinel.
	*calls = nil
	if err := RunWithDeps([]string{"-proto", "1", "-op", "pacman-deps", "--", ".probe"}, d); err != nil {
		t.Fatalf("pacman-deps .probe failed: %v", err)
	}
	if len(*calls) != 0 {
		t.Fatalf("pacman-deps .probe must not invoke pacman, got %v", *calls)
	}
	if err := RunWithDeps([]string{"-proto", "1", "-op", "pacman-deps", "--", ".probe", "foo"}, d); err == nil {
		t.Fatal("expected rejection for .probe mixed with real operand")
	}
	if err := RunWithDeps([]string{"-proto", "1", "-op", "pacman-deps", "--", "python>=3.12", "libfoo.so=2-64", "libQt6Core.so=6-64"}, d); err != nil {
		t.Fatalf("pacman-deps valid: %v", err)
	}
	if err := RunWithDeps([]string{"-proto", "1", "-op", "pacman-deps", "--", "bad/pkg"}, d); err == nil {
		t.Fatal("expected rejection for slash in dep spec")
	}
	if err := RunWithDeps([]string{"-proto", "1", "-op", "pacman-deps", "--", "a b"}, d); err == nil {
		t.Fatal("expected rejection for space in dep spec")
	}

	// pacman-remove rejects versioned specs and invalid names.
	*calls = nil
	if err := RunWithDeps([]string{"-proto", "1", "-op", "pacman-remove", "--", "make-dep1"}, d); err != nil {
		t.Fatalf("pacman-remove valid: %v", err)
	}
	if err := RunWithDeps([]string{"-proto", "1", "-op", "pacman-remove", "--", "foo>=1"}, d); err == nil {
		t.Fatal("expected rejection for comparator in pacman-remove")
	}
}

func TestReboot(t *testing.T) {
	on, due := config.Reboot{Enabled: true}, func() (bool, string) { return true, "new kernel" }
	for name, tt := range map[string]struct {
		cfg     config.Reboot
		loadErr error
		due     func() (bool, string)
		busy    []report.Busy
		wantErr string
	}{
		"due":          {cfg: on, due: due},
		"not due":      {cfg: on, due: func() (bool, string) { return false, "" }, wantErr: "no restart is due"},
		"not allowed":  {due: due, wantErr: "doesn't allow restarts"},
		"busy":         {cfg: on, due: due, busy: []report.Busy{{Name: "apt", Reason: "upgrading"}}, wantErr: RebootBusy + "apt: upgrading"},
		"a wrong file": {loadErr: errors.New("only root can change"), due: due, wantErr: "only root can change"},
	} {
		d, calls, _ := fakeDeps(t, t.TempDir())
		d.LoadReboot = func(string) (config.Reboot, error) { return tt.cfg, tt.loadErr }
		d.RebootDue = tt.due
		d.SystemBusy = func(uid int) []report.Busy {
			if uid != os.Getuid() && os.Getuid() != 0 {
				t.Errorf("%s: the account that asks is %d", name, uid)
			}
			return tt.busy
		}
		err := RunWithDeps([]string{"-proto", "1", "-op", "reboot"}, d)
		if tt.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) || len(*calls) != 0 {
				t.Errorf("%s: err = %v, calls = %v", name, err, *calls)
			}
			continue
		}
		if want := [][]string{{"systemctl", "reboot", "--when=+5s"}}; err != nil || !reflect.DeepEqual(*calls, want) {
			t.Errorf("%s: err = %v, calls = %v, want %v", name, err, *calls, want)
		}
	}
}

func TestContainers(t *testing.T) {
	isActive := []string{"systemctl", "is-active", "--quiet", "docker.service"}
	for ending, silent := range map[string]bool{"exit 0": false, "exit 1": false, "exit 124": true, "exit 137": true, "kill -KILL $$": true, "kill -SEGV $$": false} {
		d, calls, _ := fakeDeps(t, t.TempDir())
		d.RunCmd = func(name string, args []string, _ []string, _ io.Writer) error {
			*calls = append(*calls, append([]string{name}, args...))
			if name == "systemctl" {
				return nil
			}
			return exec.Command("sh", "-c", ending).Run()
		}
		err := RunWithDeps([]string{"-proto", "1", "-op", "containers"}, d)
		if (err != nil) != (ending != "exit 0") || (err != nil && err.Error() == DockerSilent) != silent {
			t.Errorf("%s: err = %v", ending, err)
		}
		if want := [][]string{isActive, {"timeout", "-k", "5", "15", "/usr/bin/docker", "ps", "--all", "--format", dockerFormat}}; !reflect.DeepEqual(*calls, want) {
			t.Errorf("calls = %v, want %v", *calls, want)
		}
	}

	d, calls, _ := fakeDeps(t, t.TempDir())
	d.RunCmd = func(name string, args []string, _ []string, _ io.Writer) error {
		*calls = append(*calls, append([]string{name}, args...))
		return errors.New("exit status 3")
	}
	if err := RunWithDeps([]string{"-proto", "1", "-op", "containers"}, d); err == nil || !reflect.DeepEqual(*calls, [][]string{isActive}) {
		t.Errorf("Docker is asked although it isn't running: err = %v, calls = %v", err, *calls)
	}
}

func TestAptUpgradeWaitsForBusyLists(t *testing.T) {
	const (
		locked = "E: Could not get lock /var/lib/apt/lists/lock. It is held by process 122 (apt-get)\nE: Unable to lock directory /var/lib/apt/lists/\n"
		broken = "E: Failed to fetch http://127.0.0.1/dists/nope/InRelease  Unable to connect\n"
	)
	for _, tt := range []struct {
		name       string
		updates    []string // stderr of each apt-get update; empty succeeds, the last one repeats
		wantCalls  int      // apt-get update attempts
		wantWait   time.Duration
		wantStderr string
		wantErr    bool
	}{
		{name: "free", updates: []string{""}, wantCalls: 1},
		{name: "busy then free", updates: []string{locked, locked, ""}, wantCalls: 3, wantWait: 10 * time.Second, wantStderr: AptBusyNotice},
		{name: "always busy", updates: []string{locked}, wantCalls: 25, wantWait: 2 * time.Minute, wantStderr: AptBusyNotice + locked, wantErr: true},
		{name: "broken source", updates: []string{broken}, wantCalls: 1, wantStderr: broken, wantErr: true},
		{name: "busy then broken source", updates: []string{locked, broken}, wantCalls: 2, wantWait: 5 * time.Second, wantStderr: AptBusyNotice + broken, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d, _, _ := fakeDeps(t, t.TempDir())
			var stderr bytes.Buffer
			d.Stderr = &stderr
			updates, upgrades := 0, 0
			d.RunCmd = func(name string, args []string, extraEnv []string, stderr io.Writer) error {
				if args[0] == "upgrade" {
					upgrades++
					return nil
				}
				msg := tt.updates[min(updates, len(tt.updates)-1)]
				updates++
				if msg == "" {
					return nil
				}
				_, _ = io.WriteString(stderr, msg)
				return errors.New("exit status 100")
			}

			// The bubble's fake clock makes the pauses instant.
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				err := RunWithDeps([]string{"-proto", "1", "-op", "apt-upgrade"}, d)
				if (err != nil) != tt.wantErr {
					t.Errorf("err = %v, want error %v", err, tt.wantErr)
				}
				if waited := time.Since(start); waited != tt.wantWait {
					t.Errorf("waited %v, want %v", waited, tt.wantWait)
				}
			})
			wantUpgrades := 1
			if tt.wantErr {
				wantUpgrades = 0
			}
			if updates != tt.wantCalls || upgrades != wantUpgrades {
				t.Errorf("updates = %d, upgrades = %d, want %d and %d", updates, upgrades, tt.wantCalls, wantUpgrades)
			}
			if stderr.String() != tt.wantStderr {
				t.Errorf("stderr = %q, want %q", stderr.String(), tt.wantStderr)
			}
		})
	}
}

func TestAptUpgradeWaitsForDownloads(t *testing.T) {
	for _, tt := range []struct {
		name       string
		busy       time.Duration // how long another process holds the lock
		wantWait   time.Duration
		wantStderr string
	}{
		{name: "free"},
		{name: "busy", busy: 7 * time.Second, wantWait: 10 * time.Second, wantStderr: AptBusyNotice},
		{name: "always busy", busy: time.Hour, wantWait: 2 * time.Minute, wantStderr: AptBusyNotice},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d, calls, _ := fakeDeps(t, t.TempDir())
			var stderr bytes.Buffer
			d.Stderr = &stderr
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				d.AptFetching = func() bool { return time.Since(start) < tt.busy }
				if err := RunWithDeps([]string{"-proto", "1", "-op", "apt-upgrade"}, d); err != nil {
					t.Error(err)
				}
				if waited := time.Since(start); waited != tt.wantWait {
					t.Errorf("waited %v, want %v", waited, tt.wantWait)
				}
			})
			// The upgrade runs once in every case, and apt reports a lock that is still held.
			if len(*calls) != 2 || (*calls)[0][1] != "update" || (*calls)[1][1] != "upgrade" {
				t.Errorf("calls = %v, want one update and one upgrade", *calls)
			}
			if stderr.String() != tt.wantStderr {
				t.Errorf("stderr = %q, want %q", stderr.String(), tt.wantStderr)
			}
		})
	}
}

func TestRunPacmanInstallAURSecurity(t *testing.T) {
	home := t.TempDir()
	pkgDir := filepath.Join(home, ".cache", "aurlock", "pkg", "hello")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	goodPkg := filepath.Join(pkgDir, "hello-1.0-1-x86_64.pkg.tar.zst")
	if err := os.WriteFile(goodPkg, []byte("fake-pkg-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	d, calls, _ := fakeDeps(t, home)
	var stagedSeen string
	d.RunCmd = func(name string, args []string, extraEnv []string, stderr io.Writer) error {
		*calls = append(*calls, append([]string{name}, args...))
		stagedSeen = args[len(args)-1]
		data, err := os.ReadFile(stagedSeen)
		if err != nil {
			t.Errorf("staged file unreadable inside RunCmd: %v", err)
		}
		if string(data) != "fake-pkg-bytes" {
			t.Errorf("staged content = %q", string(data))
		}
		return nil
	}

	// pacman-install-aur .probe succeeds without invoking pacman or reading files.
	*calls = nil
	if err := RunWithDeps([]string{"-proto", "1", "-op", "pacman-install-aur", "--", ".probe"}, d); err != nil {
		t.Fatalf("pacman-install-aur .probe failed: %v", err)
	}
	if len(*calls) != 0 {
		t.Fatalf("pacman-install-aur .probe must not invoke pacman, got %v", *calls)
	}

	if err := RunWithDeps([]string{"-proto", "1", "-op", "pacman-install-aur", "--", "hello/hello-1.0-1-x86_64.pkg.tar.zst"}, d); err != nil {
		t.Fatalf("valid install-aur failed: %v", err)
	}
	if _, err := os.Stat(stagedSeen); !os.IsNotExist(err) {
		t.Errorf("staged file %s should be cleaned up after RunCmd", stagedSeen)
	}

	// Traversal / extra path segments rejected.
	for _, bad := range []string{
		"../outside.pkg.tar.zst",
		"hello/../evil.pkg.tar.zst",
		"a/b/c.pkg.tar.zst",
		"hello/notapkg.tar.gz",
	} {
		if err := RunWithDeps([]string{"-proto", "1", "-op", "pacman-install-aur", "--", bad}, d); err == nil {
			t.Errorf("expected rejection for %q", bad)
		}
	}

	// Symlink to outside file rejected.
	outside := filepath.Join(t.TempDir(), "evil.pkg.tar.zst")
	_ = os.WriteFile(outside, []byte("evil"), 0o644)
	symPath := filepath.Join(pkgDir, "sym-1.0-1-x86_64.pkg.tar.zst")
	if err := os.Symlink(outside, symPath); err != nil {
		t.Fatal(err)
	}
	if err := RunWithDeps([]string{"-proto", "1", "-op", "pacman-install-aur", "--", "hello/sym-1.0-1-x86_64.pkg.tar.zst"}, d); err == nil {
		t.Fatal("expected symlink AUR package to be rejected")
	}

	// FIFO rejected without hanging (O_NONBLOCK + IsRegular check).
	fifoPath := filepath.Join(pkgDir, "fifo-1.0-1-x86_64.pkg.tar.zst")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RunWithDeps([]string{"-proto", "1", "-op", "pacman-install-aur", "--", "hello/fifo-1.0-1-x86_64.pkg.tar.zst"}, d); err == nil {
		t.Fatal("expected FIFO AUR package to be rejected")
	}

	// Symlinked ~/.cache escaping home rejected by homeRoot.OpenRoot.
	escapeHome := t.TempDir()
	outsideCache := t.TempDir()
	_ = os.MkdirAll(filepath.Join(outsideCache, "aurlock", "pkg", "hello"), 0o755)
	_ = os.WriteFile(filepath.Join(outsideCache, "aurlock", "pkg", "hello", "hello-1.0-1-x86_64.pkg.tar.zst"), []byte("x"), 0o644)
	if err := os.Symlink(outsideCache, filepath.Join(escapeHome, ".cache")); err != nil {
		t.Fatal(err)
	}
	dEsc, _, _ := fakeDeps(t, escapeHome)
	if err := RunWithDeps([]string{"-proto", "1", "-op", "pacman-install-aur", "--", "hello/hello-1.0-1-x86_64.pkg.tar.zst"}, dEsc); err == nil {
		t.Fatal("expected symlinked ~/.cache escaping home to be rejected")
	}
}
