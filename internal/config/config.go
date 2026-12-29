// Package config loads and strictly validates ~/.config/tend/config.toml.
package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/grunclepug/tend/internal/report"
)

const (
	AnchorPackages     = "packages"
	AnchorAUR          = "aur"
	DefaultStepTimeout = 30 * time.Minute
	maxStepTimeout     = 4 * time.Hour
)

var (
	validNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	validUnitRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9@._:-]*$`)
)

// reservedStageNames cannot be used as user [[step]] names so --only/--skip
// stay unambiguous. (Legacy names like "rustup" and "tools" are allowed as
// ordinary user [[step]] names.)
var reservedStageNames = map[string]bool{
	"preflight":   true,
	"dot-pull":    true,
	"packages":    true,
	"arcus":       true,
	"aur":         true,
	"aurlock":     true,
	"dot-push":    true,
	"post-checks": true,
	"services":    true,
}

// Config is the validated runtime configuration loaded from config.toml.
type Config struct {
	Path     string
	Exists   bool
	Packages bool
	Dotfiles string
	Arcus    bool
	AUR      string
	Checks   bool
	Steps    []Step
	Services []Service
}

// Step describes a user-space updater executed in file order at an anchor slot.
type Step struct {
	Name        string
	Run         []string
	After       string // "packages" | "aur"
	Required    bool
	Interactive bool
	Timeout     time.Duration
}

// Service describes a watched user systemd service for post-check drift
// detection and interactive or explicit `tend restart <name>` restarts.
type Service struct {
	Name    string
	Unit    string
	Check   []string
	Restart []string
}

type rawConfig struct {
	Packages *bool        `toml:"packages"`
	Dotfiles string       `toml:"dotfiles"`
	Arcus    bool         `toml:"arcus"`
	AUR      string       `toml:"aur"`
	Checks   *bool        `toml:"checks"`
	Steps    []rawStep    `toml:"step"`
	Services []rawService `toml:"service"`
}

type rawStep struct {
	Name        string   `toml:"name"`
	Run         []string `toml:"run"`
	After       string   `toml:"after"`
	Required    bool     `toml:"required"`
	Interactive bool     `toml:"interactive"`
	Timeout     string   `toml:"timeout"`
}

type rawService struct {
	Name    string   `toml:"name"`
	Unit    string   `toml:"unit"`
	Check   []string `toml:"check"`
	Restart []string `toml:"restart"`
}

// Default returns the zero-config workflow: OS packages and OS post-checks only.
func Default() Config {
	return Config{
		Packages: true,
		Checks:   true,
	}
}

// ConfigPath returns the path to tend's configuration file under xdgConfig.
func ConfigPath(home, xdgConfig string) string {
	if xdgConfig == "" {
		xdgConfig = filepath.Join(home, ".config")
	}
	return filepath.Join(xdgConfig, "tend", "config.toml")
}

// Load reads and validates ~/.config/tend/config.toml. A missing file returns
// Default() with nil error. Unknown keys and invalid fields fail closed.
func Load(home, xdgConfig string) (Config, error) {
	path := ConfigPath(home, xdgConfig)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		cfg := Default()
		cfg.Path = path
		return cfg, nil
	}
	if err != nil {
		return Config{}, fmt.Errorf("read %s: %w", path, err)
	}
	cfg, err := Parse(data, home)
	if err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	cfg.Path = path
	cfg.Exists = true
	return cfg, nil
}

// Parse decodes and strictly validates TOML configuration bytes.
func Parse(data []byte, home string) (Config, error) {
	var raw rawConfig
	if err := decode(data, &raw); err != nil {
		return Config{}, err
	}

	cfg := Default()
	if raw.Packages != nil {
		cfg.Packages = *raw.Packages
	}
	if raw.Checks != nil {
		cfg.Checks = *raw.Checks
	}
	cfg.Arcus = raw.Arcus

	if d := strings.TrimSpace(raw.Dotfiles); d != "" {
		expanded, err := expandPath(d, home)
		if err != nil {
			return Config{}, fmt.Errorf("dotfiles: %w", err)
		}
		cfg.Dotfiles = expanded
	}

	switch strings.TrimSpace(raw.AUR) {
	case "", "aurlock", "yay", "paru":
		cfg.AUR = strings.TrimSpace(raw.AUR)
	default:
		return Config{}, fmt.Errorf("aur: unsupported helper %q (expected \"aurlock\", \"yay\", \"paru\", or empty)", raw.AUR)
	}

	seenSteps := map[string]bool{}
	for i, rs := range raw.Steps {
		name := strings.TrimSpace(rs.Name)
		if !validNameRe.MatchString(name) {
			return Config{}, fmt.Errorf("step[%d]: invalid name %q (must match %s)", i, rs.Name, validNameRe.String())
		}
		if reservedStageNames[name] {
			return Config{}, fmt.Errorf("step %q: name conflicts with built-in stage", name)
		}
		if seenSteps[name] {
			return Config{}, fmt.Errorf("step %q: duplicate step name", name)
		}
		seenSteps[name] = true

		runArgv, err := validateAndExpandUserArgv(rs.Run, home, fmt.Sprintf("step %q run", name))
		if err != nil {
			return Config{}, err
		}

		after := strings.TrimSpace(rs.After)
		if after == "" {
			after = AnchorPackages
		}
		if after != AnchorPackages && after != AnchorAUR {
			return Config{}, fmt.Errorf("step %q: invalid after %q (expected %q or %q)", name, after, AnchorPackages, AnchorAUR)
		}

		timeout, err := parseTimeout(rs.Timeout, DefaultStepTimeout, maxStepTimeout, fmt.Sprintf("step %q", name))
		if err != nil {
			return Config{}, err
		}

		cfg.Steps = append(cfg.Steps, Step{
			Name:        name,
			Run:         runArgv,
			After:       after,
			Required:    rs.Required,
			Interactive: rs.Interactive,
			Timeout:     timeout,
		})
	}

	seenServices := map[string]bool{}
	for i, rs := range raw.Services {
		name := strings.TrimSpace(rs.Name)
		if !validNameRe.MatchString(name) {
			return Config{}, fmt.Errorf("service[%d]: invalid name %q (must match %s)", i, rs.Name, validNameRe.String())
		}
		if seenServices[name] {
			return Config{}, fmt.Errorf("service %q: duplicate service name", name)
		}
		seenServices[name] = true

		unit := strings.TrimSpace(rs.Unit)
		if unit == "" || !validUnitRe.MatchString(unit) || !strings.Contains(unit, ".") || strings.Contains(unit, "..") {
			return Config{}, fmt.Errorf("service %q: invalid systemd unit %q", name, rs.Unit)
		}
		checkArgv, err := validateAndExpandUserArgv(rs.Check, home, fmt.Sprintf("service %q check", name))
		if err != nil {
			return Config{}, err
		}

		var restart []string
		if len(rs.Restart) == 0 {
			restart = []string{"systemctl", "--user", "restart", "--", unit}
		} else {
			restart, err = validateAndExpandUserArgv(rs.Restart, home, fmt.Sprintf("service %q restart", name))
			if err != nil {
				return Config{}, err
			}
		}

		cfg.Services = append(cfg.Services, Service{
			Name:    name,
			Unit:    unit,
			Check:   checkArgv,
			Restart: restart,
		})
	}

	return cfg, nil
}

// Features summarizes which built-in integrations are enabled.
func (c Config) Features() report.Features {
	return report.Features{
		Packages: c.Packages,
		Dotfiles: c.Dotfiles != "",
		Arcus:    c.Arcus,
		AUR:      c.AUR,
		DotFetch: c.Dotfiles != "",
	}
}

// StepsAfter returns the configured user steps anchored at anchor in file order.
func (c Config) StepsAfter(anchor string) []Step {
	var out []Step
	for _, s := range c.Steps {
		if s.After == anchor {
			out = append(out, s)
		}
	}
	return out
}

// ServiceByName looks up a configured watched service by name.
func (c Config) ServiceByName(name string) (Service, bool) {
	for _, s := range c.Services {
		if s.Name == name {
			return s, true
		}
	}
	return Service{}, false
}

// ValidName reports whether s matches tend's step/service name grammar.
func ValidName(s string) bool {
	return validNameRe.MatchString(s)
}

// decode reads TOML and refuses keys that raw doesn't have.
func decode(data []byte, raw any) error {
	md, err := toml.Decode(string(data), raw)
	if err != nil {
		return fmt.Errorf("parse TOML: %w", err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, 0, len(undecoded))
		for _, k := range undecoded {
			keys = append(keys, k.String())
		}
		return fmt.Errorf("unknown config key(s): %s", strings.Join(keys, ", "))
	}
	return nil
}

func parseTimeout(text string, normal, longest time.Duration, label string) (time.Duration, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return normal, nil
	}
	d, err := time.ParseDuration(text)
	if err != nil {
		return 0, fmt.Errorf("%s: invalid timeout %q: %w", label, text, err)
	}
	if d < time.Second || d > longest {
		return 0, fmt.Errorf("%s: timeout %s out of bounds (1s..%s)", label, d, longest)
	}
	return d, nil
}

func expandPath(p, home string) (string, error) {
	if strings.ContainsRune(p, '\x00') {
		return "", errors.New("path contains NUL byte")
	}
	if p == "~" {
		if home == "" {
			return "", errors.New("cannot expand ~ without HOME")
		}
		return filepath.Clean(home), nil
	}
	if strings.HasPrefix(p, "~/") {
		if home == "" {
			return "", errors.New("cannot expand ~/ without HOME")
		}
		return filepath.Join(home, p[2:]), nil
	}
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("path %q must be absolute or start with ~/", p)
	}
	return filepath.Clean(p), nil
}

func validateAndExpandUserArgv(argv []string, home, label string) ([]string, error) {
	if len(argv) == 0 {
		return nil, fmt.Errorf("%s: command argv must not be empty", label)
	}
	out := append([]string(nil), argv...)
	for i, a := range out {
		if strings.ContainsRune(a, '\x00') {
			return nil, fmt.Errorf("%s[%d]: contains NUL byte", label, i)
		}
	}
	bin := strings.TrimSpace(out[0])
	if bin == "" || bin == "~" {
		return nil, fmt.Errorf("%s: executable name must not be empty", label)
	}
	if strings.HasPrefix(bin, "~/") {
		if home == "" {
			return nil, fmt.Errorf("%s: cannot expand ~/ without HOME", label)
		}
		bin = filepath.Join(home, bin[2:])
	}
	switch filepath.Base(bin) {
	case "sudo", "doas", "pkexec", "su", "run0":
		return nil, fmt.Errorf("%s: privilege escalator %q is not allowed in user-space commands", label, bin)
	}
	out[0] = bin
	return out, nil
}
