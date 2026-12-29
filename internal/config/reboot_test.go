package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestLoadReboot(t *testing.T) {
	me := uint32(os.Getuid())
	write := func(t *testing.T, content string, mode os.FileMode) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "reboot.toml")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		return path
	}

	got, err := LoadReboot(write(t, `
enabled = true
[[busy]]
name = "backup"
run = ["~/bin/backup-idle", "--quiet"]
[[busy]]
name = "players"
run = ["players"]
timeout = "3s"
`, 0o644), "/home/u", me)
	want := Reboot{Enabled: true, Busy: []BusyCheck{
		{Name: "backup", Run: []string{"/home/u/bin/backup-idle", "--quiet"}, Timeout: 10 * time.Second},
		{Name: "players", Run: []string{"players"}, Timeout: 3 * time.Second},
	}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v and %v, want %+v", got, err, want)
	}

	for name, path := range map[string]string{
		"no file":    filepath.Join(t.TempDir(), "reboot.toml"),
		"empty file": write(t, "", 0o644),
		"turned off": write(t, "enabled = false\n", 0o644),
	} {
		if got, err := LoadReboot(path, "/home/u", me); err != nil || got.Enabled {
			t.Errorf("%s: got %+v and %v, want it off", name, got, err)
		}
	}

	const on = "enabled = true\n"
	for name, tt := range map[string]struct {
		path  string
		owner uint32
		want  string
	}{
		"somebody else's file": {write(t, on, 0o644), me + 1, "only root can change"},
		"group may write":      {write(t, on, 0o664), me, "only root can change"},
		"everybody may write":  {write(t, on, 0o646), me, "only root can change"},
		"a directory":          {t.TempDir(), me, "only root can change"},
		"unknown key":          {write(t, on+"[[busy]]\nname = \"a\"\nrun = [\"a\"]\ntimeuot = \"1s\"\n", 0o644), me, "unknown config key(s): busy.timeuot"},
		"not TOML":             {write(t, "enabled = yes\n", 0o644), me, "parse TOML"},
		"no name":              {write(t, on+"[[busy]]\nrun = [\"a\"]\n", 0o644), me, "invalid or repeated name"},
		"repeated name":        {write(t, on+strings.Repeat("[[busy]]\nname = \"a\"\nrun = [\"a\"]\n", 2), 0o644), me, "invalid or repeated name"},
		"no command":           {write(t, on+"[[busy]]\nname = \"a\"\n", 0o644), me, `busy "a" run`},
		"sudo":                 {write(t, on+"[[busy]]\nname = \"a\"\nrun = [\"sudo\", \"a\"]\n", 0o644), me, `busy "a" run`},
		"too patient":          {write(t, on+"[[busy]]\nname = \"a\"\nrun = [\"a\"]\ntimeout = \"2m\"\n", 0o644), me, "out of bounds"},
	} {
		if got, err := LoadReboot(tt.path, "/home/u", tt.owner); err == nil || !strings.Contains(err.Error(), tt.want) || got.Enabled {
			t.Errorf("%s: got %+v and %v, want an error with %q", name, got, err, tt.want)
		}
	}
}
