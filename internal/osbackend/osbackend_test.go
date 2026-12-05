package osbackend

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/grunclepug/tend/internal/config"
)

func writeFakeBin(t *testing.T, dir, name, script string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestCheckPackagesAndGenericServices(t *testing.T) {
	ctx := context.Background()
	binDir := t.TempDir()
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	// Fake checkupdates (Arch).
	writeFakeBin(t, binDir, "checkupdates", `printf 'linux 6.18.1-1 -> 6.18.2-1\nripgrep 14.1.0-1 -> 14.1.1-1\n'`)
	pkgs, err := CheckPackages(ctx, BackendPacman, t.TempDir())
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
	aptPkgs, err := CheckPackages(ctx, BackendApt, "")
	if err != nil {
		t.Fatalf("CheckPackages apt: %v", err)
	}
	if len(aptPkgs) != 2 || !aptPkgs[0].Major || aptPkgs[1].Major || aptPkgs[1].OldVer != "8.10.0-1" {
		t.Fatalf("unexpected apt updates: %+v", aptPkgs)
	}

	// Generic [[service]] checks: exit 0 = clean, exit 1 = pending, exit 2 = ignored error.
	writeFakeBin(t, binDir, "svc-current", `exit 0`)
	writeFakeBin(t, binDir, "svc-ver-stale", `printf '0.1.12 -> 0.1.13\n'; exit 1`)
	writeFakeBin(t, binDir, "svc-reason-stale", `printf 'binary replaced on disk\n'; exit 1`)
	writeFakeBin(t, binDir, "svc-broken", `exit 2`)

	pending := CheckServices(ctx, []config.Service{
		{Name: "ok", Unit: "ok.service", Check: []string{"svc-current"}},
		{Name: "app", Unit: "app.service", Check: []string{"svc-ver-stale"}},
		{Name: "worker", Unit: "worker.service", Check: []string{"svc-reason-stale"}},
		{Name: "errsvc", Unit: "err.service", Check: []string{"svc-broken"}},
	})
	if len(pending) != 2 {
		t.Fatalf("expected 2 pending services, got %+v", pending)
	}
	if pending[0].Name != "app" || pending[0].HaveVersion != "0.1.12" || pending[0].WantVersion != "0.1.13" {
		t.Fatalf("unexpected version-parsed service: %+v", pending[0])
	}
	if pending[1].Name != "worker" || pending[1].Reason != "binary replaced on disk" {
		t.Fatalf("unexpected reason service: %+v", pending[1])
	}
}

func TestCgroupMatchesUnitExactSegment(t *testing.T) {
	cg := "0::/user.slice/user-1000.slice/user@1000.service/app.slice/myapp.service\n"
	if !CgroupMatchesUnit(cg, "myapp.service") {
		t.Fatal("expected exact unit segment match")
	}
	if CgroupMatchesUnit(cg, "app.service") {
		t.Fatal("substring match should not match myapp.service")
	}
	if CgroupMatchesUnit(cg, "my") {
		t.Fatal("prefix substring should not match")
	}
}
