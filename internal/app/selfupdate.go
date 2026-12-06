package app

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/grunclepug/rig/selfupdate"
)

// updateCmd performs a checksum-verified self-update of /usr/local/bin/tend.
// It is intentionally interactive/manual sudo only and is NEVER listed in NOPASSWD sudoers.
func (r *runner) updateCmd(ctx context.Context, args []string) int {
	fs := newCommandFlags("update")
	var yes, dry bool
	fs.BoolVar(&yes, "y", false, "Skip the confirmation prompt")
	fs.BoolVar(&dry, "n", false, "Check for an update without installing it")
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		return r.commandHelp(fs, "")
	} else if err != nil {
		fmt.Fprintf(r.stderr, "tend update: %v\n", err)
		return exitFail
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(r.stderr, "tend update: takes no arguments")
		return exitFail
	}
	if _, ok := selfupdate.ParseVersion(r.env.Version); !ok {
		fmt.Fprintf(r.stderr, "tend update: version %q is not a release build; rebuild from source instead\n", r.env.Version)
		return exitFail
	}
	tendBin, managedByPkg, _, binErr := r.resolveTendBin()
	if managedByPkg {
		fmt.Fprintf(r.stderr, "tend update: %s is package-managed; update it via your package manager or arcus instead\n", BinPathUsr)
		return exitFail
	}
	if binErr != nil || tendBin != BinPathUsrLocal {
		fmt.Fprintf(r.stderr, "tend update: self-update is only supported for standalone installs at %s (%v)\n", BinPathUsrLocal, binErr)
		return exitFail
	}

	uCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	assetName := fmt.Sprintf("tend-%s-%s", runtime.GOOS, runtime.GOARCH)
	updater, err := selfupdate.New(selfupdate.Config{
		ReleaseURL: selfupdate.GitHubLatestURL("grunclepug", "tend"),
		AssetName:  assetName,
		UserAgent:  "tend-selfupdate",
	})
	if err != nil {
		fmt.Fprintf(r.stderr, "tend update: %v\n", err)
		return exitFail
	}
	check, err := updater.Check(uCtx, r.env.Version)
	if err != nil {
		fmt.Fprintf(r.stderr, "tend update: %v\n", err)
		return exitFail
	}
	if !check.UpdateAvailable {
		fmt.Fprintf(r.stdout, "tend %s is up to date.\n", r.env.Version)
		return exitOK
	}
	wantVer := strings.TrimPrefix(check.Tag, "v")
	fmt.Fprintf(r.stdout, "Update %s from %s to %s (%s).\n", tendBin, r.env.Version, wantVer, assetName)
	if dry {
		return exitOK
	}
	if !yes {
		if !r.env.TTY {
			fmt.Fprintln(r.stderr, "tend update: interactive confirmation required (pass -y to confirm)")
			return exitFail
		}
		fmt.Fprint(r.stdout, "Proceed? [y/N] ")
		line, _ := bufio.NewReader(r.env.Stdin).ReadString('\n')
		ans := strings.ToLower(strings.TrimSpace(line))
		if ans != "y" && ans != "yes" {
			fmt.Fprintln(r.stderr, "tend update: aborted")
			return exitFail
		}
	}

	binData, _, err := updater.Download(uCtx, check.Release)
	if err != nil {
		fmt.Fprintf(r.stderr, "tend update: %v\n", err)
		return exitFail
	}

	tmpDir, err := os.MkdirTemp("", "tend-update-*")
	if err != nil {
		fmt.Fprintf(r.stderr, "tend update: temp dir: %v\n", err)
		return exitFail
	}
	defer os.RemoveAll(tmpDir)
	tmpBin := filepath.Join(tmpDir, "tend")
	if err := os.WriteFile(tmpBin, binData, 0o755); err != nil {
		fmt.Fprintf(r.stderr, "tend update: write temp binary: %v\n", err)
		return exitFail
	}

	if err := r.runTTY("sudo", []string{"install", "-m", "0755", "-o", "root", "-g", "root", tmpBin, tendBin}); err != nil {
		fmt.Fprintf(r.stderr, "tend update: install failed: %v\n", err)
		return exitFail
	}
	fmt.Fprintf(r.stdout, "Updated %s to %s.\n", tendBin, wantVer)
	return exitOK
}
