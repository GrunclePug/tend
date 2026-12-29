package osbackend

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/grunclepug/rig/teststub"
)

func TestNewerKernel(t *testing.T) {
	stubs := teststub.New(t)
	stubs.PrependPATH()
	// The versions here are in the same order for sort, which knows ~ as well.
	stubs.Write("dpkg", `[ "$1 $3" = "--compare-versions gt" ] && [ "$2" != "$4" ] && [ "$(printf '%s\n' "$2" "$4" | sort -V | head -n 1)" = "$4" ]`)
	stubs.Write("dpkg-query", "printf 'installed\\nconfig-files\\ninstalled\\n'")
	for name, tt := range map[string]struct {
		running   string
		installed []string
		want      string
	}{
		"a newer one":                {"6.12.57+deb13-amd64", []string{"6.12.57+deb13-amd64", "6.12.63+deb13-amd64"}, "6.12.63+deb13-amd64"},
		"the newest of several":      {"6.8.0-49-generic", []string{"6.8.0-9-generic", "6.8.0-101-generic", "6.8.0-60-generic"}, "6.8.0-101-generic"},
		"a longer flavour":           {"6.1.0-28-cloud-amd64", []string{"6.1.0-29-amd64", "6.1.0-30-cloud-amd64"}, "6.1.0-30-cloud-amd64"},
		"a flavour with a number":    {"6.6.51+rpt-rpi-2712", []string{"6.12.25+rpt-rpi-v8", "6.12.25+rpt-rpi-2712"}, "6.12.25+rpt-rpi-2712"},
		"a flavour like a version":   {"6.1.0-28-686-pae", []string{"6.1.0-30-686", "6.1.0-29-686-pae"}, "6.1.0-29-686-pae"},
		"a backport":                 {"6.1.0-28-amd64", []string{"6.12.9+bpo-amd64"}, "6.12.9+bpo-amd64"},
		"an odd 32-bit backport":     {"6.1.0-28-686-pae", []string{"6.12.9+bpo-686-pae"}, "6.12.9+bpo-686-pae"},
		"an rc with a suffix":        {"6.16-rc6+deb14-amd64", []string{"6.16-rc7+deb14-amd64"}, "6.16-rc7+deb14-amd64"},
		"a release after its rc":     {"6.13-rc6-amd64", []string{"6.13-amd64"}, "6.13-amd64"},
		"an rc before its release":   {"6.13-amd64", []string{"6.13-rc7-amd64"}, ""},
		"only the running one":       {"6.12.57+deb13-amd64", []string{"6.12.57+deb13-amd64"}, ""},
		"an older one":               {"6.12.57+deb13-amd64", []string{"6.12.9+deb13-amd64"}, ""},
		"another flavour":            {"6.12.57+deb13-amd64", []string{"6.12.63+deb13-cloud-amd64", "6.12.63+deb13-rt-amd64"}, ""},
		"half installed or a copy":   {"6.12.57+deb13-amd64", []string{"6.12.63+deb13-amd64.dpkg-new", "6.12.63+deb13-amd64.old"}, ""},
		"no kernel at all":           {"6.12.57+deb13-amd64", nil, ""},
		"a kernel without a flavour": {"6.12.57", []string{"6.12.63"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			boot := t.TempDir()
			for _, kernel := range tt.installed {
				if err := os.WriteFile(filepath.Join(boot, "vmlinuz-"+kernel), nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if got := newerKernel(t.Context(), boot, tt.running, time.Now().Add(-time.Minute)); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
			// The machine has started since, so another start wouldn't bring it either.
			if got := newerKernel(t.Context(), boot, tt.running, time.Now().Add(time.Minute)); got != "" {
				t.Errorf("a kernel from before the start: got %q", got)
			}
		})
	}

	boot := t.TempDir()
	if err := os.WriteFile(filepath.Join(boot, "vmlinuz-6.8.0-60-generic"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, answer := range []string{"printf 'installed\\nhalf-configured\\n'", "printf 'triggers-pending\\n'", "exit 2"} {
		stubs.Write("dpkg-query", answer)
		if got := newerKernel(t.Context(), boot, "6.8.0-49-generic", time.Now().Add(-time.Minute)); got != "" {
			t.Errorf("dpkg isn't finished (%s): got %q", answer, got)
		}
	}
}

func TestOtherAccountsBusy(t *testing.T) {
	for name, tt := range map[string]struct {
		cmdline string
		want    []string
	}{
		"an update":            {"tend\x00--non-interactive\x00", []string{"tend"}},
		"with its path":        {"/usr/local/bin/tend\x00", []string{"tend"}},
		"arcus":                {"/usr/bin/arcus\x00apply\x00", []string{"arcus"}},
		"its root part":        {"/usr/bin/tend\x00exec-system\x00-proto\x001\x00", nil},
		"something like it":    {"/usr/bin/tender\x00", nil},
		"only as an argument":  {"vim\x00tend\x00", nil},
		"no zero byte":         {"tend", []string{"tend"}},
		"a part of the kernel": {"", nil},
	} {
		t.Run(name, func(t *testing.T) {
			proc := t.TempDir()
			for path, content := range map[string]string{"1/cmdline": "/sbin/init\x00", "42/cmdline": tt.cmdline, "sys/cmdline": "tend\x00"} {
				file := filepath.Join(proc, path)
				if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			var got []string
			for _, b := range OtherAccountsBusy(proc, os.Getuid()+1) {
				got = append(got, b.Name)
			}
			if len(got) != len(tt.want) || len(got) > 0 && got[0] != tt.want[0] {
				t.Errorf("got %v, want %v", got, tt.want)
			}
			if own := OtherAccountsBusy(proc, os.Getuid()); len(own) != 0 {
				t.Errorf("its own account counts: %v", own)
			}
		})
	}
	if got := OtherAccountsBusy(t.TempDir(), os.Getuid()); len(got) != 1 {
		t.Errorf("without a look at other accounts' processes: %v", got)
	}
}
