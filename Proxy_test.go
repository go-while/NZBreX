package main

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/textproto"
	"os"
	"strconv"
	"strings"
	gotesting "testing" // Workers.go declares a const named testing
	"time"

	"github.com/go-while/nntp-testkit/fakeserver"
)

// Plan 5.1: textproto's ReadLine has no limit; the old "> 128" check came after
// the whole line was in memory, and 128 was too short for long message-IDs.
func TestReadCommandLineLimit(t *gotesting.T) {
	long := strings.Repeat("x", 600)
	ok := "ARTICLE <" + strings.Repeat("a", 250) + "@x>" // 263 bytes: fine
	br := bufio.NewReaderSize(strings.NewReader(long+"\r\n"+ok+"\r\n"), 64)
	if _, err := readCommandLine(br); err != errLineTooLong {
		t.Fatalf("600-byte line: err=%v, want errLineTooLong", err)
	}
	if line, err := readCommandLine(br); err != nil || line != ok {
		t.Fatalf("line after the long one: %q err=%v", line, err)
	}
}

func TestReadDotLinesLimited(t *gotesting.T) {
	tp := func(s string) *bufio.Reader { return bufio.NewReader(strings.NewReader(s)) }
	r := newTextprotoReader(tp("a\r\n..b\r\n.\r\n"))
	lines, err := readDotLinesLimited(r, 100)
	if err != nil || len(lines) != 2 || lines[1] != ".b" {
		t.Fatalf("lines=%q err=%v", lines, err)
	}
	r = newTextprotoReader(tp(strings.Repeat("0123456789\r\n", 20) + ".\r\n"))
	if _, err := readDotLinesLimited(r, 100); err != errReplyTooLarge {
		t.Fatalf("200-byte block with a 100-byte cap: err=%v", err)
	}
}

// Plan 5.1: the negative cache only shrank on lookups, and a numeric miss
// (keyed by the bare number) hid that number in every group.
func TestNegCacheCapPurgeAndGroupKeys(t *gotesting.T) {
	old := articleNotFound
	articleNotFound = &ArticleNotFound{Map: make(map[string]map[string]time.Time)}
	defer func() { articleNotFound = old }()

	SetArticleNotFoundAtProviderGroup("alt.a:5", "pg")
	if IsArticleNotFoundAtProviderGroup("alt.b:5", "pg") {
		t.Fatal("a miss of article 5 in alt.a hides article 5 in alt.b")
	}
	if !IsArticleNotFoundAtProviderGroup("alt.a:5", "pg") {
		t.Fatal("miss not cached")
	}
	for i := 0; i < negCacheMax+10; i++ {
		SetArticleNotFoundAtProviderGroup(strconv.Itoa(i), "pg2")
	}
	if articleNotFound.n != negCacheMax {
		t.Fatalf("cache holds %d entries, cap %d", articleNotFound.n, negCacheMax)
	}
	purgeNegCache(time.Now().Add(2 * negCacheTTL))
	if articleNotFound.n != 0 || len(articleNotFound.Map) != 0 {
		t.Fatalf("purge left %d entries", articleNotFound.n)
	}
}

// client runs handleConnection on one end of a pipe and returns the other.
func proxyClient(t *gotesting.T) (*bufio.Reader, net.Conn) {
	t.Helper()
	testCfg()
	cli, srv := net.Pipe()
	proxyPreAuthConns.Add(1) // as the accept loop does
	go handleConnection(srv)
	t.Cleanup(func() { cli.Close() })
	return bufio.NewReader(cli), cli
}

func expect(t *gotesting.T, r *bufio.Reader, prefix string) {
	t.Helper()
	line, err := r.ReadString('\n')
	if err != nil || !strings.HasPrefix(line, prefix) {
		t.Fatalf("got %q err=%v, want a line starting with %q", line, err, prefix)
	}
}

func send(t *gotesting.T, c net.Conn, line string) {
	t.Helper()
	c.SetWriteDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Write([]byte(line + "\r\n")); err != nil {
		t.Fatalf("write %q: %v", line, err)
	}
}

// Plan 5.2: syntax errors, unknown commands and long lines disconnected the
// client; RFC 3977 wants 500/501 and the connection kept.
func TestProxyErrorsKeepTheConnection(t *gotesting.T) {
	r, c := proxyClient(t)
	expect(t, r, "20")
	for _, step := range []struct{ cmd, want string }{
		{"MODE FOO", "501"},
		{strings.Repeat("X", 600), "501"},
		{"AUTHINFO USER", "501"},
		{"AUTHINFO PASS x", "482"},
		{"AUTHINFO USER someone001", "381"},
		{"AUTHINFO PASS pw junk", "501"},
		{"GROUP alt.test", "480"},
		{"MODE READER", "201"},
		{"CAPABILITIES", "101"},
	} {
		send(t, c, step.cmd)
		expect(t, r, step.want)
	}
	for { // rest of the capability list
		line, _ := r.ReadString('\n')
		if line == ".\r\n" {
			break
		}
	}
	send(t, c, "QUIT")
	expect(t, r, "205")
}

// Plan 5.1: a client could stay connected forever without logging in.
func TestProxyLoginTimeout(t *gotesting.T) {
	old := proxyLoginTimeout
	proxyLoginTimeout = 300 * time.Millisecond
	defer func() { proxyLoginTimeout = old }()
	r, _ := proxyClient(t)
	expect(t, r, "20")
	done := make(chan string, 1)
	go func() { line, _ := r.ReadString('\n'); done <- line }()
	select {
	case line := <-done:
		if !strings.HasPrefix(line, "400") {
			t.Fatalf("got %q, want 400 before the close", line)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no login timeout")
	}
}

func newTextprotoReader(br *bufio.Reader) *textproto.Reader { return textproto.NewReader(br) }

// A refused TLS client that sent nothing blocked the accept loop: the 400 line
// waits for the handshake, and that had no read deadline.
func TestProxyRefusedSilentTLSClientKeepsAccepting(t *gotesting.T) {
	testCfg()
	proxyPreAuthConns.Add(proxyMaxPreAuth) // all slots taken
	defer proxyPreAuthConns.Add(-proxyMaxPreAuth)
	tlsCfg, _ := fakeserver.TLSConfig(t)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", tlsCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go serveNNTP(ln)

	silent, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	d := &net.Dialer{Timeout: 5 * time.Second} // covers the handshake
	c, err := tls.DialWithDialer(d, "tcp", ln.Addr().String(), &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatalf("client after a silent one: %v", err)
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	expect(t, bufio.NewReader(c), "400")
	silent.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := silent.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("the silent client was not closed: err=%v", err)
	}
}

// proxyUpstream is a provider whose server answers a command line with
// replies[line]; "" closes the connection, a line not listed gets 500.
func proxyUpstream(t *gotesting.T, name string, replies map[string]string) *Provider {
	t.Helper()
	srv := fakeserver.New(t, fakeserver.Options{Handler: func(c *fakeserver.Conn) {
		for {
			line, err := c.ReadLine()
			if err != nil {
				return
			}
			reply, ok := replies[line]
			if !ok {
				reply = "500 unknown command"
			}
			if reply == "" {
				return
			}
			c.WriteLines(strings.Split(reply, "\n")...)
		}
	}})
	p := testPool(t, srv.Addr()).provider // MaxConns 1
	p.Name, p.Group, p.Newsreader = name, name, true
	p.ConnPool.Counter = NewCounter(4)
	return p
}

// proxySession returns a function that runs a command in a logged-in session
// over provs and returns what the client gets.
func proxySession(t *gotesting.T, provs ...*Provider) func(line string) string {
	t.Helper()
	testCfg()
	oldParent, oldCache, oldMax := ProxyParent, articleNotFound, cfg.opt.MaxArtSize
	ProxyParent = &SESSION{providerList: provs}
	articleNotFound = &ArticleNotFound{Map: make(map[string]map[string]time.Time)}
	cfg.opt.MaxArtSize = 1 << 20
	t.Cleanup(func() { ProxyParent, articleNotFound, cfg.opt.MaxArtSize = oldParent, oldCache, oldMax })
	var out bytes.Buffer
	ps := &ProxySession{Authed: true, Username: "somereader", ExpireAt: time.Now().Add(time.Hour).Unix(), Cron: time.Now(),
		CliTp: textproto.NewConn(struct {
			io.ReadWriter
			io.Closer
		}{&out, io.NopCloser(nil)})}
	return func(line string) string {
		out.Reset()
		f := strings.Fields(line)
		if err := ps.handleRequest(f[0], f[1:]); err != nil {
			t.Errorf("%s: %v", line, err)
		}
		return out.String()
	}
}

// An empty list reached the client as one empty line.
func TestProxyRelaysBlocksUnchanged(t *gotesting.T) {
	cmd := proxySession(t, proxyUpstream(t, "a", map[string]string{
		"LIST ACTIVE none.*": "215 list\n.",
		"LIST NEWSGROUPS":    "215 list\na.b text\n\n..dot\n.",
	}))
	for line, want := range map[string]string{
		"LIST ACTIVE none.*": "215 list\r\n.\r\n",
		"LIST NEWSGROUPS":    "215 list\r\na.b text\r\n\r\n..dot\r\n.\r\n",
	} {
		if got := cmd(line); got != want {
			t.Errorf("%s: got %q, want %q", line, got, want)
		}
	}
}

// A list under another success code was left unread and the connection parked:
// the next command got a line of that list as its answer.
func TestProxyUnexpectedSuccessCodeClosesConn(t *gotesting.T) {
	cmd := proxySession(t, proxyUpstream(t, "a", map[string]string{
		"LIST EXTENSIONS": "202 Extensions supported:\nHDR\nOVER\n.",
		"LIST MOTD":       "503 not here",
		"STAT <a@b>":      "223 0 <a@b>",
	}))
	for _, step := range []struct{ line, want string }{
		{"LIST EXTENSIONS", "503"},
		{"STAT <a@b>", "223"},
		{"LIST MOTD", "503 not here"},
		{"STAT <a@b>", "223"},
	} {
		if got := cmd(step.line); !strings.HasPrefix(got, step.want) {
			t.Errorf("%s: got %q, want %s", step.line, got, step.want)
		}
	}
}

// Article numbers are local to a provider: a number is asked only at the one
// that answered GROUP, also after a failure there (b's articles used to be sent).
func TestProxyNumbersStayAtTheSelectedProvider(t *gotesting.T) {
	a := proxyUpstream(t, "a", map[string]string{
		"GROUP alt.t":  "211 3 4 6 alt.t",
		"GROUP alt.no": "411 no such group",
		"ARTICLE 5":    "423 no such number",
		"STAT 5":       "423 no such number",
		"STAT 6":       "223 6 <six@a>",
		"HEAD 4":       "", // drops the connection, as for the next ones
		"STAT 4":       "",
		"OVER 4":       "",
		"HDR Lines 4":  "",
		"LIST":         "",
	})
	b := proxyUpstream(t, "b", map[string]string{
		"GROUP alt.t":  "211 9 1 9 alt.t",
		"GROUP alt.no": "411 no such group",
		"ARTICLE 5":    "220 5 <other@b>\nMessage-ID: <other@b>\n\ntext\n.",
		"HEAD 4":       "221 4 <other@b>\nMessage-ID: <other@b>\n.",
		"STAT 4":       "223 4 <other@b>",
		"STAT 5":       "223 5 <other@b>",
		"NEXT":         "223 5 <other@b>",
		"OVER 4":       "224 overview\n4\tother\n.",
		"HDR Lines 4":  "225 headers\n4 1\n.",
		"LIST":         "215 list\n.",
	})
	cmd := proxySession(t, a, b)
	for _, step := range []struct{ line, want string }{
		{"GROUP alt.t", "211 3 4 6 alt.t"},
		{"ARTICLE 5", "423"},
		{"STAT 5", "423"},
		{"HEAD 4", "503"},
		// twice: the first failure used to drop the selected provider
		{"OVER 4", "503"},
		{"OVER 4", "503"},
		{"HDR Lines 4", "503"},
		{"HDR Lines 4", "503"},
		{"NEXT", "503"},
		{"NEXT", "503"},
		{"LIST", "503"},
		{"OVER 4", "503"},
		{"GROUP alt.no", "411"},
		{"OVER 4", "503"},
		{"STAT 6", "223 6 <six@a>"},
	} {
		if got := cmd(step.line); !strings.HasPrefix(got, step.want) {
			t.Errorf("%s: got %q, want %s", step.line, got, step.want)
		}
	}
}

// 430 and 411 are final for a client: they are sent only when no provider that
// could have the article or group was unreachable or answered with an error.
func TestProxyUnaskedProviderIsNot430(t *gotesting.T) {
	article := "220 0 <a@b>\nMessage-ID: <a@b>\n\ntext\n."
	all := func(reply string) map[string]string {
		return map[string]string{"ARTICLE <a@b>": reply, "HEAD <a@b>": reply, "STAT <a@b>": reply, "GROUP alt.t": reply}
	}
	up := func(name, reply string) *Provider { return proxyUpstream(t, name, all(reply)) }
	down := up("down", "")
	down.ConnPool.openConns = 9 // over MaxConns: GetConn fails at once
	noDownload := up("nodl", "")
	noDownload.NoDownload = true
	sameGroup := up("other", "430 no")
	sameGroup.Group = "drops"
	for _, c := range []struct {
		name  string
		provs []*Provider
		line  string
		want  string
	}{
		{"dropped", []*Provider{up("drops", ""), up("b", "430 no")}, "ARTICLE <a@b>", "503"},
		{"dropped", []*Provider{up("drops", ""), up("b", "430 no")}, "STAT <a@b>", "503"},
		{"dropped, last", []*Provider{up("b", "430 no"), up("drops", "")}, "HEAD <a@b>", "503"},
		{"no conn", []*Provider{down, noDownload}, "ARTICLE <a@b>", "503"},
		{"error reply", []*Provider{up("a", "502 no permission"), up("b", "430 no")}, "ARTICLE <a@b>", "503"},
		{"error reply", []*Provider{up("a", "400 closing"), noDownload}, "STAT <a@b>", "503"},
		{"nobody to ask", []*Provider{noDownload}, "STAT <a@b>", "503"},
		{"dropped, same group answers", []*Provider{up("drops", ""), sameGroup}, "ARTICLE <a@b>", "430"},
		{"dropped, other has it", []*Provider{up("drops", ""), up("b", article)}, "ARTICLE <a@b>", "220"},
		{"all answer", []*Provider{up("a", "430 no"), noDownload, up("b", "430 no")}, "ARTICLE <a@b>", "430"},
		{"no conn", []*Provider{down, up("b", "411 no")}, "GROUP alt.t", "503"},
		{"dropped", []*Provider{up("drops", ""), up("b", "411 no")}, "GROUP alt.t", "503"},
		{"error reply", []*Provider{up("a", "480 login"), up("b", "411 no")}, "GROUP alt.t", "503"},
		{"all answer", []*Provider{up("a", "411 no"), up("b", "411 no")}, "GROUP alt.t", "411"},
	} {
		cmd := proxySession(t, c.provs...)
		for range 2 { // again with b's miss cached
			if got := cmd(c.line); !strings.HasPrefix(got, c.want) {
				t.Errorf("%s: %s: got %q, want %s", c.name, c.line, got, c.want)
			}
		}
	}
}

// A provider's 400, 480 and 502 are about our connection to it: the client gets 503,
// and after 400 (the server closes) the next command gets a new connection.
func TestProxyKeepsProviderRefusals(t *gotesting.T) {
	for _, refusal := range []string{"400 closing", "480 login", "502 no permission"} {
		for _, line := range []string{"OVER 4", "HDR Lines 4", "NEXT"} {
			for _, at := range []string{"GROUP alt.t", "OVER 4", "HDR Lines 4", "STAT 4", "NEXT"} {
				replies := map[string]string{"GROUP alt.t": "211 3 4 6 alt.t", "STAT 4": "223 4 <a@b>", "NEXT": "223 5 <b@b>",
					"OVER 4": "224 overview\n.", "HDR Lines 4": "225 headers\n."}
				p := proxyUpstream(t, "a", replies)
				cmd := proxySession(t, p)
				if got := cmd("GROUP alt.t"); !strings.HasPrefix(got, "211") {
					t.Fatalf("GROUP: %q", got)
				}
				asked := at == "GROUP alt.t" || at == line || line == "NEXT" && at == "STAT 4"
				if !asked {
					continue
				}
				replies[at] = refusal
				if got := cmd(line); !strings.HasPrefix(got, "503") {
					t.Errorf("%s, provider says %s to %s: got %q, want 503", line, refusal, at, got)
				}
				if n := len(p.ConnPool.pool); (n == 0) != strings.HasPrefix(refusal, "400") {
					t.Errorf("%s, provider says %s to %s: %d connections in the pool", line, refusal, at, n)
				}
			}
		}
	}
}
