package main

// End-to-end tests of what NZBreX makes of the replies to POST and IHAVE.

import (
	"strings"
	"sync/atomic"
	gotesting "testing"
	"time"

	"github.com/go-while/nntp-testkit/fakeserver"
	"github.com/go-while/nntp-testkit/yenc"
)

// e2eUpTarget starts a provider that lacks every article and takes uploads with
// cmd (POST or IHAVE). reply answers the n-th upload, counted over all
// connections: first, if set, instead of the 340 or 335 (a 400 also closes the
// connection), else final after the article. stored counts the 240 and 235.
func e2eUpTarget(t *gotesting.T, cmd string, reply func(n int64) (first, final string)) (srv *fakeserver.Server, stored *atomic.Int64) {
	var n atomic.Int64
	stored = new(atomic.Int64)
	srv = fakeserver.New(t, fakeserver.Options{Handler: fakeserver.LineHandler(func(c *fakeserver.Conn, line string) ([]string, bool) {
		switch word, _, _ := strings.Cut(line, " "); word {
		case "CAPABILITIES":
			return []string{"101 Capabilities", "VERSION 2", "READER", cmd, "."}, false
		case "STAT":
			return []string{"430 No such article"}, false
		case "QUIT":
			return []string{"205 Bye"}, true
		case cmd:
			first, final := reply(n.Add(1))
			if first != "" {
				return []string{first}, strings.HasPrefix(first, "400")
			}
			if c.WriteLines(map[string]string{"POST": "340 Send it", "IHAVE": "335 Send it"}[cmd]) != nil {
				return nil, true
			}
			if _, err := c.ReadDotBlock(); err != nil {
				return nil, true
			}
			if strings.HasPrefix(final, "24") || strings.HasPrefix(final, "235") {
				stored.Add(1)
			}
			return []string{final}, false
		}
		return []string{"500 What?"}, false
	})})
	return srv, stored
}

// e2eUpload runs NZBreX with a file of n small articles that provider a has and
// the targets lack.
func e2eUpload(t *gotesting.T, n int, targets []e2eProvider, args ...string) string {
	t.Helper()
	files := []e2eFile{e2eMakeFile("up.bin", yenc.Random, n*2000, 2000, 3, yenc.Options{})}
	src := fakeserver.New(t, fakeserver.Options{Store: e2eStore(files, nil), StoreOpts: fakeserver.StoreOptions{ReaderOnly: true}})
	return e2eRun(t, t.TempDir(), append([]e2eProvider{e2eProv("a", src, false)}, targets...), files, args...)
}

// An article that b rejects (437) while c still lacks it keeps its mem slot. The
// slot used to go back with the article still in memory: -mem did not hold, and c's
// upload routine waited for a slot that only articles queued behind it could free.
func TestE2ERejectedArticleKeepsMemSlot(t *gotesting.T) {
	t.Parallel()
	const n = 30
	srvB, _ := e2eUpTarget(t, "IHAVE", func(int64) (string, string) { return "", "437 Too old" })
	srvC, stored := e2eUpTarget(t, "POST", func(int64) (string, string) {
		time.Sleep(100 * time.Millisecond) // slower than the downloads
		return "", "240 Posted"
	})
	c := e2eProv("c", srvC, true)
	c.MaxConns = 1
	out := e2eUpload(t, n, []e2eProvider{e2eProv("b", srvB, true), c}, "-mem", "4", "-debugworker")
	if srvB.Count("IHAVE") == 0 {
		t.Fatal("b was never offered an article, nothing tested")
	}
	if got := stored.Load(); got != n {
		t.Errorf("c got %d articles, want %d\n%s", got, n, e2eTail([]byte(out)))
	}
	if got := strings.Count(out, "item not memlocked"); got != 0 {
		t.Errorf("%d articles reached an upload routine without a mem slot", got)
	}
}

// 436 (try again later), to the command and after the article: the article is
// offered again, and the pending retries (2 x 15 s) hold off the divider's force quit.
func TestE2EIHAVE436IsRetried(t *gotesting.T) {
	t.Parallel()
	srv, stored := e2eUpTarget(t, "IHAVE", func(n int64) (string, string) {
		switch n {
		case 1:
			return "436 Try again later", ""
		case 2:
			return "", "436 Try again later"
		}
		return "", "235 Stored"
	})
	out := e2eUpload(t, 1, []e2eProvider{e2eProv("b", srv, true)})
	if got := srv.Count("IHAVE"); got != 3 || stored.Load() != 1 {
		t.Errorf("%d IHAVE, %d stored, want 3 and 1\n%s", got, stored.Load(), e2eTail([]byte(out)))
	}
}

// A refused article (435, 437, 440, 441) leaves the connection usable: no new
// login for each of them.
func TestE2ERefusedUploadKeepsConn(t *gotesting.T) {
	const n = 20
	for _, c := range []struct{ cmd, first, final string }{
		{"IHAVE", "435 Not wanted", ""},
		{"POST", "440 Posting not allowed", ""},
		{"POST", "", "441 Posting failed"},
	} {
		t.Run(c.cmd+" "+c.first+c.final, func(t *gotesting.T) {
			t.Parallel()
			srv, _ := e2eUpTarget(t, c.cmd, func(int64) (string, string) { return c.first, c.final })
			out := e2eUpload(t, n, []e2eProvider{e2eProv("b", srv, true)})
			if got := srv.Count(c.cmd); got != n {
				t.Errorf("%d %s, want %d (one per article)\n%s", got, c.cmd, n, e2eTail([]byte(out)))
			}
			if got := srv.Accepted(); got > 3 { // CAPABILITIES and two workers
				t.Errorf("%d connections for %d refused articles, want at most 3", got, n)
			}
		})
	}
}

// A 400 on an idle connection says nothing about the article: it is uploaded
// over a new connection. It used to count as refused for good.
func TestE2EUploadAfterIdleTimeout(t *gotesting.T) {
	for cmd, ok := range map[string]string{"POST": "240 Posted", "IHAVE": "235 Stored"} {
		t.Run(cmd, func(t *gotesting.T) {
			t.Parallel()
			srv, stored := e2eUpTarget(t, cmd, func(n int64) (string, string) {
				if n == 1 {
					return "400 Idle timeout, closing connection", ""
				}
				return "", ok
			})
			out := e2eUpload(t, 1, []e2eProvider{e2eProv("b", srv, true)})
			if got := srv.Count(cmd); got != 2 || stored.Load() != 1 {
				t.Errorf("%d %s, %d stored, want 2 and 1\n%s", got, cmd, stored.Load(), e2eTail([]byte(out)))
			}
		})
	}
}
