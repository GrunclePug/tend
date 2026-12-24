package osbackend

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"

	"github.com/grunclepug/rig/teststub"

	"github.com/grunclepug/tend/internal/config"
)

func TestCheckPackagesAndGenericServices(t *testing.T) {
	ctx := context.Background()
	stubs := teststub.New(t)
	stubs.PassThrough("cat")
	stubs.IsolatePATH()

	// Fake checkupdates (Arch).
	stubs.Write("checkupdates", `printf 'linux 6.18.1-1 -> 6.18.2-1\nripgrep 14.1.0-1 -> 14.1.1-1\n'`)
	pkgs, err := CheckPackages(ctx, BackendPacman, t.TempDir())
	if err != nil {
		t.Fatalf("CheckPackages pacman: %v", err)
	}
	if len(pkgs) != 2 || !pkgs[0].Major || pkgs[1].Major {
		t.Fatalf("unexpected pacman updates: %+v", pkgs)
	}

	// Fake apt-get -s upgrade --with-new-pkgs (Debian/Ubuntu).
	stubs.Write("apt-get", `cat <<'EOF'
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
	stubs.Write("svc-current", `exit 0`)
	stubs.Write("svc-ver-stale", `printf '0.1.12 -> 0.1.13\n'; exit 1`)
	stubs.Write("svc-reason-stale", `printf 'binary replaced on disk\n'; exit 1`)
	stubs.Write("svc-broken", `exit 2`)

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

func TestScanConfigDriftSuffixes(t *testing.T) {
	names := []string{
		"a.pacnew", "b.pacsave", "c.pacsave.1", "d.pacsave.12", "e.pacsave.1.pacnew",
		"f.dpkg-dist", "g.dpkg-new", "h.ucf-dist",
		"i.pacsave.", "j.pacsave.old", "k.pacsave.1a", "l.pacnew.1", "m.dpkg-dist.1", "n.1", "opacsave.1",
	}
	root := t.TempDir()
	for _, name := range names {
		writeEmpty(t, filepath.Join(root, name))
	}
	for _, tc := range []struct {
		name   string
		suffix *regexp.Regexp
		want   map[string]string // file name to suffix
	}{
		{BackendPacman, pacmanDriftRe, map[string]string{
			"a.pacnew": ".pacnew", "b.pacsave": ".pacsave", "c.pacsave.1": ".pacsave.1",
			"d.pacsave.12": ".pacsave.12", "e.pacsave.1.pacnew": ".pacnew",
		}},
		{BackendApt, aptDriftRe, map[string]string{
			"f.dpkg-dist": ".dpkg-dist", "g.dpkg-new": ".dpkg-new", "h.ucf-dist": ".ucf-dist",
		}},
	} {
		found, partial := scanConfigDrift(t.Context(), root, tc.suffix)
		if partial || len(found) != len(tc.want) {
			t.Errorf("%s: found %v, partial %v", tc.name, found, partial)
		}
		for _, path := range found {
			if want, ok := tc.want[filepath.Base(path)]; !ok || DriftSuffix(path) != want {
				t.Errorf("%s: %s has suffix %q, want %q", tc.name, path, DriftSuffix(path), want)
			}
		}
	}
	if got := DriftSuffix(filepath.Join(root, "l.pacnew.1")); got != "" {
		t.Errorf("suffix %q for an unrelated file", got)
	}
}

func TestScanConfigDriftPartial(t *testing.T) {
	root := t.TempDir()
	unreadable := filepath.Join(root, "private")
	if err := os.Mkdir(unreadable, 0); err != nil {
		t.Fatal(err)
	}
	for i := range maxDriftFiles {
		writeEmpty(t, filepath.Join(root, fmt.Sprintf("%02d.pacnew", i)))
	}
	writeEmpty(t, filepath.Join(root, "zz"))
	full, partial := scanConfigDrift(t.Context(), root, pacmanDriftRe)
	if len(full) != maxDriftFiles || partial {
		t.Fatalf("at the limit: %d files, partial %v", len(full), partial)
	}

	writeEmpty(t, filepath.Join(root, "zz.pacsave.1"))
	capped, partial := scanConfigDrift(t.Context(), root, pacmanDriftRe)
	if !slices.Equal(capped, full) || !partial {
		t.Fatalf("past the limit: %d files, partial %v", len(capped), partial)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if found, partial := scanConfigDrift(ctx, root, pacmanDriftRe); len(found) != 0 || !partial {
		t.Fatalf("canceled: %d files, partial %v", len(found), partial)
	}
}

func writeEmpty(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
}
