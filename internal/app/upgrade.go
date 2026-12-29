package app

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/grunclepug/rig/tty"
)

// upgradePacman upgrades the system on the terminal. Whoever started the update
// said yes to that, so pacman asks only if the upgrade would do more than bring
// newer versions and their dependencies, or if tend can't tell.
func (r *runner) upgradePacman(ctx context.Context) error {
	if err := r.runTTY("sudo", []string{"pacman", "-Sy"}); err != nil {
		return err
	}
	why, err := r.pacmanSurprise(ctx)
	if err != nil {
		why = "tend can't tell what the upgrade would do: " + err.Error()
	}
	if r.stopRequested() {
		return errors.New("stopped before the upgrade")
	}
	if why == "" {
		conflict, err := r.pacmanUnasked()
		if !conflict {
			return err
		}
		why = "the upgrade conflicts with an installed package"
	}
	r.logf("==> [packages] pacman asks, because %s", why)
	return r.runTTY("sudo", []string{"pacman", "-Su"})
}

// pacmanSurprise returns what the upgrade would do besides bringing newer
// versions and their dependencies, or "". pacman answers its own questions when
// it only prints the plan, so this has to find what they would be about:
// replacements, and which of several packages to take for a dependency. Without
// being asked it also goes back to an older version if a dependency needs that.
// A held package that is needed makes it fail to print a plan, and a conflict
// makes an upgrade without questions fail before it changes anything.
func (r *runner) pacmanSurprise(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var errs []error
	query := func(args ...string) string {
		out, stderr, err := r.runCaptured(ctx, nil, "pacman", args)
		if exit := (*exec.ExitError)(nil); args[0] == "-Qu" && errors.As(err, &exit) && exit.ExitCode() == 1 && out+stderr == "" {
			return "" // no updates
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("pacman %s: %s", args[0], firstErrLine(stderr, err)))
		}
		return out
	}
	planned := query("-Sup", "--print-format", "%n|%v|%R|%D")
	if planned == "" && len(errs) == 0 {
		return "", nil
	}
	installed, updates := query("-Qq"), query("-Qu")
	if err := errors.Join(errs...); err != nil {
		return "", err
	}
	have := map[string]bool{}
	for _, name := range strings.Fields(installed) {
		have[name] = true
	}
	newer := map[string]string{}
	for line := range strings.Lines(updates) { // name old -> new
		if f := strings.Fields(line); len(f) >= 4 {
			newer[f[0]] = f[3]
		}
	}
	var plan [][]string
	bare := func(dep string) string {
		if i := strings.IndexAny(dep, "<>="); i >= 0 {
			return dep[:i]
		}
		return dep
	}
	for line := range strings.Lines(planned) {
		f := strings.Split(strings.TrimSpace(line), "|")
		if len(f) != 4 {
			return "", fmt.Errorf("pacman -Sup: unexpected line %q", line)
		}
		plan = append(plan, f)
	}
	// What an update needs by name, directly or through another new package. What
	// only a package that was chosen needs doesn't tell that there was no choice.
	needed := map[string]bool{}
	for grew := true; grew; {
		grew = false
		for _, f := range plan {
			if !have[f[0]] && !needed[f[0]] {
				continue
			}
			for _, dep := range strings.Fields(f[3]) {
				grew = grew || !needed[bare(dep)]
				needed[bare(dep)] = true
			}
		}
	}
	for _, f := range plan {
		name, version := f[0], f[1]
		for _, old := range strings.Fields(f[2]) {
			if have[bare(old)] {
				return fmt.Sprintf("%s replaces %s", name, bare(old)), nil
			}
		}
		switch {
		case have[name] && newer[name] != version:
			return fmt.Sprintf("%s %s isn't an update that pacman -Qu lists", name, version), nil
		case !have[name] && !needed[name]:
			return fmt.Sprintf("%s is new, and may be one of several packages to choose from", name), nil
		}
	}
	return "", nil
}

// pacmanUnasked upgrades without questions and reports whether pacman refused
// because of conflicting packages, in which case nothing has changed.
func (r *runner) pacmanUnasked() (conflict bool, err error) {
	// pacman writes its errors to a file, not to a pipe. A pipe breaks when a
	// second Ctrl-C ends tend, and the next message would then kill pacman in
	// the middle of the transaction. The file isn't in /tmp, which is memory on
	// many systems and can be full.
	stderr, err := os.CreateTemp(r.tendStateDir(), "stderr-")
	if err != nil {
		return false, fmt.Errorf("a file for pacman's errors: %w", err)
	}
	defer stderr.Close()
	if err := os.Remove(stderr.Name()); err != nil {
		return false, err
	}
	cmd := exec.Command("sudo", "pacman", "-Su", "--noconfirm")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = r.env.Stdin, r.env.Stdout, stderr
	// pacman's exit code doesn't tell why it failed, and its messages are
	// translated.
	cmd.Env = r.childEnv("LC_ALL=C.UTF-8")
	if err := cmd.Start(); err != nil {
		return false, err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	terminal, _ := r.env.Stderr.(*os.File)
	onTerminal := terminal != nil && tty.IsTerminal(terminal)
	var seen bytes.Buffer
	for running := true; running; {
		select {
		case err = <-exited:
			running = false
		case <-time.After(100 * time.Millisecond):
		}
		news, _ := io.ReadAll(io.NewSectionReader(stderr, int64(seen.Len()), math.MaxInt64))
		seen.Write(news)
		if onTerminal { // sudo may have turned off that a line break goes back to the left
			news = bytes.ReplaceAll(news, []byte("\n"), []byte("\r\n"))
		}
		_, _ = r.env.Stderr.Write(news)
	}
	return err != nil && strings.Contains(seen.String(), "(conflicting dependencies)"), err
}

// arcusApplyArgs returns the arguments for arcus apply on the terminal: without
// a question for a plan that only adds or updates, if this arcus can do that.
func (r *runner) arcusApplyArgs(ctx context.Context) []string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	stdout, stderr, _ := r.runCaptured(ctx, nil, "arcus", []string{"apply", "--help"})
	if strings.Contains(stdout+stderr, "yes-to-routine") {
		return []string{"apply", "--yes-to-routine"}
	}
	return []string{"apply"}
}

// proceed asks on the terminal and takes Enter as a yes, unless it was typed
// before the question. The end of the input is a no.
func (r *runner) proceed() bool {
	if f, ok := r.env.Stdin.(*os.File); ok {
		const tcflsh, tciflush = 0x540b, 0
		_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), tcflsh, tciflush)
	}
	fmt.Fprint(r.stdout, "Proceed? [Y/n] ")
	line, err := bufio.NewReader(r.env.Stdin).ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true
	case "":
		return err == nil
	}
	return false
}
