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

	"github.com/go-while/nntp-testkit/fakeserver"
)

func init() {
	if _, ok := os.LookupEnv(e2eArgsEnv); ok { // started as NZBreX, see TestMain
		nzbDirMinRefresh = time.Second
	}
}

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

// e2eFails runs job.nzb in dir and wants exit code 1, with reason in the output.
func e2eFails(t *gotesting.T, dir string, provs []e2eProvider, reason string) {
	t.Helper()
	cmd := e2eCmd(t, dir, provs, "-nzb", "job.nzb")
	out, _ := cmd.CombinedOutput()
	if code := cmd.ProcessState.ExitCode(); code != 1 || !strings.Contains(string(out), reason) {
		t.Errorf("exit code %d, want 1 and %q\n%s", code, reason, e2eTail(out))
	}
}

// One provider that can't be reached at the start: no article is checked
// everywhere, nothing is refreshed. That was reported as done.
func TestE2EUnreachableProviderFails(t *gotesting.T) {
	srv := fakeserver.New(t, fakeserver.Options{Store: e2eStore(e2eFiles(), nil), StoreOpts: fakeserver.StoreOptions{ReaderOnly: true}})
	provs := []e2eProvider{e2eProv("a", srv, false), e2eProv("b", srv, true)}
	provs[1].Port, provs[1].MaxConnErrors = 1, 1 // nothing listens there

	t.Run("nzb", func(t *gotesting.T) {
		dir := t.TempDir()
		e2eWriteNZB(t, filepath.Join(dir, "job.nzb"), e2eFiles())
		e2eFails(t, dir, provs, "gave up (checkersGone)")
	})
	t.Run("nzbdir", func(t *gotesting.T) {
		dir := t.TempDir()
		e2eWriteNZB(t, filepath.Join(dir, "job.nzb"), e2eFiles())
		cmd := e2eCmd(t, dir, provs, "-nzbdir", dir, "-dirrefresh", "1")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer cmd.Wait()
		defer cmd.Process.Kill()
		for end := time.Now().Add(60 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
			if got, _ := filepath.Glob(filepath.Join(dir, "*", "job.nzb")); len(got) > 0 {
				if filepath.Base(filepath.Dir(got[0])) != nzbDirFailed {
					t.Errorf("filed as %s, want it in %s/", got[0], nzbDirFailed)
				}
				return
			}
		}
		t.Fatal("job.nzb was not filed within 60s")
	})
}

// Without a usable provider every article counted as present everywhere.
func TestE2ENoUsableProviderFails(t *gotesting.T) {
	dir := t.TempDir()
	e2eWriteNZB(t, filepath.Join(dir, "job.nzb"), e2eFiles())
	e2eFails(t, dir, []e2eProvider{
		{Name: "disabled", Host: "127.0.0.1", Port: 1, MaxConns: 1},
		{Name: "noconns", Host: "127.0.0.1", Port: 1, Enabled: true},
	}, "no usable provider")
}

// An NZB in which every message-id is unusable has nothing left to check.
func TestE2ENoValidSegmentFails(t *gotesting.T) {
	srv := fakeserver.New(t, fakeserver.Options{Store: e2eStore(nil, nil), StoreOpts: fakeserver.StoreOptions{ReaderOnly: true}})
	dir := t.TempDir()
	nzb := strings.ReplaceAll(testNZB, "@test", " x@test") // a space in the id
	if err := os.WriteFile(filepath.Join(dir, "job.nzb"), []byte(nzb), 0o644); err != nil {
		t.Fatal(err)
	}
	e2eFails(t, dir, []e2eProvider{e2eProv("a", srv, false)}, "no valid segment")
}

// Runs that did all they could end by themselves: e2eRun wants exit code 0, and
// the force quit, which ended them, counts as giving up.
func TestE2ESettledRunsSucceed(t *gotesting.T) {
	files := e2eFiles()
	id := files[0].ids[1]
	reader := fakeserver.StoreOptions{ReaderOnly: true}
	missing := func() *fakeserver.Server {
		return fakeserver.New(t, fakeserver.Options{Store: e2eStore(files, func(s string) bool { return s == id })})
	}
	t.Run("two upload targets", func(t *gotesting.T) {
		srvA := fakeserver.New(t, fakeserver.Options{Store: e2eStore(files, nil), StoreOpts: reader})
		srvB, srvC := missing(), missing()
		out := e2eRun(t, t.TempDir(), []e2eProvider{e2eProv("a", srvA, false), e2eProv("b", srvB, true), e2eProv("c", srvC, true)}, files)
		if n := srvB.Count("POST") + srvC.Count("POST"); n != 1 {
			t.Errorf("%d POST commands, want one upload\n%s", n, e2eTail([]byte(out)))
		}
	})
	t.Run("taken down", func(t *gotesting.T) {
		srvA := fakeserver.New(t, fakeserver.Options{Store: e2eStore(files, nil), StoreOpts: reader,
			Faults: fakeserver.Faults{OverrideLine: map[string][]string{"STAT <" + id + ">": {"451 taken down"}}}})
		e2eRun(t, t.TempDir(), []e2eProvider{e2eProv("a", srvA, false), e2eProv("b", missing(), true)}, files)
	})
}
