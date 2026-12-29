package app

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"

	"github.com/grunclepug/tend/internal/execsys"
	"github.com/grunclepug/tend/internal/report"
)

// container has the texts that `docker ps` prints.
type container struct {
	Name    string `json:"name"`
	Image   string `json:"image"`
	State   string `json:"state"`
	Status  string `json:"status"`
	Ports   string `json:"ports"`
	Project string `json:"project"` // of Docker Compose
}

type containersReport struct {
	SchemaVersion int         `json:"schema_version"`
	TendVersion   string      `json:"tend_version"`
	Status        string      `json:"status"`              // ok, not_installed, not_running, not_allowed, no_answer
	Containers    []container `json:"containers,omitzero"` // only with ok
}

// containersCmd lists this machine's Docker containers, for tools that watch it.
func (r *runner) containersCmd(ctx context.Context, args []string) int {
	fs := newCommandFlags("containers")
	var jsonOut bool
	fs.BoolVar(&jsonOut, "json", false, "Write the result as JSON (the only format)")
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		return r.commandHelp(fs, "")
	} else if err != nil {
		return r.emitRunError(jsonOut, fmt.Errorf("containers: %w", err))
	}
	if fs.NArg() > 0 || !jsonOut {
		return r.emitRunError(jsonOut, errors.New("usage: tend containers --json"))
	}
	status, list, err := r.dockerContainers(ctx)
	if err != nil {
		return r.emitRunError(jsonOut, err)
	}
	return r.writeJSON(containersReport{report.SchemaVersion, r.env.Version, status, list})
}

func (r *runner) dockerContainers(ctx context.Context) (status string, list []container, err error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, err := exec.LookPath("docker"); err != nil {
		return "not_installed", nil, nil
	}
	// Asking Docker would start one that only runs when somebody needs it.
	if _, _, err := r.runCaptured(ctx, nil, "systemctl", []string{"is-active", "--quiet", "docker.service"}); err != nil {
		return "not_running", nil, nil
	}
	tendBin, _, _, binErr := r.resolveTendBin()
	if tendBin == "" {
		return "", nil, errNoAllowedBin(binErr)
	}
	stdout, stderr, err := r.runCaptured(ctx, nil, "sudo", []string{"-n", tendBin, "exec-system", "-proto", "1", "-op", "containers"})
	if err != nil {
		// sudo may also warn before it starts a command, so only the last word counts.
		lines := strings.Split(strings.TrimSpace(stderr), "\n")
		switch last := lines[len(lines)-1]; {
		case strings.HasPrefix(last, "sudo"), strings.HasPrefix(last, "Sorry, user"):
			return "not_allowed", nil, nil
		case strings.Contains(last, execsys.DockerSilent):
			return "no_answer", nil, nil
		case strings.Contains(last, execsys.DockerStopped): // since the look above
			return "not_running", nil, nil
		}
		return "", nil, errors.New(report.SanitizeSummary(firstErrLine(stderr, err), 240))
	}
	list, err = parseContainers(stdout)
	return "ok", list, err
}

// parseContainers reads what `exec-system -op containers` prints: six JSON strings for each container.
func parseContainers(out string) ([]container, error) {
	list := []container{}
	dec := json.NewDecoder(strings.NewReader(out))
	for {
		var c container
		for i, field := range []*string{&c.Name, &c.Image, &c.State, &c.Status, &c.Ports, &c.Project} {
			err := dec.Decode(field)
			if i == 0 && errors.Is(err, io.EOF) {
				return list, nil
			}
			if err != nil {
				return nil, fmt.Errorf("unexpected answer from docker ps: %w", err)
			}
		}
		list = append(list, c)
	}
}
