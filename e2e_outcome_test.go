package main

// End-to-end tests for the exit code and the filing of runs that failed.

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	gotesting "testing"
	"time"
)

// e2eCmd prepares a run of NZBreX in dir, with provs in provider.json there.
func e2eCmd(t *gotesting.T, dir string, provs []e2eProvider, args ...string) *exec.Cmd {
	t.Helper()
	pj, err := json.Marshal(provs)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "provider.json"), pj, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0])
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "TMPDIR="+dir, e2eArgsEnv+"="+strings.Join(args, "\n"))
	return cmd
}

// A failed start exits with 1. main used to exit with 0 if it was faster than
// the goroutine that logged the error. Here that log line has to wait: with a
// path this long it doesn't fit into the stderr pipe, which is read late.
func TestE2EFailedStartExitCode(t *gotesting.T) {
	long := strings.Repeat("x", 25_000)
	for name, args := range map[string][]string{
		"nzb": {"-verbose=false", "-nzb", long},
		"web": {"-verbose=false", "-web", "-webaddr", "127.0.0.1:0", "-provider", long},
	} {
		t.Run(name, func(t *gotesting.T) {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			cmd := e2eCmd(t, t.TempDir(), nil, args...)
			cmd.Stderr = w
			err = cmd.Start()
			w.Close()
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(2 * time.Second)
			out, _ := io.ReadAll(r)
			cmd.Wait()
			if code := cmd.ProcessState.ExitCode(); code != 1 || !strings.Contains(string(out), "file name too long") {
				t.Errorf("exit code %d, want 1 and the open error; stderr: %.300s", code, out)
			}
		})
	}
}
