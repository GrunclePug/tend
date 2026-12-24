package dotgit

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func write(t *testing.T, dir, name, text string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestFetch(t *testing.T) {
	ctx := context.Background()
	remote, here, there, _ := setupDotFixture(t)
	start := gitRun(t, here, "rev-parse", "HEAD")

	rep, err := Fetch(ctx, here)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Branch != "master" || rep.LocalCommit != start || rep.UpstreamCommit != start || rep.Dirty || rep.Behind+rep.Ahead != 0 {
		t.Fatalf("up to date: %+v", rep)
	}

	write(t, there, "a", "1")
	gitRun(t, there, "add", "-A")
	gitRun(t, there, "commit", "-q", "-m", "first")
	write(t, there, "a", "2")
	gitRun(t, there, "commit", "-qam", "second")
	gitRun(t, there, "push", "-q", "origin", "HEAD:master")
	second := gitRun(t, there, "rev-parse", "HEAD")
	write(t, here, "config/arcus/new", "x")
	write(t, here, "scratch", "x")
	rep, err = Fetch(ctx, here)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Behind != 2 || rep.Ahead != 0 || rep.UpstreamCommit != second || len(rep.IncomingLog) != 2 || !strings.HasSuffix(rep.IncomingLog[0], " second") {
		t.Fatalf("behind: %+v", rep)
	}
	if !rep.Dirty || !slices.Equal(rep.DirtyFiles, []string{"?? config/arcus/"}) && !slices.Equal(rep.DirtyFiles, []string{"?? config/"}) {
		t.Fatalf("dirty files: %+v", rep.DirtyFiles)
	}

	if err := os.Rename(remote, remote+".gone"); err != nil {
		t.Fatal(err)
	}
	if _, err := Fetch(ctx, here); err == nil {
		t.Error("no error without the remote")
	}
}
