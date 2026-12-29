package gate

import (
	"errors"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

const (
	self     = "/usr/bin/tend"
	arcusBin = "/usr/bin/arcus"
	commit   = "0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a"
	plan     = "1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b"
)

// testdata/backplane.txt is Backplane's own list of the commands it sends
// (internal/fleet/testdata/commands.txt there).
func backplaneCommands(t testing.TB) []string {
	t.Helper()
	raw, err := os.ReadFile("testdata/backplane.txt")
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

func TestBackplaneCommands(t *testing.T) {
	for _, line := range backplaneCommands(t) {
		argv, changes, err := parse(line, self, false)
		if strings.HasPrefix(line, "/usr/local/bin/tend ") {
			if !errors.Is(err, errNotInstalled) {
				t.Errorf("%s: got %v, want %v", line, err, errNotInstalled)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", line, err)
			continue
		}
		if line == "true" {
			if argv != nil {
				t.Errorf("true starts %q", argv)
			}
			continue
		}
		// The program has to get what a shell would have given it.
		out, err := exec.Command("/bin/sh", "-c", `printf '%s\n' `+line).Output()
		if err != nil {
			t.Fatal(err)
		}
		if want := strings.Split(strings.TrimSpace(string(out)), "\n"); !slices.Equal(argv, want) {
			t.Errorf("%s:\n got %q\nwant %q", line, argv, want)
		}
		_, _, err = parse(line, self, true)
		if refused := errors.Is(err, errRefused); refused != changes {
			t.Errorf("%s: changes=%v, but --read-only says %v", line, changes, err)
		}
	}
}

func TestReadOnly(t *testing.T) {
	for line, allowed := range map[string]bool{
		"true":                                   true,
		arcusBin + " status -json":               true,
		arcusBin + " apply -n -json":             true,
		arcusBin + " off -n -json -- 'm'":        true,
		self + " check --json":                   true,
		self + " dot-fetch --json":               true,
		self + " containers --json":              true,
		self + " diff-aur --json -- a " + commit: true,

		arcusBin + " apply -non-interactive -plan-hash " + plan:        false,
		arcusBin + " on -non-interactive -plan-hash " + plan + " -- m": false,
		self + " run --non-interactive --json --run-id r":              false,
		self + " approve-aur --json -- a " + commit:                    false,
		self + " advise-aur --json -- a " + commit:                     false,
		self + " restart --json -- svc":                                false,
		self + " reboot --json":                                        false,
	} {
		if _, _, err := parse(line, self, true); (err == nil) != allowed {
			t.Errorf("%s: %v", line, err)
		}
		if _, _, err := parse(line, self, false); err != nil {
			t.Errorf("%s: %v", line, err)
		}
	}
}

func TestRefused(t *testing.T) {
	check := self + " check --json"
	run := self + " run --non-interactive --json --run-id r"
	for _, line := range []string{
		"",
		" ",
		"sh",
		"bash -i",
		"/bin/sh -s",
		"internal-sftp",
		"/usr/lib/ssh/sftp-server",
		"scp -t /tmp",
		"true; id",
		"true x",

		// Injection around and inside an allowed command.
		check + "; id",
		check + " ; id",
		check + "\nid",
		check + "\x00",
		check + " && id",
		check + " | sh",
		check + " > /etc/x",
		check + " &",
		check + " $(id)",
		check + " `id`",
		check + " --run-id '$(id)'",
		check + " --run-id 'a'b'",
		check + " --run-id 'a' 'b'",
		check + " --run-id ''",
		check + " --run-id \"a\"",
		check + " --run-id a\\",
		check + " --run-id ..",
		check + " --run-id ../../x",
		check + "  --probe-sudo",
		check + " ",
		" " + check,
		"env " + check,
		"LD_PRELOAD=/tmp/x " + check,
		"sudo " + check,

		// Other programs, and other names for the allowed ones.
		"tend check --json",
		"/usr/bin/../bin/tend check --json",
		"/tmp/tend check --json",
		"arcus status -json",
		"/opt/bin/arcus status -json",
		self,
		arcusBin,

		// Commands and flags of tend and arcus that Backplane never uses.
		self + " update",
		self + " gate",
		self + " version",
		self + " exec-system -proto 1 -op pacman-upgrade",
		self + " check",
		self + " check --json --rescan",
		self + " check --json --json",
		self + " check --json x",
		self + " check --json --",
		self + " check ---json",
		self + " check --json=true",
		self + " run",
		self + " run --json --run-id r",
		run + " --plan-hash " + plan,
		run + " --only ''",
		run + " --only -x",
		run + " --only dot-push",
		run + " --skip packages,post-checks",
		run + " --only packages,post-checks --skip packages",
		run + " --only packages,post-checks --approve-clean",
		run + " --dot-rev master",
		run + " --dot-rev " + strings.ToUpper(commit),
		run + " --dot-rev",
		run + " --run-id s",
		run + " x",
		self + " approve-aur --json --install -- a " + commit,
		self + " approve-aur --json -- a",
		self + " approve-aur --json -- a " + commit + " b",
		self + " approve-aur --json a " + commit,
		self + " approve-aur --json -- --network " + commit,
		self + " approve-aur --json -- ../a " + commit,
		self + " restart --json -- ../svc",
		self + " restart --json -- --help",
		self + " reboot",
		self + " reboot -n --json",
		self + " reboot --json now",
		self + " reboot --json -- now",
		self + " exec-system -proto 1 -op reboot",
		self + " containers",
		self + " containers --json -- web",
		arcusBin + " exec-system --proto 1 --op stage -- 1 probe",
		arcusBin + " update",
		arcusBin + " doctor --fix",
		arcusBin + " machine",
		arcusBin + " rm m",
		arcusBin + " apply",
		arcusBin + " apply -y",
		arcusBin + " apply -n",
		arcusBin + " apply -non-interactive",
		arcusBin + " apply -non-interactive -plan-hash x",
		arcusBin + " apply -non-interactive -plan-hash " + plan + " -y",
		arcusBin + " apply -non-interactive -safe-dot-rev " + commit,
		arcusBin + " apply -n -json -f",
		arcusBin + " off -non-interactive -plan-hash " + plan + " -f -- m",
		arcusBin + " on -n -json",
		arcusBin + " on -n -json -- ../m",
		arcusBin + " rollback -n -json -- HEAD",
		"/usr/bin/tend run --non-interactive --json --run-id " + strings.Repeat("a", 5000),
	} {
		if argv, _, err := parse(line, self, false); !errors.Is(err, errRefused) {
			t.Errorf("%.120q: got %q and %v, want it refused", line, argv, err)
		}
	}
}

func FuzzParse(f *testing.F) {
	for _, line := range backplaneCommands(f) {
		f.Add(line)
	}
	f.Fuzz(func(t *testing.T, line string) {
		argv, _, err := parse(line, self, false)
		if err != nil || argv == nil {
			return
		}
		if argv[0] != self && argv[0] != arcusBin && argv[0] != "/usr/local/bin/arcus" {
			t.Fatalf("%q starts %q", line, argv[0])
		}
		out, err := exec.Command("/bin/sh", "-c", `printf '%s\n' `+line).Output()
		if err != nil {
			t.Fatal(err)
		}
		if want := strings.Split(strings.TrimSpace(string(out)), "\n"); !slices.Equal(argv, want) {
			t.Fatalf("%q: got %q, a shell reads %q", line, argv, want)
		}
	})
}

// Backplane tries the other path for arcus after 127, and only then.
func TestNotInstalled(t *testing.T) {
	tried := 0
	for _, bin := range []string{"/usr/bin/arcus", "/usr/local/bin/arcus"} {
		if _, err := os.Lstat(bin); err == nil {
			continue // it would start in place of this test
		}
		tried++
		t.Setenv("SSH_ORIGINAL_COMMAND", bin+" status -json")
		var stderr strings.Builder
		if code := Run(nil, &stderr); code != 127 || !strings.Contains(stderr.String(), bin+": not installed") {
			t.Errorf("%s: exit %d, %q", bin, code, stderr.String())
		}
	}
	if tried == 0 {
		t.Skip("arcus is in both places here")
	}
}
