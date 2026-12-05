package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

const (
	BinPathUsr      = "/usr/bin/tend"
	BinPathUsrLocal = "/usr/local/bin/tend"
)

// IsAllowedTendBin reports whether p is one of the two fixed root-owned
// installation paths supported for sudo exec-system calls.
func IsAllowedTendBin(p string) bool {
	return p == BinPathUsr || p == BinPathUsrLocal
}

func (r *runner) resolveTendBin() (bin string, managedByPkg bool, dualWarn string, err error) {
	if r.env.TendBin != "" {
		return r.env.TendBin, r.env.TendBin == BinPathUsr, r.env.DualBinaryWarning, nil
	}
	dualWarn = detectDualTendBinaries()

	exe, eerr := os.Executable()
	if eerr != nil {
		return "", false, dualWarn, fmt.Errorf("resolve tend executable: %w", eerr)
	}
	if realExe, rerr := filepath.EvalSymlinks(exe); rerr == nil {
		exe = realExe
	}
	exe = filepath.Clean(exe)
	if !IsAllowedTendBin(exe) {
		return "", false, dualWarn, fmt.Errorf("tend binary %s is not installed at %s or %s", exe, BinPathUsr, BinPathUsrLocal)
	}
	if err := verifyRootOwnedBinary(exe); err != nil {
		return "", false, dualWarn, err
	}
	return exe, exe == BinPathUsr, dualWarn, nil
}

func detectDualTendBinaries() string {
	fi1, err1 := os.Stat(BinPathUsr)
	fi2, err2 := os.Stat(BinPathUsrLocal)
	if err1 == nil && err2 == nil && !os.SameFile(fi1, fi2) {
		return fmt.Sprintf("both %s and %s exist; remove the unused copy so PATH and sudoers stay aligned", BinPathUsr, BinPathUsrLocal)
	}
	return ""
}

func verifyRootOwnedBinary(p string) error {
	fi, err := os.Lstat(p)
	if err != nil {
		return fmt.Errorf("stat %s: %w", p, err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", p)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s has unsafe permissions %04o (must not be group- or world-writable)", p, fi.Mode().Perm())
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Uid != 0 {
		return fmt.Errorf("%s is owned by uid %d (must be root-owned)", p, st.Uid)
	}
	return nil
}

func errNoAllowedBin(err error) error {
	if err != nil {
		return err
	}
	return errors.New("tend binary is not at an allowlisted root-owned path")
}
