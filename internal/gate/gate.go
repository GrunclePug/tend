// Package gate is `tend gate`, the forced command for an SSH key that may keep a machine updated
// and do nothing else. A line in authorized_keys turns it on:
//
//	restrict,command="/usr/bin/tend gate" ssh-ed25519 AAAA... backplane
//
// sshd then starts the gate whatever the client asks for, and leaves the client's command line in
// SSH_ORIGINAL_COMMAND. The gate knows every command it lets through, flag by flag. It builds the
// arguments anew and starts the program itself, so no shell ever reads what the client sent.
package gate

import (
	"errors"
	"fmt"
	"io"
	"log/syslog"
	"os"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/grunclepug/tend/internal/config"
	"github.com/grunclepug/tend/internal/report"
)

const (
	maxLine = 4096

	// The exit statuses a shell uses. Backplane takes 127 for "isn't installed".
	exitRefused  = 126
	exitNotFound = 127
)

// form is one kind of command that is let through.
type form struct {
	verb     string
	need     []string            // flags that have to be there
	may      []string            // flags that may be there
	operands []func(string) bool // what follows "--"
	changes  bool                // it can change the machine, so --read-only refuses it
}

var (
	arcusForms = []form{
		{verb: "status", need: []string{"json"}, may: []string{"probe-sudo"}},
		{verb: "apply", need: []string{"n", "json"}},
		{verb: "on", need: []string{"n", "json"}, operands: ops(isModule)},
		{verb: "off", need: []string{"n", "json"}, operands: ops(isModule)},
		{verb: "rollback", need: []string{"n", "json"}, operands: ops(isCommit)},
		{verb: "apply", need: []string{"non-interactive", "plan-hash"}, changes: true},
		{verb: "on", need: []string{"non-interactive", "plan-hash"}, operands: ops(isModule), changes: true},
		{verb: "off", need: []string{"non-interactive", "plan-hash"}, operands: ops(isModule), changes: true},
		{verb: "rollback", need: []string{"non-interactive", "plan-hash"}, operands: ops(isCommit), changes: true},
	}
	tendForms = []form{
		{verb: "check", need: []string{"json"}, may: []string{"probe-sudo", "run-id"}},
		{verb: "diff-aur", need: []string{"json"}, operands: ops(isPkgBase, isCommit)},
		{verb: "dot-fetch", need: []string{"json"}},
		{verb: "containers", need: []string{"json"}},
		{verb: "run", need: []string{"non-interactive", "json", "run-id", "only"}, changes: true},
		{
			verb: "run", need: []string{"non-interactive", "json", "run-id"},
			may: []string{"dot-rev", "skip", "apply-safe-arcus", "approve-clean"}, changes: true,
		},
		{verb: "approve-aur", need: []string{"json"}, may: []string{"network"}, operands: ops(isPkgBase, isCommit), changes: true},
		// It changes nothing, but it starts a program that costs money and reads the network.
		{verb: "advise-aur", need: []string{"json"}, operands: ops(isPkgBase, isCommit), changes: true},
		{verb: "restart", need: []string{"json"}, operands: ops(config.ValidName), changes: true},
		// This one also needs a file of root's on the machine, which the key can't write.
		{verb: "reboot", need: []string{"json"}, changes: true},
	}
	// flagValues has the flags that take a value. All others stand alone.
	flagValues = map[string]func(string) bool{
		"run-id":    report.ValidRunID,
		"dot-rev":   isCommit,
		"plan-hash": matches(`[0-9a-f]{64}`),
		"only":      matches("packages,post-checks"),
		"skip":      matches("packages"),
	}

	isCommit   = matches(`[0-9a-f]{40}`)
	isModule   = matches(`[a-z0-9][a-z0-9_-]*`)
	isPkgBase  = matches(`[a-z0-9@_+][a-z0-9@._+-]{0,127}`)
	isBareWord = matches(`[A-Za-z0-9_@+=:,./-]+`)
)

func matches(pattern string) func(string) bool {
	return regexp.MustCompile(`^(?:` + pattern + `)$`).MatchString
}

func ops(checks ...func(string) bool) []func(string) bool { return checks }

var (
	errRefused      = errors.New("this SSH key may not run that command")
	errNotInstalled = errors.New("not installed")
)

// parse returns the program and arguments for a command line, or nil for `true`, which does nothing.
func parse(line, self string, readOnly bool) (argv []string, changes bool, err error) {
	words, err := split(line)
	if err != nil {
		return nil, false, err
	}
	if len(words) == 1 && words[0] == "true" {
		return nil, false, nil
	}
	if len(words) < 2 {
		return nil, false, errRefused
	}
	var forms []form
	switch bin := words[0]; bin {
	case self:
		forms = tendForms
	case "/usr/bin/arcus", "/usr/local/bin/arcus":
		forms = arcusForms
	case "/usr/bin/tend", "/usr/local/bin/tend":
		return nil, false, fmt.Errorf("%s: %w", bin, errNotInstalled)
	default:
		return nil, false, errRefused
	}
	for _, f := range forms {
		if args, ok := f.match(words[1:]); ok {
			if f.changes && readOnly {
				return nil, false, fmt.Errorf("%w: it may only read", errRefused)
			}
			return append(words[:1:1], args...), f.changes, nil
		}
	}
	return nil, false, errRefused
}

// match returns the arguments for this form, or false when they are of another one.
func (f form) match(words []string) ([]string, bool) {
	if words[0] != f.verb {
		return nil, false
	}
	args, words := words[:1:1], words[1:]
	var seen []string
	for len(words) > 0 && words[0] != "--" {
		name := strings.TrimPrefix(strings.TrimPrefix(words[0], "-"), "-")
		if name == words[0] || slices.Contains(seen, name) || !slices.Contains(f.need, name) && !slices.Contains(f.may, name) {
			return nil, false
		}
		seen = append(seen, name)
		n := 1
		if valid, ok := flagValues[name]; ok {
			if n = 2; len(words) < n || !valid(words[1]) {
				return nil, false
			}
		}
		args, words = append(args, words[:n]...), words[n:]
	}
	for _, name := range f.need {
		if !slices.Contains(seen, name) {
			return nil, false
		}
	}
	if len(f.operands) == 0 {
		return args, len(words) == 0
	}
	if len(words) != len(f.operands)+1 {
		return nil, false
	}
	for i, valid := range f.operands {
		if !valid(words[i+1]) {
			return nil, false
		}
	}
	return append(args, words...), true
}

// split takes a command line apart. It only knows bare words and single quotes around a whole
// word, with one space between words. A shell reads such a line the same way.
func split(line string) ([]string, error) {
	if line == "" {
		return nil, fmt.Errorf("%w: it can't open a shell", errRefused)
	}
	if len(line) > maxLine {
		return nil, errRefused
	}
	var words []string
	for _, w := range strings.Split(line, " ") {
		if len(w) > 2 && w[0] == '\'' && w[len(w)-1] == '\'' {
			w = w[1 : len(w)-1]
		}
		if !isBareWord(w) {
			return nil, errRefused
		}
		words = append(words, w)
	}
	return words, nil
}

// Run lets one command through or refuses it, and returns the exit status if it didn't start it.
func Run(args []string, stderr io.Writer) int {
	readOnly := false
	switch {
	case len(args) == 1 && args[0] == "--read-only":
		readOnly = true
	case len(args) != 0:
		fmt.Fprintln(stderr, "usage: tend gate [--read-only], as the forced command of an SSH key")
		return exitRefused
	}
	self, err := os.Executable()
	if err != nil {
		fmt.Fprintf(stderr, "tend gate: %v\n", err)
		return exitRefused
	}
	line := os.Getenv("SSH_ORIGINAL_COMMAND")
	argv, changes, err := parse(line, self, readOnly)
	switch {
	case errors.Is(err, errNotInstalled):
		fmt.Fprintf(stderr, "tend gate: %v\n", err)
		return exitNotFound
	case err != nil:
		note("refused %.300q", line)
		fmt.Fprintf(stderr, "tend gate: %v\n", err)
		return exitRefused
	case argv == nil:
		return 0
	case changes:
		note("started %q", argv)
	}
	if err := start(argv); errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(stderr, "tend gate: %s: %v\n", argv[0], errNotInstalled)
		return exitNotFound
	} else {
		fmt.Fprintf(stderr, "tend gate: start %s: %v\n", argv[0], err)
		return exitRefused
	}
}

// start replaces the gate with a program that has nothing to read. It only returns on failure.
func start(argv []string) error {
	null, err := os.Open(os.DevNull)
	if err != nil {
		return err
	}
	if err := syscall.Dup3(int(null.Fd()), 0, 0); err != nil {
		return err
	}
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, "SSH_ORIGINAL_COMMAND=")
	})
	return syscall.Exec(argv[0], argv, env)
}

// note writes to the machine's own log, which the SSH key can't change. A machine without a log
// still gets its updates.
func note(format string, a ...any) {
	w, err := syslog.New(syslog.LOG_AUTH|syslog.LOG_NOTICE, "tend-gate")
	if err != nil {
		return
	}
	defer w.Close()
	fmt.Fprintf(w, format, a...)
}
