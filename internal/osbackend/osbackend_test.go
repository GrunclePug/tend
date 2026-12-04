package osbackend

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func writeFakeBin(t *testing.T, dir, name, script string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestCheckPackagesAndT3Drift(t *testing.T) {
	ctx := context.Background()
	binDir := t.TempDir()
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	// Fake checkupdates (Arch).
	writeFakeBin(t, binDir, "checkupdates", `printf 'linux 6.18.1-1 -> 6.18.2-1\nripgrep 14.1.0-1 -> 14.1.1-1\n'`)
	pkgs, err := CheckPackages(ctx, BackendPacman)
	if err != nil {
		t.Fatalf("CheckPackages pacman: %v", err)
	}
	if len(pkgs) != 2 || !pkgs[0].Major || pkgs[1].Major {
		t.Fatalf("unexpected pacman updates: %+v", pkgs)
	}

	// Fake apt-get -s upgrade --with-new-pkgs (Debian/Ubuntu).
	writeFakeBin(t, binDir, "apt-get", `cat <<'EOF'
Reading package lists...
Inst linux-image-6.12.0-amd64 [6.12.0-1] (6.12.0-2 Debian:13/stable [amd64])
Inst curl [8.10.0-1] (8.10.1-1 Debian:13/stable [amd64])
EOF`)
	aptPkgs, err := CheckPackages(ctx, BackendApt)
	if err != nil {
		t.Fatalf("CheckPackages apt: %v", err)
	}
	if len(aptPkgs) != 2 || !aptPkgs[0].Major || aptPkgs[1].Major || aptPkgs[1].OldVer != "8.10.0-1" {
		t.Fatalf("unexpected apt updates: %+v", aptPkgs)
	}

	// Fake t3 drift detection.
	home := t.TempDir()
	unitDir := filepath.Join(home, ".config", "systemd", "user")
	_ = os.MkdirAll(unitDir, 0o755)
	_ = os.WriteFile(filepath.Join(unitDir, "t3code.service"),
		[]byte("[Service]\nExecStart=/home/user/.local/share/t3/runtime/versions/0.1.12/t3 serve\n"), 0o644)
	writeFakeBin(t, binDir, "t3", `echo "t3 v0.1.13"`)

	have, want, drifted := CheckT3ServiceDrift(ctx, home, filepath.Join(home, ".config"))
	if !drifted || have != "0.1.12" || want != "0.1.13" {
		t.Fatalf("CheckT3ServiceDrift = (%q, %q, %v), want (0.1.12, 0.1.13, true)", have, want, drifted)
	}
}
