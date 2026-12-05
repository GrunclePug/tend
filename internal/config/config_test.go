package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadMissingUsesMinimalDefaults(t *testing.T) {
	tmp := t.TempDir()
	cfg, err := Load(tmp, filepath.Join(tmp, ".config"))
	if err != nil {
		t.Fatalf("Load missing: %v", err)
	}
	if cfg.Exists {
		t.Fatal("expected Exists=false for missing config")
	}
	if !cfg.Packages || !cfg.Checks {
		t.Fatalf("expected packages=true checks=true by default, got %+v", cfg)
	}
	if cfg.Dotfiles != "" || cfg.Arcus || cfg.AUR != "" || len(cfg.Steps) != 0 || len(cfg.Services) != 0 {
		t.Fatalf("expected all optional integrations off by default, got %+v", cfg)
	}
}

func TestParseFullConfig(t *testing.T) {
	raw := `
dotfiles = "~/builds/dot"
arcus = true
aur = "aurlock"

[[step]]
name = "rustup"
run = ["rustup", "update", "stable"]

[[step]]
name = "flatpak"
run = ["flatpak", "update", "--user", "-y"]
after = "aur"
required = true
interactive = true
timeout = "10m"

[[service]]
name = "myapp"
unit = "myapp.service"
check = ["~/.local/bin/myapp-stale"]
restart = ["~/.local/bin/myapp", "restart"]

[[service]]
name = "default-restart"
unit = "worker.service"
check = ["worker-stale"]
`
	cfg, err := Parse([]byte(raw), "/home/alice")
	if err != nil {
		t.Fatalf("Parse valid: %v", err)
	}
	if !cfg.Packages || !cfg.Checks || !cfg.Arcus {
		t.Fatalf("unexpected booleans: %+v", cfg)
	}
	if cfg.Dotfiles != "/home/alice/builds/dot" {
		t.Fatalf("dotfiles = %q", cfg.Dotfiles)
	}
	if cfg.AUR != "aurlock" {
		t.Fatalf("aur = %q", cfg.AUR)
	}
	if len(cfg.Steps) != 2 {
		t.Fatalf("steps len = %d", len(cfg.Steps))
	}
	if cfg.Steps[0].After != AnchorPackages || cfg.Steps[0].Timeout != DefaultStepTimeout {
		t.Fatalf("step 0 defaults wrong: %+v", cfg.Steps[0])
	}
	if cfg.Steps[1].After != AnchorAUR || !cfg.Steps[1].Required || !cfg.Steps[1].Interactive || cfg.Steps[1].Timeout != 10*time.Minute {
		t.Fatalf("step 1 fields wrong: %+v", cfg.Steps[1])
	}
	if len(cfg.Services) != 2 {
		t.Fatalf("services len = %d", len(cfg.Services))
	}
	if got := strings.Join(cfg.Services[0].Check, " "); got != "/home/alice/.local/bin/myapp-stale" {
		t.Fatalf("expanded check = %q", got)
	}
	if got := strings.Join(cfg.Services[0].Restart, " "); got != "/home/alice/.local/bin/myapp restart" {
		t.Fatalf("expanded restart = %q", got)
	}
	if got := strings.Join(cfg.Services[1].Restart, " "); got != "systemctl --user restart -- worker.service" {
		t.Fatalf("default restart = %q", got)
	}
}

func TestParseRejectsInvalidConfigs(t *testing.T) {
	cases := []struct {
		name string
		toml string
		want string
	}{
		{
			name: "unknown top-level key",
			toml: `bogus = true`,
			want: "unknown config key",
		},
		{
			name: "unknown step key",
			toml: "[[step]]\nname = \"x\"\nrun = [\"echo\"]\nextra = 1\n",
			want: "unknown config key",
		},
		{
			name: "relative dotfiles path",
			toml: `dotfiles = "builds/dot"`,
			want: "must be absolute",
		},
		{
			name: "unsupported aur helper",
			toml: `aur = "trizen"`,
			want: "unsupported helper",
		},
		{
			name: "reserved step name",
			toml: "[[step]]\nname = \"packages\"\nrun = [\"echo\"]\n",
			want: "conflicts with built-in",
		},
		{
			name: "duplicate step name",
			toml: "[[step]]\nname = \"foo\"\nrun = [\"echo\"]\n[[step]]\nname = \"foo\"\nrun = [\"true\"]\n",
			want: "duplicate step name",
		},
		{
			name: "sudo rejected in step",
			toml: "[[step]]\nname = \"bad\"\nrun = [\"/usr/bin/sudo\", \"pacman\", \"-Syu\"]\n",
			want: "privilege escalator",
		},
		{
			name: "invalid after anchor",
			toml: "[[step]]\nname = \"foo\"\nrun = [\"echo\"]\nafter = \"dotfiles\"\n",
			want: "invalid after",
		},
		{
			name: "invalid timeout",
			toml: "[[step]]\nname = \"foo\"\nrun = [\"echo\"]\ntimeout = \"500ms\"\n",
			want: "out of bounds",
		},
		{
			name: "invalid service unit",
			toml: "[[service]]\nname = \"svc\"\nunit = \"../evil\"\ncheck = [\"true\"]\n",
			want: "invalid systemd unit",
		},
		{
			name: "leading dash service unit rejected",
			toml: "[[service]]\nname = \"svc\"\nunit = \"--root=.service\"\ncheck = [\"true\"]\n",
			want: "invalid systemd unit",
		},
		{
			name: "run0 rejected in step",
			toml: "[[step]]\nname = \"badrun0\"\nrun = [\"run0\", \"pacman\", \"-Syu\"]\n",
			want: "privilege escalator",
		},
		{
			name: "sudo rejected in tilde step",
			toml: "[[step]]\nname = \"badtilde\"\nrun = [\"~/.local/bin/sudo\", \"pacman\"]\n",
			want: "privilege escalator",
		},
		{
			name: "sudo rejected in service restart",
			toml: "[[service]]\nname = \"svc\"\nunit = \"svc.service\"\ncheck = [\"true\"]\nrestart = [\"doas\", \"systemctl\", \"restart\", \"svc.service\"]\n",
			want: "privilege escalator",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.toml), "/home/alice")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Parse err = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestLoadFromDisk(t *testing.T) {
	tmp := t.TempDir()
	xdg := filepath.Join(tmp, ".config")
	if err := os.MkdirAll(filepath.Join(xdg, "tend"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(xdg, "tend", "config.toml"), []byte("packages = false\nchecks = false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(tmp, xdg)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.Exists || cfg.Packages || cfg.Checks {
		t.Fatalf("unexpected loaded config: %+v", cfg)
	}
}
