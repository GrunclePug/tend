package osbackend

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOtherAccountsBusy(t *testing.T) {
	for name, tt := range map[string]struct {
		cmdline string
		want    []string
	}{
		"an update":            {"tend\x00--non-interactive\x00", []string{"tend"}},
		"with its path":        {"/usr/local/bin/tend\x00", []string{"tend"}},
		"arcus":                {"/usr/bin/arcus\x00apply\x00", []string{"arcus"}},
		"its root part":        {"/usr/bin/tend\x00exec-system\x00-proto\x001\x00", nil},
		"something like it":    {"/usr/bin/tender\x00", nil},
		"only as an argument":  {"vim\x00tend\x00", nil},
		"no zero byte":         {"tend", []string{"tend"}},
		"a part of the kernel": {"", nil},
	} {
		t.Run(name, func(t *testing.T) {
			proc := t.TempDir()
			for path, content := range map[string]string{"1/cmdline": "/sbin/init\x00", "42/cmdline": tt.cmdline, "sys/cmdline": "tend\x00"} {
				file := filepath.Join(proc, path)
				if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			var got []string
			for _, b := range OtherAccountsBusy(proc, os.Getuid()+1) {
				got = append(got, b.Name)
			}
			if len(got) != len(tt.want) || len(got) > 0 && got[0] != tt.want[0] {
				t.Errorf("got %v, want %v", got, tt.want)
			}
			if own := OtherAccountsBusy(proc, os.Getuid()); len(own) != 0 {
				t.Errorf("its own account counts: %v", own)
			}
		})
	}
	if got := OtherAccountsBusy(t.TempDir(), os.Getuid()); len(got) != 1 {
		t.Errorf("without a look at other accounts' processes: %v", got)
	}
}
