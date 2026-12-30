package main

// Tests, most of them end to end: downloads that fail, and accounts that go away for good.

import (
	"bufio"
	"net"
	"net/textproto"
	"path/filepath"
	"strings"
	"sync"
	gotesting "testing"
	"time"

	"github.com/go-while/nntp-testkit/fakeserver"
	"github.com/go-while/nntp-testkit/yenc"
)

// e2eReader is a provider without uploads that has all files, with the given faults and hook.
func e2eReader(t *gotesting.T, name string, files []e2eFile, f fakeserver.Faults, hook func(*fakeserver.Conn, string, string, string)) (e2eProvider, *fakeserver.Server) {
	srv := fakeserver.New(t, fakeserver.Options{Store: e2eStore(files, nil), Faults: f,
		StoreOpts: fakeserver.StoreOptions{ReaderOnly: true, BeforeReply: hook}})
	return e2eProv(name, srv, false), srv
}

// a is the only source of an article that b lacks. One dropped connection does not lose the
// article; when each download fails, the third is the last one and the run fails.
func TestE2EOnlySourceDropsConn(t *gotesting.T) {
	files := []e2eFile{e2eMakeFile("drop.bin", yenc.Random, 3000, 1000, 1, yenc.Options{})}
	missing := files[0].ids[1]
	for _, c := range []struct {
		name          string
		faults        fakeserver.Faults
		hook          func(*fakeserver.Conn, string, string, string)
		asked, posted int
	}{
		{"once", fakeserver.Faults{}, e2eOnNth("ARTICLE", 1, func(c *fakeserver.Conn) { _ = c.Raw().Close() }), 2, 1},
		{"always", fakeserver.Faults{DropInMultiline: map[string]int{"ARTICLE": 3}}, nil, maxItemFails, 0},
	} {
		t.Run(c.name, func(t *gotesting.T) {
			t.Parallel()
			a, srvA := e2eReader(t, "a", files, c.faults, c.hook)
			stB := e2eStore(files, func(id string) bool { return id == missing })
			b := e2eProv("b", fakeserver.New(t, fakeserver.Options{Store: stB}), true)
			var out string
			if provs := []e2eProvider{a, b}; c.posted == 0 {
				out = e2eGaveUp(t, provs, files, "errors")
			} else {
				out = e2eRun(t, t.TempDir(), provs, files)
			}
			if asked, posted := srvA.Count("ARTICLE"), len(stB.Posted()); asked != c.asked || posted != c.posted {
				t.Errorf("%d ARTICLE and %d posts, want %d and %d\n%s", asked, posted, c.asked, c.posted, e2eTail([]byte(out)))
			}
		})
	}
}

// e2eNoGreeting is an account whose server closes each connection without a word: no worker
// of it ever starts, but nothing marks it as down while it connects.
func e2eNoGreeting(t *gotesting.T, name string) e2eProvider {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()
	return e2eProvider{Name: name, Group: name, Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, Enabled: true,
		NoUpload: true, Newsreader: true, TCPMode: "tcp4", MaxConns: 2, MaxConnErrors: 1}
}

// Two accounts of one group, a2 never gets a connection. An article that a1 fails to deliver,
// or was to deliver when it went away, was queued again for a2, taken by a1, and so on without end.
func TestE2EGroupAccountNeverStarts(t *gotesting.T) {
	files := []e2eFile{e2eMakeFile("group.bin", yenc.Random, 1000, 1000, 1, yenc.Options{})}
	provs := func(a1 e2eProvider) []e2eProvider {
		a2 := e2eNoGreeting(t, "a2")
		a1.Group, a2.Group, a1.MaxConnErrors = "a", "a", 1
		stB := e2eStore(files, func(string) bool { return true })
		return []e2eProvider{a1, a2, e2eProv("b", fakeserver.New(t, fakeserver.Options{Store: stB}), true)}
	}
	t.Run("a1 fails", func(t *gotesting.T) {
		t.Parallel()
		a1, srv := e2eReader(t, "a1", files, fakeserver.Faults{DropInMultiline: map[string]int{"ARTICLE": 3}}, nil)
		out := e2eGaveUp(t, provs(a1), files, "errors")
		if n := srv.Count("ARTICLE"); n != maxItemFails {
			t.Errorf("%d ARTICLE, want %d\n%s", n, maxItemFails, e2eTail([]byte(out)))
		}
	})
	t.Run("a1 goes away", func(t *gotesting.T) {
		t.Parallel()
		a1, _ := e2eReader(t, "a1", files, fakeserver.Faults{}, e2eOnNth("ARTICLE", 1, func(c *fakeserver.Conn) {
			_ = c.Raw().Close() // before the reply
			go c.Server().Close()
		}))
		e2eGaveUp(t, provs(a1), files, "providerDown): provider group 'a'")
	})
}

// The log line for a 430 to ARTICLE read the item's maps without its lock, while the divider
// may write them. Only the race detector sees it (go test -race).
func TestDownload430Race(t *gotesting.T) {
	s, item := testReupItem("a", "b")
	item.ignoreDlOn = map[int]bool{}
	cli, srv := net.Pipe()
	defer cli.Close()
	go func() {
		defer srv.Close()
		for c := textproto.NewConn(srv); ; {
			if _, err := c.ReadLine(); err != nil || c.PrintfLine("430 No such article") != nil {
				return
			}
		}
	}()
	sharedCC := make(chan *ConnItem, 1)
	sharedCC <- &ConnItem{c: s.providerList[0].ConnPool, conn: cli, srvtp: textproto.NewConn(cli), writer: bufio.NewWriter(cli)}
	done := make(chan struct{})
	var divider sync.WaitGroup
	divider.Go(func() {
		for {
			select {
			case <-done:
				return
			default:
				item.mux.Lock()
				item.ignoreDlOn[1] = true
				item.mux.Unlock()
			}
		}
	})
	for range 50 {
		if code, err := s.GoDownsRoutine(1, s.providerList[0], item, sharedCC); code != 430 || err != nil {
			t.Fatalf("code=%d err=%v, want 430", code, err)
		}
	}
	close(done)
	divider.Wait()
}

// e2eGaveUp runs NZBreX, wants it to fail for that reason, and returns its output.
func e2eGaveUp(t *gotesting.T, provs []e2eProvider, files []e2eFile, reason string, args ...string) string {
	t.Helper()
	dir := t.TempDir()
	e2eWriteNZB(t, filepath.Join(dir, "job.nzb"), files)
	cmd := e2eCmd(t, dir, provs, append(args, "-nzb", "job.nzb", "-cd", "cache")...)
	out, _ := cmd.CombinedOutput()
	if code := cmd.ProcessState.ExitCode(); code != 1 || !strings.Contains(string(out), "gave up ("+reason) {
		t.Errorf("exit code %d, want 1 and the reason %s\n%s", code, reason, e2eTail(out))
	}
	return string(out)
}

// b goes away during the check: most articles are never refreshed there. That was reported as done.
func TestE2EProviderGoesAway(t *gotesting.T) {
	files := []e2eFile{e2eMakeFile("away.bin", yenc.Random, 30*1000, 1000, 1, yenc.Options{})}
	a, _ := e2eReader(t, "a", files, fakeserver.Faults{}, nil)
	b := e2eProv("b", fakeserver.New(t, fakeserver.Options{Store: e2eStore(files, func(string) bool { return true }),
		StoreOpts: fakeserver.StoreOptions{BeforeReply: e2eOnNth("STAT", 4, func(c *fakeserver.Conn) { go c.Server().Close() })},
		Faults:    fakeserver.Faults{Delay: map[string]time.Duration{"STAT": 30 * time.Millisecond}}}), true)
	b.MaxConnErrors = 1
	e2eGaveUp(t, []e2eProvider{a, b}, files, "providerDown): provider group 'b'")
}

// b goes away with fewer commands left to fail than it has conns: the others still count as
// open, so b is not marked down. An article that it never got was reported as done.
func TestE2EProviderGoesAwayLate(t *gotesting.T) {
	files := []e2eFile{e2eMakeFile("late.bin", yenc.Random, 2000, 1000, 1, yenc.Options{})}
	for _, atCheck := range []bool{false, true} {
		t.Run(map[bool]string{false: "before the upload", true: "at the last check"}[atCheck], func(t *gotesting.T) {
			t.Parallel()
			o := fakeserver.Options{Store: e2eStore(files, func(id string) bool { return id == files[0].ids[1] })}
			if atCheck {
				o.StoreOpts.BeforeReply = e2eOnNth("STAT", 2, func(c *fakeserver.Conn) { go c.Server().Close() })
				o.Faults.Delay = map[string]time.Duration{"STAT": 100 * time.Millisecond}
			}
			srvB := fakeserver.New(t, o)
			a, _ := e2eReader(t, "a", files, fakeserver.Faults{}, e2eOnNth("ARTICLE", 1, func(*fakeserver.Conn) { srvB.Close() }))
			b := e2eProv("b", srvB, true)
			b.MaxConns, b.MaxConnErrors = 5, 1
			// "errors", or "providerDown" when b went away before its other conns were up (a slow machine)
			out := e2eGaveUp(t, []e2eProvider{a, b}, files, "")
			if !strings.Contains(out, "gave up (errors)") && !strings.Contains(out, "gave up (providerDown): provider group 'b'") {
				t.Errorf("gave up for another reason:\n%s", e2eTail([]byte(out)))
			}
		})
	}
}
