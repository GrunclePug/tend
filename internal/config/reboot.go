package config

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"syscall"
	"time"
)

// RebootPath is the file that allows `tend reboot` on this machine and says what makes it busy. It
// belongs to root and isn't part of config.toml, which machines may share through their dotfiles.
const RebootPath = "/etc/tend/reboot.toml"

const (
	defaultBusyTimeout = 10 * time.Second
	maxBusyTimeout     = time.Minute
)

// Reboot is the content of RebootPath. A machine without the file never restarts.
type Reboot struct {
	Enabled bool
	Busy    []BusyCheck
}

// BusyCheck is a command that ends with status 0 when the machine may restart.
type BusyCheck struct {
	Name    string
	Run     []string
	Timeout time.Duration
}

type rawReboot struct {
	Enabled bool      `toml:"enabled"`
	Busy    []rawBusy `toml:"busy"`
}

type rawBusy struct {
	Name    string   `toml:"name"`
	Run     []string `toml:"run"`
	Timeout string   `toml:"timeout"`
}

// LoadReboot reads the file at path. Only owner may be able to change it, which is root outside of tests.
func LoadReboot(path, home string, owner uint32) (Reboot, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Reboot{}, nil
	}
	if err != nil {
		return Reboot{}, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return Reboot{}, err
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || !fi.Mode().IsRegular() || st.Uid != owner || fi.Mode().Perm()&0o022 != 0 {
		return Reboot{}, fmt.Errorf("%s must be a file that only root can change", path)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return Reboot{}, err
	}
	cfg, err := parseReboot(data, home)
	if err != nil {
		return Reboot{}, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

func parseReboot(data []byte, home string) (Reboot, error) {
	var raw rawReboot
	if err := decode(data, &raw); err != nil {
		return Reboot{}, err
	}
	cfg := Reboot{Enabled: raw.Enabled}
	seen := map[string]bool{}
	for i, rb := range raw.Busy {
		if !validNameRe.MatchString(rb.Name) || seen[rb.Name] {
			return Reboot{}, fmt.Errorf("busy[%d]: invalid or repeated name %q", i, rb.Name)
		}
		seen[rb.Name] = true
		label := fmt.Sprintf("busy %q", rb.Name)
		run, err := validateAndExpandUserArgv(rb.Run, home, label+" run")
		if err != nil {
			return Reboot{}, err
		}
		timeout, err := parseTimeout(rb.Timeout, defaultBusyTimeout, maxBusyTimeout, label)
		if err != nil {
			return Reboot{}, err
		}
		cfg.Busy = append(cfg.Busy, BusyCheck{Name: rb.Name, Run: run, Timeout: timeout})
	}
	return cfg, nil
}
