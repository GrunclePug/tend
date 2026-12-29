// Package execsys implements `tend exec-system`, the tightly scoped root
// privilege boundary invoked through per-op sudoers rules.
package execsys

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	rigexecsys "github.com/grunclepug/rig/execsys"

	"github.com/grunclepug/tend/internal/config"
	"github.com/grunclepug/tend/internal/osbackend"
	"github.com/grunclepug/tend/internal/report"
)

const ProtocolVersion = "1"

// How long to wait for another apt process to release its lock.
const (
	aptBusyWait  = 2 * time.Minute
	aptBusyPause = 5 * time.Second
)

// AptBusyNotice is written to stderr each time apt-upgrade starts to wait.
const AptBusyNotice = "tend: apt is busy, waiting for it to finish\n"

// dockerFormat makes `docker ps` print six JSON strings for each container. It names every field,
// because {{json .}} would also measure their disks and print all labels.
const dockerFormat = `{{.Names|json}}{{.Image|json}}{{.State|json}}{{.Status|json}}{{.Ports|json}}{{"com.docker.compose.project"|.Label|json}}`

// The errors of containers that say how Docker is.
const (
	DockerSilent  = "docker doesn't answer" // it runs, but takes too long
	DockerStopped = "docker isn't running"
)

// RebootBusy starts the error of reboot that names what is running, and why.
const RebootBusy = "the machine is busy: "

var (
	pkgNameRe    = regexp.MustCompile(`^[a-z0-9@_+][a-z0-9@._+-]*$`)
	depSpecRe    = regexp.MustCompile(`^([a-z0-9@_+][a-z0-9@._+-]*|[A-Za-z0-9_+][A-Za-z0-9._+-]*\.so)((>=|<=|=|>|<)[A-Za-z0-9._:+-]+)?$`)
	aurRelPathRe = regexp.MustCompile(`^[a-z0-9@_+][a-z0-9@._+-]*/[^/]+\.pkg\.tar\.(zst|xz)$`)
)

// Deps allows injecting OS hooks for unit testing without root.
type Deps struct {
	GetEUID      func() int
	Getenv       func(string) string
	LookupUID    func(uid string) (*user.User, error)
	IsProxmox    func() bool
	AptFetching  func() bool // another process holds apt's download lock
	LoadReboot   func(home string) (config.Reboot, error)
	RebootDue    func() (bool, string)
	SystemBusy   func(uid int) []report.Busy
	StageBaseDir string // defaults to /var/tmp
	RunCmd       func(name string, args []string, extraEnv []string, stderr io.Writer) error
	Stdout       io.Writer
	Stderr       io.Writer
}

func defaultDeps(stdout, stderr io.Writer) Deps {
	return Deps{
		GetEUID:     os.Geteuid,
		Getenv:      os.Getenv,
		LookupUID:   user.LookupId,
		IsProxmox:   detectProxmoxRoot,
		AptFetching: aptFetching,
		LoadReboot: func(home string) (config.Reboot, error) {
			return config.LoadReboot(config.RebootPath, home, 0)
		},
		RebootDue: func() (bool, string) {
			backend, _ := osbackend.Detect()
			return osbackend.RebootDue(context.Background(), backend)
		},
		SystemBusy: func(uid int) []report.Busy {
			backend, _ := osbackend.Detect()
			return append(osbackend.SystemBusy(context.Background(), backend), osbackend.OtherAccountsBusy("/proc", uid)...)
		},
		StageBaseDir: "/var/tmp",
		RunCmd: func(name string, args []string, extraEnv []string, stderr io.Writer) error {
			bin := name
			switch name {
			case "pacman":
				bin = "/usr/bin/pacman"
			case "apt-get":
				bin = "/usr/bin/apt-get"
			case "systemctl":
				bin = "/usr/bin/systemctl"
			case "timeout":
				bin = "/usr/bin/timeout"
			}
			cmd := exec.Command(bin, args...)
			cmd.Env = append(os.Environ(), extraEnv...)
			cmd.Stdin = nil
			cmd.Stdout = stdout
			cmd.Stderr = stderr
			// Don't hang on a hook's leftover process that keeps a captured stderr open.
			cmd.WaitDelay = 5 * time.Second
			if err := cmd.Run(); !errors.Is(err, exec.ErrWaitDelay) {
				return err
			}
			return nil
		},
		Stdout: stdout,
		Stderr: stderr,
	}
}

// The flags and operand rules must match the per-operation sudoers rules.
var systemArgs = rigexecsys.Spec{
	Protocol: ProtocolVersion,
	Ops: map[string]rigexecsys.OpMode{
		"probe":              rigexecsys.OpNoOperands,
		"pacman-upgrade":     rigexecsys.OpNoOperands,
		"apt-upgrade":        rigexecsys.OpNoOperands,
		"containers":         rigexecsys.OpNoOperands,
		"reboot":             rigexecsys.OpNoOperands,
		"pacman-deps":        rigexecsys.OpOperands,
		"pacman-install-aur": rigexecsys.OpOperands,
		"pacman-remove":      rigexecsys.OpOperands,
	},
}

// Run executes `tend exec-system` with real OS dependencies.
func Run(args []string, stdout, stderr io.Writer) error {
	return RunWithDeps(args, defaultDeps(stdout, stderr))
}

// RunWithDeps executes `tend exec-system` with injected dependencies.
func RunWithDeps(args []string, d Deps) error {
	if d.GetEUID() != 0 {
		return errors.New("exec-system must be run as root via sudo")
	}
	parsed, err := systemArgs.Parse(args)
	if err != nil {
		return err
	}
	sudoUser := strings.TrimSpace(d.Getenv("SUDO_USER"))
	sudoUIDStr := strings.TrimSpace(d.Getenv("SUDO_UID"))
	if sudoUser == "" || sudoUser == "root" {
		return fmt.Errorf("exec-system: invalid SUDO_USER %q", sudoUser)
	}
	uidInt, err := strconv.Atoi(sudoUIDStr)
	if err != nil || uidInt <= 0 {
		return fmt.Errorf("exec-system: invalid SUDO_UID %q", sudoUIDStr)
	}
	u, err := d.LookupUID(sudoUIDStr)
	if err != nil || u == nil || u.Username != sudoUser || !filepath.IsAbs(u.HomeDir) {
		return fmt.Errorf("exec-system: SUDO_USER %q does not match SUDO_UID %q", sudoUser, sudoUIDStr)
	}

	switch parsed.Op {
	case "probe":
		fmt.Fprintln(d.Stdout, "ok")
		return nil

	case "pacman-upgrade":
		return d.RunCmd("pacman", []string{"-Syu", "--noconfirm"}, nil, d.Stderr)

	case "apt-upgrade":
		if d.IsProxmox != nil && d.IsProxmox() {
			return errors.New("exec-system: refusing apt-upgrade on Proxmox VE host (use pveupgrade / apt full-upgrade manually)")
		}
		aptEnv := []string{
			"DEBIAN_FRONTEND=noninteractive",
			"UCF_FORCE_CONFFOLD=1",
			"NEEDRESTART_MODE=l",
		}
		if err := aptUpdate(d, aptEnv); err != nil {
			return fmt.Errorf("apt-get update: %w", err)
		}
		upgradeArgs := []string{
			"upgrade",
			"--assume-yes",
			"--with-new-pkgs",
			"-o", "Dpkg::Options::=--force-confdef",
			"-o", "Dpkg::Options::=--force-confold",
			"-o", "DPkg::Lock::Timeout=120",
		}
		waitForAptDownloads(d)
		if err := d.RunCmd("apt-get", upgradeArgs, aptEnv, d.Stderr); err != nil {
			return fmt.Errorf("apt-get upgrade: %w", err)
		}
		return nil

	case "containers":
		// Whoever may use Docker's socket is as good as root, so this reads one fixed list. Asking would
		// start a Docker that only runs when somebody needs it.
		if err := d.RunCmd("systemctl", []string{"is-active", "--quiet", "docker.service"}, nil, d.Stderr); err != nil {
			return errors.New(DockerStopped)
		}
		err := d.RunCmd("timeout", []string{"-k", "5", "15", "/usr/bin/docker", "ps", "--all", "--format", dockerFormat}, nil, d.Stderr)
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			// timeout kills itself together with a Docker that ignores its first signal.
			st, _ := exit.Sys().(syscall.WaitStatus)
			if slices.Contains([]int{124, 137}, exit.ExitCode()) || st.Signaled() && st.Signal() == syscall.SIGKILL {
				return errors.New(DockerSilent)
			}
		}
		return err

	case "reboot":
		// Whether the machine may restart isn't up to the user, who has run its own checks. The looks
		// at pacman, systemd's locks and other accounts are repeated: something may have started since, and
		// older versions of systemd let root restart anyway.
		cfg, err := d.LoadReboot(u.HomeDir)
		if err != nil {
			return err
		}
		if !cfg.Enabled {
			return fmt.Errorf("exec-system: %s doesn't allow restarts", config.RebootPath)
		}
		if due, _ := d.RebootDue(); !due {
			return errors.New("exec-system: no restart is due")
		}
		if busy := d.SystemBusy(uidInt); len(busy) > 0 {
			return errors.New(RebootBusy + busy[0].Name + ": " + busy[0].Reason)
		}
		// The delay lets the answer get through before the network goes down.
		return d.RunCmd("systemctl", []string{"reboot", "--when=+5s"}, nil, d.Stderr)

	case "pacman-deps":
		if len(parsed.Operands) == 1 && parsed.Operands[0] == ".probe" {
			fmt.Fprintln(d.Stdout, "ok")
			return nil
		}
		for _, dep := range parsed.Operands {
			if len(dep) > 255 || !depSpecRe.MatchString(dep) {
				return fmt.Errorf("exec-system: invalid pacman dependency spec %q", dep)
			}
		}
		cmdArgs := append([]string{"-S", "--needed", "--asdeps", "--noconfirm", "--"}, parsed.Operands...)
		return d.RunCmd("pacman", cmdArgs, nil, d.Stderr)

	case "pacman-remove":
		for _, pkg := range parsed.Operands {
			if len(pkg) > 255 || !pkgNameRe.MatchString(pkg) {
				return fmt.Errorf("exec-system: invalid package name %q", pkg)
			}
		}
		cmdArgs := append([]string{"-Rns", "--noconfirm", "--"}, parsed.Operands...)
		return d.RunCmd("pacman", cmdArgs, nil, d.Stderr)

	case "pacman-install-aur":
		if len(parsed.Operands) == 1 && parsed.Operands[0] == ".probe" {
			fmt.Fprintln(d.Stdout, "ok")
			return nil
		}
		return runPacmanInstallAUR(parsed.Operands, u.HomeDir, uint32(uidInt), d)

	default:
		return fmt.Errorf("exec-system: unknown op %q", parsed.Op)
	}
}

// aptUpdate refreshes the package lists. While another process holds their
// lock, apt-get update fails at once (it ignores DPkg::Lock::Timeout), so try
// again until aptBusyWait is over. Only the last attempt's errors are printed.
func aptUpdate(d Deps, env []string) error {
	start := time.Now()
	for attempt := 1; ; attempt++ {
		var stderr bytes.Buffer
		err := d.RunCmd("apt-get", []string{"update", "--error-on=any"}, env, &stderr)
		// main scrubs the environment, so apt's messages are always in English.
		busy := err != nil && bytes.Contains(stderr.Bytes(), []byte("Could not get lock "))
		if !busy || time.Since(start) >= aptBusyWait {
			_, _ = d.Stderr.Write(stderr.Bytes())
			return err
		}
		if attempt == 1 {
			fmt.Fprint(d.Stderr, AptBusyNotice)
		}
		time.Sleep(aptBusyPause)
	}
}

// waitForAptDownloads waits up to aptBusyWait while another process holds apt's
// download lock, which DPkg::Lock::Timeout doesn't cover. The upgrade follows
// either way, and apt reports a lock that is still held or was taken since.
func waitForAptDownloads(d Deps) {
	start := time.Now()
	for waiting := false; time.Since(start) < aptBusyWait && d.AptFetching(); waiting = true {
		if !waiting {
			fmt.Fprint(d.Stderr, AptBusyNotice)
		}
		time.Sleep(aptBusyPause)
	}
}

func aptFetching() bool {
	f, err := os.Open("/var/cache/apt/archives/lock")
	if err != nil {
		return false
	}
	defer f.Close()
	lock := syscall.Flock_t{Type: syscall.F_WRLCK}
	err = syscall.FcntlFlock(f.Fd(), syscall.F_GETLK, &lock)
	return err == nil && lock.Type != syscall.F_UNLCK
}

func runPacmanInstallAUR(rels []string, sudoHome string, sudoUID uint32, d Deps) error {
	for _, rel := range rels {
		if len(rel) > 512 || !aurRelPathRe.MatchString(rel) || strings.Contains(rel, "..") {
			return fmt.Errorf("exec-system: invalid AUR package path %q", rel)
		}
	}
	homeRoot, err := os.OpenRoot(sudoHome)
	if err != nil {
		return fmt.Errorf("exec-system: open user home root: %w", err)
	}
	defer homeRoot.Close()

	root, err := homeRoot.OpenRoot(filepath.Join(".cache", "aurlock", "pkg"))
	if err != nil {
		return fmt.Errorf("exec-system: open AUR pkg root: %w", err)
	}
	defer root.Close()

	baseDir := d.StageBaseDir
	if baseDir == "" {
		baseDir = "/var/tmp"
	}
	stageDir, err := os.MkdirTemp(baseDir, "tend-aur-*")
	if err != nil {
		return fmt.Errorf("exec-system: create stage dir: %w", err)
	}
	defer os.RemoveAll(stageDir)
	if err := os.Chmod(stageDir, 0o700); err != nil {
		return err
	}

	var staged []string
	for i, rel := range rels {
		lst, err := root.Lstat(rel)
		if err != nil {
			return fmt.Errorf("exec-system: stat %s: %w", rel, err)
		}
		if !lst.Mode().IsRegular() {
			return fmt.Errorf("exec-system: %s is not a regular file", rel)
		}
		src, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			return fmt.Errorf("exec-system: open %s: %w", rel, err)
		}
		fst, err := src.Stat()
		if err != nil {
			src.Close()
			return fmt.Errorf("exec-system: fstat %s: %w", rel, err)
		}
		if !fst.Mode().IsRegular() {
			src.Close()
			return fmt.Errorf("exec-system: %s is not a regular file after open", rel)
		}
		if st, ok := fst.Sys().(*syscall.Stat_t); ok && st.Uid != sudoUID {
			src.Close()
			return fmt.Errorf("exec-system: %s owned by uid %d, want %d", rel, st.Uid, sudoUID)
		}

		dstPath := filepath.Join(stageDir, fmt.Sprintf("%02d-%s", i, filepath.Base(rel)))
		dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			src.Close()
			return fmt.Errorf("exec-system: create staged file: %w", err)
		}
		_, copyErr := io.Copy(dst, src)
		src.Close()
		closeErr := dst.Close()
		if copyErr != nil {
			return fmt.Errorf("exec-system: copy %s: %w", rel, copyErr)
		}
		if closeErr != nil {
			return closeErr
		}
		staged = append(staged, dstPath)
	}

	cmdArgs := append([]string{"-U", "--noconfirm", "--"}, staged...)
	return d.RunCmd("pacman", cmdArgs, nil, d.Stderr)
}

func detectProxmoxRoot() bool {
	if fi, err := os.Stat("/etc/pve"); err == nil && fi.IsDir() {
		return true
	}
	cmd := exec.Command("/usr/bin/dpkg-query", "-W", "-f=${Status}", "pve-manager")
	out, err := cmd.Output()
	return err == nil && strings.Contains(string(out), "install ok installed")
}
