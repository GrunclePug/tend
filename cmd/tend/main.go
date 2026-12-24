package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	rigexecsys "github.com/grunclepug/rig/execsys"
	"github.com/grunclepug/rig/tty"

	"github.com/grunclepug/tend/internal/app"
	"github.com/grunclepug/tend/internal/execsys"
	"github.com/grunclepug/tend/internal/gate"
)

var Version = "dev"

func main() {
	os.Exit(run())
}

func run() int {
	// Immediately scrub environment on root exec-system invocation before
	// anything else inspects environment variables.
	if len(os.Args) > 1 && os.Args[1] == "exec-system" {
		if os.Geteuid() == 0 {
			rigexecsys.ScrubEnv()
		}
		if err := execsys.Run(os.Args[2:], os.Stdout, os.Stderr); err != nil {
			fmt.Fprintf(os.Stderr, "tend: %v\n", err)
			return 1
		}
		return 0
	}

	if os.Geteuid() == 0 {
		allowAsRoot := len(os.Args) > 1 && (os.Args[1] == "version" || os.Args[1] == "-version" || os.Args[1] == "--version" || os.Args[1] == "help" || os.Args[1] == "-h" || os.Args[1] == "--help")
		if !allowAsRoot {
			fmt.Fprintln(os.Stderr, "tend: refusing to run as root (only 'tend exec-system' runs via sudo)")
			return 1
		}
	}

	if len(os.Args) > 1 && os.Args[1] == "gate" {
		return gate.Run(os.Args[2:], os.Stderr)
	}

	// Handle SIGINT/SIGTERM/SIGHUP/SIGPIPE via signal.Notify (never
	// signal.Ignore, which inherits SIG_IGN into pacman/dpkg children).
	// Interactive runs stop cleanly between stages on first SIGINT; a second
	// SIGINT terminates immediately. Non-interactive runs survive SIGHUP and
	// SIGPIPE so an SSH drop never aborts a live package transaction.
	sigCh := make(chan os.Signal, 4)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer func() {
		signal.Stop(sigCh)
		close(sigCh)
	}()
	stopSIGPIPE := tty.CatchSIGPIPE()
	defer stopSIGPIPE()

	isTTY := tty.IsTerminal(os.Stdin)
	nonInteractive := !isTTY
	for _, a := range os.Args[1:] {
		if a == "--non-interactive" || a == "-non-interactive" || a == "--json" || a == "-json" {
			nonInteractive = true
			break
		}
	}

	stopAfterStage := make(chan struct{})
	go func() {
		stopped := false
		for sig := range sigCh {
			switch sig {
			case syscall.SIGHUP:
				if nonInteractive {
					// Absorbed in unattended mode so SSH drops never abort a live transaction.
					continue
				}
				if !stopped {
					stopped = true
					close(stopAfterStage)
				}
			case syscall.SIGINT, syscall.SIGTERM:
				if !stopped {
					stopped = true
					close(stopAfterStage)
				} else {
					os.Exit(130)
				}
			}
		}
	}()

	return app.Run(context.Background(), app.Env{
		Args:           os.Args[1:],
		Stdin:          os.Stdin,
		Stdout:         os.Stdout,
		Stderr:         os.Stderr,
		TTY:            isTTY,
		StdoutTTY:      tty.IsTerminal(os.Stdout),
		Getenv:         os.Getenv,
		Version:        Version,
		StopAfterStage: stopAfterStage,
	})
}
