package app

import (
	"context"
	"errors"
	"flag"
	"fmt"

	"github.com/grunclepug/tend/internal/dotgit"
	"github.com/grunclepug/tend/internal/report"
)

// dotFetchCmd compares the dotfiles with their upstream, for tools that watch this machine.
func (r *runner) dotFetchCmd(ctx context.Context, args []string) int {
	fs := newCommandFlags("dot-fetch")
	var jsonOut bool
	fs.BoolVar(&jsonOut, "json", false, "Write the result as JSON (the only format)")
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		return r.commandHelp(fs, "")
	} else if err != nil {
		return r.emitRunError(jsonOut, fmt.Errorf("dot-fetch: %w", err))
	}
	if fs.NArg() > 0 || !jsonOut {
		return r.emitRunError(jsonOut, errors.New("usage: tend dot-fetch --json"))
	}
	cfg, err := r.loadConfig()
	if err != nil {
		return r.emitRunError(jsonOut, err)
	}
	if cfg.Dotfiles == "" {
		return r.emitRunError(jsonOut, errors.New("dot-fetch requires dotfiles in config.toml"))
	}
	rep, err := dotgit.Fetch(ctx, cfg.Dotfiles)
	if err != nil {
		return r.emitRunError(jsonOut, err)
	}
	return r.writeJSON(struct {
		SchemaVersion int `json:"schema_version"`
		dotgit.FetchReport
	}{report.SchemaVersion, rep})
}
