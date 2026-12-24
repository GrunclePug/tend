package app

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestDotFetch(t *testing.T) {
	f := newFakeFixture(t, "pacman", true)
	other := filepath.Join(f.base, "other")
	for _, args := range [][]string{
		{"clone", "-q", f.remoteDir, other},
		{"-C", other, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-q", "--allow-empty", "-m", "from elsewhere"},
		{"-C", other, "push", "-q"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(f.dotDir, "README.md"), []byte("edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	code, out, stderr := f.run("dot-fetch", "--json")
	if code != 0 {
		t.Fatalf("exit %d: %s%s", code, out, stderr)
	}
	var rep struct {
		SchemaVersion  int      `json:"schema_version"`
		Branch         string   `json:"branch"`
		LocalCommit    string   `json:"local_commit"`
		UpstreamCommit string   `json:"upstream_commit"`
		Dirty          bool     `json:"dirty"`
		DirtyFiles     []string `json:"dirty_files"`
		Behind         int      `json:"behind"`
		Ahead          int      `json:"ahead"`
		IncomingLog    []string `json:"incoming_log"`
	}
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if rep.SchemaVersion != 2 || rep.Branch != "master" || rep.LocalCommit != f.headSHA || rep.UpstreamCommit == f.headSHA ||
		!rep.Dirty || len(rep.DirtyFiles) != 1 || rep.Behind != 1 || rep.Ahead != 0 ||
		len(rep.IncomingLog) != 1 || !strings.HasSuffix(rep.IncomingLog[0], "from elsewhere") {
		t.Errorf("unexpected report: %s", out)
	}
}

func TestDotFetchRefuses(t *testing.T) {
	f := newFakeFixture(t, "pacman", true)
	for _, args := range [][]string{{"dot-fetch"}, {"dot-fetch", "--json", "extra"}, {"dot-fetch", "--nope"}} {
		if code, out, _ := f.run(args...); code == 0 {
			t.Errorf("%v worked: %s", args, out)
		}
	}
	f.writeConfig("packages = true\n")
	if code, out, _ := f.run("dot-fetch", "--json"); code == 0 || !strings.Contains(out, "requires dotfiles") {
		t.Errorf("without dotfiles: exit %d, %s", code, out)
	}
	if _, out, _ := f.run("check", "--json"); !strings.Contains(out, `"dot_fetch": false`) && !strings.Contains(out, `"dot_fetch":false`) {
		t.Errorf("check doesn't say that dot-fetch can't work: %s", out)
	}
}
