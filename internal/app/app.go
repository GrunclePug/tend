// Package app implements the tend CLI subcommands and update pipeline.
package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/grunclepug/rig/tty"
	"github.com/grunclepug/rig/xdg"

	"github.com/grunclepug/tend/internal/config"
)

const (
	exitOK   = 0
	exitFail = 1
)

// Env holds injected process dependencies so tend can be tested end-to-end.
type Env struct {
	Args              []string
	Stdin             io.Reader
	Stdout            io.Writer
	Stderr            io.Writer
	TTY               bool
	StdoutTTY         bool
	ConfigDriftRoot   string // tests use a temporary directory instead of /etc
	Getenv            func(string) string
	Version           string
	TendBin           string // test override; production resolves os.Executable against /usr/bin/tend and /usr/local/bin/tend
	DualBinaryWarning string // test override for dual-binary advisory
	RebootFile        string // tests use a file of their own instead of config.RebootPath
	ProcDir           string // tests use a directory of their own instead of /proc
	StopAfterStage    <-chan struct{}
	Now               func() time.Time
	Hostname          func() (string, error)
	InsideUnitCgroup  func(unit string) bool
}

type runner struct {
	env        Env
	stdout     *tty.SafeWriter
	stderr     *tty.SafeWriter
	configHome string
	stateHome  string
	waitDelay  time.Duration

	checkpointFailed bool // a failed checkpoint has been logged
}

// Run dispatches a tend CLI invocation and returns the process exit code.
func Run(ctx context.Context, env Env) int {
	if env.Getenv == nil {
		env.Getenv = os.Getenv
	}
	if env.Now == nil {
		env.Now = time.Now
	}
	if env.Hostname == nil {
		env.Hostname = os.Hostname
	}
	if env.Version == "" {
		env.Version = "dev"
	}
	r := &runner{
		env:    env,
		stdout: tty.NewSafeWriter(env.Stdout),
		stderr: tty.NewSafeWriter(env.Stderr),
	}

	args := env.Args
	if len(args) == 0 {
		return r.runCmd(ctx, nil)
	}
	switch args[0] {
	case "run":
		return r.runCmd(ctx, args[1:])
	case "check":
		return r.checkCmd(ctx, args[1:])
	case "diff-aur":
		return r.diffAURCmd(ctx, args[1:])
	case "advise-aur":
		return r.adviseAURCmd(ctx, args[1:])
	case "approve-aur":
		return r.approveAURCmd(ctx, args[1:])
	case "dot-fetch":
		return r.dotFetchCmd(ctx, args[1:])
	case "containers":
		return r.containersCmd(ctx, args[1:])
	case "restart":
		return r.restartCmd(ctx, args[1:])
	case "reboot":
		return r.rebootCmd(ctx, args[1:])
	case "update":
		return r.updateCmd(ctx, args[1:])
	case "version", "-version", "--version":
		fmt.Fprintf(r.stdout, "tend %s\n", env.Version)
		return exitOK
	case "help", "-h", "--help":
		printUsage(r.stdout)
		return exitOK
	default:
		if strings.HasPrefix(args[0], "-") {
			return r.runCmd(ctx, args)
		}
		fmt.Fprintf(r.stderr, "tend: unknown command %q\n", args[0])
		printUsage(r.stderr)
		return exitFail
	}
}

func printUsage(w io.Writer) {
	fmt.Fprint(w, `usage: tend [command] [flags]

commands:
  run          run the configured multi-stage system update (default)
  check        read-only status check (packages, AUR, advisories, last run)
  diff-aur     show AUR package diff for <pkgbase> <commit> (requires aur = "aurlock")
  advise-aur   request AI second opinion for <pkgbase> <commit> (requires aur = "aurlock")
  approve-aur  approve (and optionally install + push) <pkgbase> <commit>
  dot-fetch    compare the dotfiles checkout with its upstream (--json)
  containers   list the Docker containers (--json)
  gate         forced command of an SSH key that may only keep this machine updated
  restart      restart a configured [[service]] by name (refused inside its cgroup)
  reboot       restart this machine if /etc/tend/reboot.toml allows it, it's due and nothing important runs
  update       checksum-verified self-update of standalone /usr/local/bin/tend
  version      print tend version
`)
}

func newCommandFlags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

func (r *runner) commandHelp(fs *flag.FlagSet, operands string) int {
	fmt.Fprintf(r.stdout, "usage: tend %s [flags]%s\n\n", fs.Name(), operands)
	w := tabwriter.NewWriter(r.stdout, 0, 0, 2, ' ', 0)
	fs.VisitAll(func(f *flag.Flag) {
		value, description := flag.UnquoteUsage(f)
		name := "-" + f.Name
		if len(f.Name) > 1 {
			name = "-" + name
		}
		if value != "" {
			name += " " + value
		}
		fmt.Fprintf(w, "  %s\t%s\n", name, description)
	})
	_ = w.Flush()
	return exitOK
}

func (r *runner) homeDir() string {
	if r.env.Getenv != nil {
		if h := r.env.Getenv("HOME"); h != "" {
			return h
		}
	}
	if h := os.Getenv("HOME"); h != "" {
		return h
	}
	h, _ := os.UserHomeDir()
	return h
}

func (r *runner) xdg() xdg.Resolver {
	return xdg.Resolver{Getenv: r.env.Getenv, Home: r.homeDir()}
}

func (r *runner) loadConfig() (config.Config, error) {
	configHome, err := r.xdg().ConfigHome()
	if err != nil {
		return config.Config{}, err
	}
	r.configHome = configHome
	return config.Load(r.homeDir(), configHome)
}

func (r *runner) resolveStateHome() error {
	var err error
	r.stateHome, err = r.xdg().StateHome()
	return err
}

func (r *runner) tendStateDir() string {
	if r.stateHome == "" {
		return ""
	}
	return filepath.Join(r.stateHome, "tend")
}

func (r *runner) arcusLockPath() string {
	return filepath.Join(r.stateHome, "arcus", ".lock")
}

func (r *runner) hostname() string {
	h, err := r.env.Hostname()
	if err != nil || strings.TrimSpace(h) == "" {
		return "unknown"
	}
	return strings.TrimSpace(h)
}

func (r *runner) stopRequested() bool {
	if r.env.StopAfterStage == nil {
		return false
	}
	select {
	case <-r.env.StopAfterStage:
		return true
	default:
		return false
	}
}

func (r *runner) writeJSON(v any) int {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		fmt.Fprintf(r.stderr, "tend: encode json: %v\n", err)
		return exitFail
	}
	data = append(data, '\n')
	_, _ = r.stdout.Write(data)
	return exitOK
}

func (r *runner) logf(format string, args ...any) {
	fmt.Fprintf(r.stderr, format+"\n", args...)
}

func genRunID(now time.Time) string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s-%s", now.UTC().Format("20060102T150405Z"), hex.EncodeToString(b[:]))
}

var (
	validPkgBaseRe = regexp.MustCompile(`^[a-z0-9@_+][a-z0-9@._+-]*$`)
	validCommitRe  = regexp.MustCompile(`^[0-9a-f]{40}$`)
	validPlanHash  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// runTTY executes a command attached directly to the user's terminal for
// interactive sessions. Never attaches a cancellable context so Ctrl-C or
// disconnects never SIGKILL a live pacman/dpkg transaction.
func (r *runner) runTTY(name string, args []string, extraEnv ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdin = r.env.Stdin
	cmd.Stdout = r.env.Stdout
	cmd.Stderr = r.env.Stderr
	cmd.Env = r.childEnv(extraEnv...)
	return cmd.Run()
}

// runCaptured executes a child with context cancellation in its own session
// (Setsid: true) with /dev/null stdin and bounded output capture (no 64 KiB
// line limit) with WaitDelay so background daemons inheriting stdout/stderr can
// never hang tend.lock forever.
func (r *runner) runCaptured(ctx context.Context, streamStderr io.Writer, name string, args []string, extraEnv ...string) (stdout, stderr string, err error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM); err == nil {
				return nil
			}
			return cmd.Process.Kill()
		}
		return nil
	}
	return r.execCaptured(cmd, streamStderr, extraEnv...)
}

// runCapturedUncancellable executes a child without context cancellation (for
// package manager, arcus, and aurlock transactions that must never receive
// SIGKILL mid-transaction).
func (r *runner) runCapturedUncancellable(streamStderr io.Writer, name string, args []string, extraEnv ...string) (stdout, stderr string, err error) {
	return r.execCaptured(exec.Command(name, args...), streamStderr, extraEnv...)
}

func (r *runner) execCaptured(cmd *exec.Cmd, streamStderr io.Writer, extraEnv ...string) (stdout, stderr string, err error) {
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	wd := r.waitDelay
	if wd <= 0 {
		wd = 5 * time.Second
	}
	cmd.WaitDelay = wd
	cmd.Env = r.childEnv(extraEnv...)
	outBuf := &cappedWriter{max: 4 << 20}
	errBuf := &cappedWriter{max: 4 << 20, mirror: streamStderr}
	cmd.Stdout = outBuf
	cmd.Stderr = errBuf
	waitErr := cmd.Run()
	if errors.Is(waitErr, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success() {
		waitErr = nil
	}
	return outBuf.String(), errBuf.String(), waitErr
}

type cappedWriter struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	max    int
	mirror io.Writer
}

func (cw *cappedWriter) Write(p []byte) (int, error) {
	if cw.mirror != nil {
		_, _ = cw.mirror.Write(p)
	}
	cw.mu.Lock()
	if cw.buf.Len() < cw.max {
		rem := cw.max - cw.buf.Len()
		if len(p) > rem {
			cw.buf.Write(p[:rem])
		} else {
			cw.buf.Write(p)
		}
	}
	cw.mu.Unlock()
	return len(p), nil
}

func (cw *cappedWriter) String() string {
	cw.mu.Lock()
	defer cw.mu.Unlock()
	return cw.buf.String()
}

// childEnv builds the environment for non-root child processes, appending
// ~/.local/bin to PATH (when it exists and is missing) so user updaters like
// codex/claude/aurlock advise behave identically over non-interactive SSH
// without shadowing system binaries in /usr/bin.
func (r *runner) childEnv(extraEnv ...string) []string {
	env := os.Environ()
	if os.Geteuid() != 0 {
		env = appendUserLocalBin(env, r.homeDir())
	}
	if len(extraEnv) > 0 {
		env = append(env, extraEnv...)
	}
	return env
}

func appendUserLocalBin(env []string, home string) []string {
	if home == "" {
		return env
	}
	localBin := filepath.Join(home, ".local", "bin")
	fi, err := os.Stat(localBin)
	if err != nil || !fi.IsDir() {
		return env
	}
	cleanLocal := filepath.Clean(localBin)
	out := make([]string, len(env))
	copy(out, env)
	for i, kv := range out {
		if !strings.HasPrefix(kv, "PATH=") {
			continue
		}
		val := kv[len("PATH="):]
		for entry := range strings.SplitSeq(val, string(os.PathListSeparator)) {
			if entry != "" && filepath.Clean(entry) == cleanLocal {
				return out
			}
		}
		if val == "" {
			out[i] = "PATH=" + cleanLocal
		} else {
			out[i] = "PATH=" + val + string(os.PathListSeparator) + cleanLocal
		}
		return out
	}
	return append(out, "PATH="+cleanLocal)
}
