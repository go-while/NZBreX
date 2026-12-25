package main

// End-to-end tests: an account that goes away, or answers oddly once, at the
// start or during the check.

import (
	"errors"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	gotesting "testing"
	"time"

	"github.com/go-while/go-loggedrwmutex"
	"github.com/go-while/nntp-testkit/fakeserver"
	"github.com/go-while/nntp-testkit/yenc"
)

// e2eOnNth is a StoreOptions.BeforeReply that calls f once: before the server's
// n-th reply to cmd, counted over all connections.
func e2eOnNth(cmd string, n int64, f func(c *fakeserver.Conn)) func(*fakeserver.Conn, string, string, string) {
	var seen atomic.Int64
	return func(c *fakeserver.Conn, got, _, _ string) {
		if got == cmd && seen.Add(1) == n {
			f(c)
		}
	}
}

// Two accounts of one group: a2 goes away during the check and leaves the rest
// of the articles to a1, so c still gets them. When a1 goes away as well, the
// check of the group still ends and c gets everything from d, but the run fails.
func TestE2EGroupAccountDown(t *gotesting.T) {
	const parts = 150
	files := []e2eFile{e2eMakeFile("outage.bin", yenc.Random, parts*1000, 1000, 1, yenc.Options{})}
	for _, all := range []bool{false, true} {
		name := "one"
		if all {
			name = "all"
		}
		t.Run(name, func(t *gotesting.T) {
			account := func(name string, conns int, goesAway bool) e2eProvider {
				o := fakeserver.Options{Store: e2eStore(files, nil), StoreOpts: fakeserver.StoreOptions{ReaderOnly: true},
					Faults: fakeserver.Faults{Delay: map[string]time.Duration{"STAT": 30 * time.Millisecond}}}
				if goesAway {
					o.StoreOpts.BeforeReply = e2eOnNth("STAT", 4, func(c *fakeserver.Conn) { go c.Server().Close() })
				}
				p := e2eProv(name, fakeserver.New(t, o), false)
				p.Group, p.MaxConns, p.MaxConnErrors = "a", conns, 1 // down after one failed dial (3 s)
				return p
			}
			provs := []e2eProvider{account("a1", 1, all), account("a2", 2, true)}
			stC := e2eStore(files, func(string) bool { return true })
			provs = append(provs, e2eProv("c", fakeserver.New(t, fakeserver.Options{Store: stC}), true))
			if all {
				srvD := fakeserver.New(t, fakeserver.Options{Store: e2eStore(files, nil), StoreOpts: fakeserver.StoreOptions{ReaderOnly: true}})
				provs = append(provs, e2eProv("d", srvD, false))
			}
			var out string
			lost := 0
			if all {
				out = e2eGaveUp(t, provs, files, "providerDown): provider group 'a'")
			} else {
				dir := t.TempDir()
				e2eWriteNZB(t, filepath.Join(dir, "job.nzb"), files)
				cmd := e2eCmd(t, dir, provs, "-nzb", "job.nzb", "-cd", "cache")
				b, _ := cmd.CombinedOutput()
				// the article in hand on each connection of a2 may be lost: then the run fails
				if out = string(b); strings.Contains(out, "gave up (errors)") {
					lost = 2
				}
				if code := cmd.ProcessState.ExitCode(); (code != 0) != (lost > 0) || (len(stC.Posted()) < parts) != (lost > 0) {
					t.Errorf("exit code %d with %d of %d articles delivered\n%s", code, len(stC.Posted()), parts, e2eTail(b))
				}
			}

			if !strings.Contains(out, "provider 'a2' is down") || strings.Contains(out, "provider 'a1' is down") != all {
				t.Fatalf("not the intended accounts went down\n%s", e2eTail([]byte(out)))
			}
			if n := len(stC.Posted()); n < parts-lost {
				t.Errorf("c got %d of %d articles, want at least %d\n%s", n, parts, parts-lost, e2eTail([]byte(out)))
			}
		})
	}
}

// An account that is down and alone in its group keeps taking the articles while its
// other worker still connects: when that one fails, nobody else would.
func TestDownCheckerAloneStays(t *gotesting.T) {
	p := testPool(t, "").provider
	p.Group, p.Enabled, p.MaxConns = "p", true, 2
	conn, peer := net.Pipe()
	defer peer.Close()
	p.ConnPool.ParkConn(1, &ConnItem{conn: conn}, "test")
	p.markDown(errors.New("test"))
	item := testItem("a")
	item.errorOn, item.ignoreDlOn = map[int]bool{}, map[int]bool{}
	s := &SESSION{mux: &loggedrwmutex.LoggedSyncRWMutex{Name: "TEST-SESSION"}, stopChan: make(chan struct{}),
		providerList: []*Provider{p}, segmentList: []*segmentChanItem{item}}
	s.makeSegmentChans(1)
	var waitWorker, waitPool sync.WaitGroup
	waitWorker.Add(3)
	waitPool.Add(1)
	go s.GoWorker(1, p, &waitWorker, &waitPool)
	for i, checked := 0, 0; checked != 1; i++ {
		if i == 300 {
			t.Error("the article was never marked as checked")
			break
		}
		time.Sleep(10 * time.Millisecond)
		item.mux.RLock()
		checked = item.checkedOn
		item.mux.RUnlock()
	}
	s.StopRoutines()
	waitPool.Wait()
	if !closedWithin(s.segmentChansCheck["p"], 5*time.Second) { // it reads cfg, which later tests change
		t.Error("the feeder is still running")
	}
}

// One "400" to a STAT, after which the server closes the connection, says
// nothing about the article: it is asked again, and refreshed.
func TestE2EStatOddReply(t *gotesting.T) {
	files := []e2eFile{e2eMakeFile("odd.bin", yenc.Random, 1000, 1000, 1, yenc.Options{})}
	opts := fakeserver.StoreOptions{ReaderOnly: true, BeforeReply: e2eOnNth("STAT", 1, func(c *fakeserver.Conn) {
		_ = c.WriteLines("400 closing")
		_ = c.Raw().Close()
	})}
	srvA := fakeserver.New(t, fakeserver.Options{Store: e2eStore(files, nil), StoreOpts: opts})
	stB := e2eStore(files, func(string) bool { return true })
	srvB := fakeserver.New(t, fakeserver.Options{Store: stB})
	out := e2eRun(t, t.TempDir(), []e2eProvider{e2eProv("a", srvA, false), e2eProv("b", srvB, true)}, files)
	if n := len(stB.Posted()); n != 1 || !strings.Contains(out, "avail: 1 | miss: 0 | dl: 1 | up: 0 | @ 'a'") {
		t.Errorf("b got %d posts, want 1, and a must have the article\n%s", n, e2eTail([]byte(out)))
	}
}

// An account that refuses every STAT: the run ends and fails, and nothing is reported as missing.
func TestE2EStatRefused(t *gotesting.T) {
	files := e2eFiles()
	srv := fakeserver.New(t, fakeserver.Options{Store: e2eStore(files, nil), StoreOpts: fakeserver.StoreOptions{ReaderOnly: true},
		Faults: fakeserver.Faults{Override: map[string][]string{"STAT": {"502 Access denied"}}}})
	out := e2eGaveUp(t, []e2eProvider{e2eProv("a", srv, false)}, files, "errors", "-checkonly")
	if !strings.Contains(out, "avail: 0 | miss: 0 | @ 'a'") {
		t.Errorf("refused articles reported as missing\n%s", e2eTail([]byte(out)))
	}
}

// b drops the connection of the first CAPABILITIES: it is asked again and
// still gets the article it lacks.
func TestE2ECapabilitiesRetry(t *gotesting.T) {
	files := e2eFiles()
	missing := files[0].ids[1]
	srvA := fakeserver.New(t, fakeserver.Options{Store: e2eStore(files, nil), StoreOpts: fakeserver.StoreOptions{ReaderOnly: true}})
	srvB := fakeserver.New(t, fakeserver.Options{Store: e2eStore(files, func(id string) bool { return id == missing }),
		StoreOpts: fakeserver.StoreOptions{BeforeReply: e2eOnNth("CAPABILITIES", 1, func(c *fakeserver.Conn) { _ = c.Raw().Close() })}})
	out := e2eRun(t, t.TempDir(), []e2eProvider{e2eProv("a", srvA, false), e2eProv("b", srvB, true)}, files)
	if n := srvB.Count("POST"); n != 1 || strings.Contains(out, "force NoUpload=true") {
		t.Errorf("b got %d POST commands, want 1\n%s", n, e2eTail([]byte(out)))
	}
}
