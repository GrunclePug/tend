package dotgit

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// maxListed caps the files and commits that FetchReport lists.
const maxListed = 50

// FetchReport compares a dotfiles checkout with its upstream.
type FetchReport struct {
	Branch         string   `json:"branch"`
	LocalCommit    string   `json:"local_commit"`
	UpstreamCommit string   `json:"upstream_commit"`
	Dirty          bool     `json:"dirty"`
	DirtyFiles     []string `json:"dirty_files,omitempty"`
	Behind         int      `json:"behind"`
	Ahead          int      `json:"ahead"`
	IncomingLog    []string `json:"incoming_log,omitempty"`
}

// open finds the checkout and its branch without judging its state, unlike Discover.
func open(ctx context.Context, repoPath string) (*Repo, error) {
	out, err := runGit(ctx, repoPath, true, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, fmt.Errorf("cannot locate dotfiles git repo at %s: %w", repoPath, err)
	}
	r := &Repo{Root: strings.TrimSpace(string(out)), NonInteract: true}
	out, err = r.git(ctx, "symbolic-ref", "--short", "-q", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("%w: dotfiles repo is not on a branch", ErrDotBlocked)
	}
	r.Branch = strings.TrimSpace(string(out))
	out, err = r.git(ctx, "config", "--get", "branch."+r.Branch+".remote")
	if err != nil {
		return nil, fmt.Errorf("%w: dotfiles branch %q has no upstream", ErrDotBlocked, r.Branch)
	}
	r.Remote = strings.TrimSpace(string(out))
	return r, nil
}

// Fetch updates what the checkout knows of its upstream and compares the two. It leaves the
// branch and the files as they are.
func Fetch(ctx context.Context, repoPath string) (FetchReport, error) {
	r, err := open(ctx, repoPath)
	if err != nil {
		return FetchReport{}, err
	}
	if _, err := r.git(ctx, "fetch", "-q", "--prune", r.Remote); err != nil {
		return FetchReport{}, err
	}
	rep := FetchReport{Branch: r.Branch}
	if rep.LocalCommit, err = r.revParse(ctx, "HEAD"); err != nil {
		return FetchReport{}, err
	}
	if rep.UpstreamCommit, err = r.revParse(ctx, "@{upstream}"); err != nil {
		return FetchReport{}, err
	}
	counts, err := r.git(ctx, "rev-list", "--left-right", "--count", rep.LocalCommit+"..."+rep.UpstreamCommit)
	if err != nil {
		return FetchReport{}, err
	}
	ahead, behind, _ := strings.Cut(strings.TrimSpace(string(counts)), "\t")
	if rep.Ahead, err = strconv.Atoi(ahead); err != nil {
		return FetchReport{}, fmt.Errorf("git rev-list: %w", err)
	}
	if rep.Behind, err = strconv.Atoi(behind); err != nil {
		return FetchReport{}, fmt.Errorf("git rev-list: %w", err)
	}
	if rep.DirtyFiles, err = r.lines(ctx, "status", "--porcelain=v1", "--untracked-files=no"); err != nil {
		return FetchReport{}, err
	}
	untracked, err := r.lines(ctx, "status", "--porcelain=v1", "-unormal", "--", "config/arcus")
	if err != nil {
		return FetchReport{}, err
	}
	for _, line := range untracked {
		if strings.HasPrefix(line, "?? ") {
			rep.DirtyFiles = append(rep.DirtyFiles, line)
		}
	}
	rep.Dirty = len(rep.DirtyFiles) > 0
	rep.DirtyFiles = rep.DirtyFiles[:min(len(rep.DirtyFiles), maxListed)]
	rep.IncomingLog, err = r.lines(ctx, "log", "--oneline", "--max-count="+strconv.Itoa(maxListed), rep.LocalCommit+".."+rep.UpstreamCommit)
	return rep, err
}

func (r *Repo) lines(ctx context.Context, args ...string) ([]string, error) {
	out, err := r.git(ctx, args...)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(strings.Split(string(out), "\n"), func(l string) bool { return l == "" }), nil
}
