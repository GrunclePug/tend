// Package execsys implements `tend exec-system`, the tightly scoped root
// privilege boundary invoked through per-op sudoers rules.
package execsys

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
)

const ProtocolVersion = "1"

var (
	pkgNameRe    = regexp.MustCompile(`^[a-z0-9@_+][a-z0-9@._+-]*$`)
	depSpecRe    = regexp.MustCompile(`^([a-z0-9@_+][a-z0-9@._+-]*|[A-Za-z0-9_+][A-Za-z0-9._+-]*\.so)((>=|<=|=|>|<)[A-Za-z0-9._:+-]+)?$`)
	aurRelPathRe = regexp.MustCompile(`^[a-z0-9@_+][a-z0-9@._+-]*/[^/]+\.pkg\.tar\.(zst|xz)$`)
)

// ScrubEnv clears the process environment to a fixed safe root baseline.
// Called at startup in main() before anything else when euid == 0 and running exec-system.
func ScrubEnv() (sudoUser, sudoUID string) {
	sudoUser = os.Getenv("SUDO_USER")
	sudoUID = os.Getenv("SUDO_UID")
	os.Clearenv()
	_ = os.Setenv("PATH", "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
	_ = os.Setenv("HOME", "/root")
	_ = os.Setenv("LC_ALL", "C.UTF-8")
	if sudoUser != "" {
		_ = os.Setenv("SUDO_USER", sudoUser)
	}
	if sudoUID != "" {
		_ = os.Setenv("SUDO_UID", sudoUID)
	}
	return sudoUser, sudoUID
}

// Deps allows injecting OS hooks for unit testing without root.
type Deps struct {
	GetEUID      func() int
	Getenv       func(string) string
	LookupUID    func(uid string) (*user.User, error)
	IsProxmox    func() bool
	StageBaseDir string // defaults to /var/tmp
	RunCmd       func(name string, args []string, extraEnv []string) error
	Stdout       io.Writer
	Stderr       io.Writer
}

func defaultDeps(stdout, stderr io.Writer) Deps {
	return Deps{
		GetEUID:      os.Geteuid,
		Getenv:       os.Getenv,
		LookupUID:    user.LookupId,
		IsProxmox:    detectProxmoxRoot,
		StageBaseDir: "/var/tmp",
		RunCmd: func(name string, args []string, extraEnv []string) error {
			bin := name
			switch name {
			case "pacman":
				bin = "/usr/bin/pacman"
			case "apt-get":
				bin = "/usr/bin/apt-get"
			}
			cmd := exec.Command(bin, args...)
			cmd.Env = append(os.Environ(), extraEnv...)
			cmd.Stdin = nil
			cmd.Stdout = stdout
			cmd.Stderr = stderr
			return cmd.Run()
		},
		Stdout: stdout,
		Stderr: stderr,
	}
}

// ParsedArgs is the strictly positional parse of `tend exec-system` args.
type ParsedArgs struct {
	Proto    string
	Op       string
	Operands []string
}

// ParseArgs strictly parses positional argv without flag.FlagSet so repeated
// `-op` flags can never override a sudoers-matched first `-op`.
//
// Zero-arg ops:  ["-proto", "1", "-op", <op>]
// Operand ops:   ["-proto", "1", "-op", <op>, "--", <operands...>]
func ParseArgs(args []string) (ParsedArgs, error) {
	if len(args) < 4 || args[0] != "-proto" || args[2] != "-op" {
		return ParsedArgs{}, errors.New("exec-system: expected -proto 1 -op <op> [-- <operands...>]")
	}
	proto := args[1]
	if proto != ProtocolVersion {
		return ParsedArgs{}, fmt.Errorf("exec-system: unsupported protocol %q (want %s)", proto, ProtocolVersion)
	}
	op := args[3]
	switch op {
	case "probe", "pacman-upgrade", "apt-upgrade":
		if len(args) != 4 {
			return ParsedArgs{}, fmt.Errorf("exec-system: %s takes no extra arguments", op)
		}
		return ParsedArgs{Proto: proto, Op: op}, nil
	case "pacman-deps", "pacman-install-aur", "pacman-remove":
		if len(args) < 6 || args[4] != "--" {
			return ParsedArgs{}, fmt.Errorf("exec-system: %s requires '-- <operands...>'", op)
		}
		operands := args[5:]
		for _, a := range operands {
			if a == "" || strings.HasPrefix(a, "-") {
				return ParsedArgs{}, fmt.Errorf("exec-system: invalid operand %q", a)
			}
		}
		return ParsedArgs{Proto: proto, Op: op, Operands: operands}, nil
	default:
		return ParsedArgs{}, fmt.Errorf("exec-system: unknown op %q", op)
	}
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
	parsed, err := ParseArgs(args)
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
		return d.RunCmd("pacman", []string{"-Syu", "--noconfirm"}, nil)

	case "apt-upgrade":
		if d.IsProxmox != nil && d.IsProxmox() {
			return errors.New("exec-system: refusing apt-upgrade on Proxmox VE host (use pveupgrade / apt full-upgrade manually)")
		}
		aptEnv := []string{
			"DEBIAN_FRONTEND=noninteractive",
			"UCF_FORCE_CONFFOLD=1",
			"NEEDRESTART_MODE=l",
		}
		if err := d.RunCmd("apt-get", []string{"update", "--error-on=any"}, aptEnv); err != nil {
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
		if err := d.RunCmd("apt-get", upgradeArgs, aptEnv); err != nil {
			return fmt.Errorf("apt-get upgrade: %w", err)
		}
		return nil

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
		return d.RunCmd("pacman", cmdArgs, nil)

	case "pacman-remove":
		for _, pkg := range parsed.Operands {
			if len(pkg) > 255 || !pkgNameRe.MatchString(pkg) {
				return fmt.Errorf("exec-system: invalid package name %q", pkg)
			}
		}
		cmdArgs := append([]string{"-Rns", "--noconfirm", "--"}, parsed.Operands...)
		return d.RunCmd("pacman", cmdArgs, nil)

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
	return d.RunCmd("pacman", cmdArgs, nil)
}

func detectProxmoxRoot() bool {
	if fi, err := os.Stat("/etc/pve"); err == nil && fi.IsDir() {
		return true
	}
	cmd := exec.Command("/usr/bin/dpkg-query", "-W", "-f=${Status}", "pve-manager")
	out, err := cmd.Output()
	return err == nil && strings.Contains(string(out), "install ok installed")
}
