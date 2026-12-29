package app

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/grunclepug/tend/internal/execsys"
)

func TestContainers(t *testing.T) {
	const two = `printf '%s\n' '"web""nginx:1""running""Up 3 days (healthy)""0.0.0.0:80->80/tcp""site"' '"old""busybox""exited""Exited (0) 2 weeks ago"""""'`
	for name, tt := range map[string]struct {
		docker, active, sudo string
		wantStatus           string
		want                 []container
		wantError            string
	}{
		"containers": {docker: "exit 9", active: "exit 0", sudo: two, wantStatus: "ok", want: []container{
			{Name: "web", Image: "nginx:1", State: "running", Status: "Up 3 days (healthy)", Ports: "0.0.0.0:80->80/tcp", Project: "site"},
			{Name: "old", Image: "busybox", State: "exited", Status: "Exited (0) 2 weeks ago"},
		}},
		"none":        {docker: "exit 9", active: "exit 0", sudo: "exit 0", wantStatus: "ok", want: []container{}},
		"no docker":   {active: "exit 0", sudo: two, wantStatus: "not_installed"},
		"not running": {docker: "exit 9", active: "exit 3", sudo: two, wantStatus: "not_running"},
		"other rules": {docker: "exit 9", active: "exit 0", sudo: `echo "Sorry, user me is not allowed to execute '/usr/bin/tend' as root on here." >&2; exit 1`, wantStatus: "not_allowed"},
		"no rule":     {docker: "exit 9", active: "exit 0", sudo: `echo "sudo: unable to resolve host" >&2; echo "sudo: a password is required" >&2; exit 1`, wantStatus: "not_allowed"},
		"silent":      {docker: "exit 9", active: "exit 0", sudo: `echo "sudo: unable to resolve host" >&2; echo "tend: ` + execsys.DockerSilent + `" >&2; exit 1`, wantStatus: "no_answer"},
		"just ended":  {docker: "exit 9", active: "exit 0", sudo: `echo "tend: ` + execsys.DockerStopped + `" >&2; exit 1`, wantStatus: "not_running"},
		"broken":      {docker: "exit 9", active: "exit 0", sudo: `echo "permission denied" >&2; exit 1`, wantStatus: "blocked", wantError: "permission denied"},
		"cut off":     {docker: "exit 9", active: "exit 0", sudo: `printf '"web""nginx:1""run'`, wantStatus: "blocked", wantError: "unexpected answer from docker ps"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeFixture(t, "pacman", false)
			if tt.docker != "" {
				f.stubs.WriteLogged("docker", tt.docker)
			}
			f.stubs.WriteLogged("systemctl", tt.active)
			f.stubs.WriteLogged("sudo", tt.sudo)
			code, out, stderr := f.run("containers", "--json")
			var rep struct {
				containersReport
				Error string `json:"error"`
			}
			if err := json.Unmarshal([]byte(out), &rep); err != nil {
				t.Fatalf("exit %d: %v\n%s%s", code, err, out, stderr)
			}
			if rep.Status != tt.wantStatus || (code != 0) != (tt.wantError != "") || !strings.Contains(rep.Error, tt.wantError) || !reflect.DeepEqual(rep.Containers, tt.want) {
				t.Errorf("exit %d, %s", code, out)
			}
			calls := f.calls()
			if strings.Contains(calls, "docker ps") || strings.HasPrefix(calls, "docker") {
				t.Errorf("it asks Docker itself:\n%s", calls)
			}
			if asked := strings.Contains(calls, "sudo -n /usr/bin/tend exec-system -proto 1 -op containers"); asked != (tt.wantStatus != "not_installed" && tt.wantStatus != "not_running") {
				t.Errorf("calls:\n%s", calls)
			}
		})
	}
	f := newFakeFixture(t, "pacman", false)
	for _, args := range [][]string{{"containers"}, {"containers", "--json", "web"}, {"containers", "--json", "--all"}} {
		if code, out, _ := f.run(args...); code == 0 {
			t.Errorf("%v worked: %s", args, out)
		}
	}
}
