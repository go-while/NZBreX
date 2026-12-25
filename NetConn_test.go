package main

import (
	"bufio"
	"bytes"
	"github.com/go-while/NZBreX/rapidyenc"
	"io"
	"net"
	"net/textproto"
	"runtime"
	"strings"
	gotesting "testing" // Workers.go declares a const named testing
	"time"

	"github.com/go-while/go-loggedrwmutex"
)

// CMD_IHAVE used to return on a non-335 reply without srvtp.EndResponse, so
// the next command on the same connection blocked forever in StartResponse.
// Seen live: a server shutting down answers 436, the upload is retried on the
// same conn, and the session never ends.
func TestIHAVEReplyNot335KeepsConnUsable(t *gotesting.T) {
	testCfg()
	cli, srv := net.Pipe()
	defer cli.Close()
	defer srv.Close()

	go func() {
		r := bufio.NewReader(srv)
		for _, reply := range []string{"436 Retry later", "435 Not wanted"} {
			line, err := r.ReadString('\n')
			if err != nil || !strings.HasPrefix(line, "IHAVE ") {
				return
			}
			if _, err := srv.Write([]byte(reply + "\r\n")); err != nil {
				return
			}
		}
	}()

	prov := &Provider{Name: "fake", mux: &loggedrwmutex.LoggedSyncRWMutex{Name: "fake"}}
	connitem := &ConnItem{
		c:      &ConnPool{provider: prov},
		conn:   cli,
		srvtp:  textproto.NewConn(cli),
		writer: bufio.NewWriter(cli),
	}
	item := testItem("<a@b>")

	for _, want := range []int{436, 435} {
		done := make(chan int, 1)
		go func() {
			code, _, _, _ := CMD_IHAVE(connitem, item)
			done <- code
		}()
		select {
		case code := <-done:
			if code != want {
				t.Fatalf("CMD_IHAVE code=%d, want %d", code, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("CMD_IHAVE expecting %d blocked: previous response was never ended", want)
		}
	}
}

// Plan 3.7: with -yenctest=3/4 an early return from readDotLines (here: the server
// closes the conn mid-article) left the async decoder goroutine blocked forever,
// and with 4 the deferred ReleaseDecoder handed the decoder back while it was still in use.
func TestReadDotLinesEarlyReturnStopsDecoder(t *gotesting.T) {
	testCfg()
	old := *cfg.opt
	defer func() { *cfg.opt = old }()
	cfg.opt.YencCRC, cfg.opt.MaxArtSize, cfg.opt.RapidYencBufSize = true, 1<<20, 4096
	if async_core_chan == nil { // LaunchSession sets it up
		async_core_chan = make(chan struct{}, 1)
		async_core_chan <- struct{}{}
	}

	for _, mode := range []int{3, 4} {
		cfg.opt.YencTest = mode
		cli, srv := net.Pipe()
		go func() {
			srv.Write([]byte("Subject: x\r\n\r\n=ybegin part=1 total=1 line=128 size=3 name=x\r\n=ypart begin=1 end=3\r\n"))
			srv.Write([]byte("abc\r\n"))
			srv.Close() // no "=yend", no final dot: ReadLine fails
		}()
		prov := &Provider{Name: "fake", mux: &loggedrwmutex.LoggedSyncRWMutex{Name: "fake"}}
		connitem := &ConnItem{c: &ConnPool{provider: prov}, conn: cli, srvtp: textproto.NewConn(cli), writer: bufio.NewWriter(cli)}

		done := make(chan error, 1)
		go func() {
			_, _, _, err := readDotLines(connitem, testItem("<a@b>"), cmdARTICLE)
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil {
				t.Fatalf("yenctest=%d: want a read error", mode)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("yenctest=%d: readDotLines blocked", mode)
		}
		cli.Close()

		// the fix waits for the decoder goroutine before returning; allow a little slack anyway
		deadline := time.Now().Add(time.Second)
		for {
			buf := make([]byte, 1<<20)
			stacks := string(buf[:runtime.Stack(buf, true)])
			if !strings.Contains(stacks, ".readDotLines.func") { // package path differs under go test
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("yenctest=%d: async decoder goroutine still running after readDotLines returned", mode)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

func readArticle(t *gotesting.T, mode int, body string) (int, *segmentChanItem) {
	t.Helper()
	cli, srv := net.Pipe()
	defer cli.Close()
	go func() {
		srv.Write([]byte(body))
		srv.Write([]byte(".\r\n"))
	}()
	defer srv.Close()
	prov := &Provider{Name: "fake", mux: &loggedrwmutex.LoggedSyncRWMutex{Name: "fake"}}
	connitem := &ConnItem{c: &ConnPool{provider: prov}, conn: cli, srvtp: textproto.NewConn(cli), writer: bufio.NewWriter(cli)}
	item := testItem("<a@b>")
	type res struct {
		code int
		err  error
	}
	done := make(chan res, 1)
	go func() {
		code, _, _, err := readDotLines(connitem, item, cmdARTICLE)
		done <- res{code, err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("yenctest=%d: readDotLines err=%v", mode, r.err)
		}
		return r.code, item
	case <-time.After(3 * time.Second):
		t.Fatalf("yenctest=%d: readDotLines blocked", mode)
	}
	return 0, nil
}

// Plan 5.2: a broken yEnc article set content = nil, but the 99932 (bad crc)
// return sat inside "if !brokenYenc", so readDotLines returned success with
// no content: the proxy sent an empty 220, a download worker an empty article.
// A plain-text article (no =ybegin) in mode 4 was "broken" too and came back empty.
func TestReadDotLinesBrokenYencIsBadCrc(t *gotesting.T) {
	testCfg()
	old := *cfg.opt
	defer func() { *cfg.opt = old }()
	cfg.opt.YencCRC, cfg.opt.MaxArtSize, cfg.opt.RapidYencBufSize, cfg.opt.YencTest = true, 1<<20, 4096, 4
	if async_core_chan == nil { // LaunchSession sets it up
		async_core_chan = make(chan struct{}, 1)
		async_core_chan <- struct{}{}
	}

	// =ybegin and =ypart, but no =yend: rapidyenc fails
	code, item := readArticle(t, 4, "Subject: x\r\nMessage-ID: <a@b>\r\n\r\n=ybegin part=1 total=1 line=128 size=3 name=x\r\n=ypart begin=1 end=3\r\nabc\r\n")
	if code != 99932 {
		t.Fatalf("broken yEnc article: code=%d len(article)=%d, want 99932 (bad crc)", code, len(item.article))
	}

	code, item = readArticle(t, 4, "Subject: plain\r\nMessage-ID: <a@b>\r\n\r\nhello world\r\nsecond line\r\n")
	if code == 99932 || len(item.article) == 0 {
		t.Fatalf("plain text article: code=%d len(article)=%d, want its content", code, len(item.article))
	}
}

// The same checks with -yencgo: the pure-Go decoder behind the same Decoder.
func TestReadDotLinesWithGoDecoder(t *gotesting.T) {
	rapidyenc.UseGoDecoder = true
	defer func() { rapidyenc.UseGoDecoder = false }()
	t.Run("EarlyReturnStopsDecoder", TestReadDotLinesEarlyReturnStopsDecoder)
	t.Run("BrokenYencIsBadCrc", TestReadDotLinesBrokenYencIsBadCrc)
}

// readAs reads art as the answer to "ARTICLE <a@b>", an article of size bytes in the NZB.
func readAs(m yencMode, size int, art string) (int, *segmentChanItem) {
	cfg.opt.YencCRC, cfg.opt.YencTest, rapidyenc.UseGoDecoder = m.mode != 0, m.mode, m.goDec
	conn := memConn{bytes.NewReader([]byte(art))}
	prov := &Provider{Name: "fake", mux: &loggedrwmutex.LoggedSyncRWMutex{Name: "fake"}}
	item := testItem("<a@b>")
	item.segment.Bytes = size
	code, _, _, _ := readDotLines(&ConnItem{c: &ConnPool{provider: prov}, conn: conn, srvtp: textproto.NewConn(conn)}, item, cmdARTICLE)
	return code, item
}

// A 220 without an article came back as success with item.size 0: the download
// routine ended the process. A copy that can't be the article is damaged (99932),
// in every -yenctest mode and without -crc32.
func TestReadDotLinesDamagedArticle(t *gotesting.T) {
	yencModesSetup(t)
	cfg.opt.CleanHeaders = true
	for _, c := range []struct {
		name, art string
		size      int  // in the NZB
		crcOnly   bool // found with -crc32 only
	}{
		{"nothing", ".\r\n", 0, false},
		{"only removed headers", "Path: x\r\nDate: y\r\n.\r\n", 0, false},
		{"only headers", "Message-ID: <a@b>\r\nSubject: x\r\n.\r\n", 0, false},
		{"empty body", "Message-ID: <a@b>\r\nSubject: x\r\n\r\n.\r\n", 0, false},
		{"cut off before =ybegin", "Message-ID: <a@b>\r\n\r\nposted with example\r\n.\r\n", 750_000, true},
		{"another article", "Message-ID: <c@d>\r\n\r\nhello world\r\n.\r\n", 0, false},
		{"no Message-ID", "Subject: x\r\n\r\nMessage-ID: <a@b>\r\n.\r\n", 0, false},
	} {
		for _, m := range yencModes() {
			want := 99932
			if c.crcOnly && m.mode == 0 {
				want = 1
			}
			if code, item := readAs(m, c.size, c.art); code != want || (code == 99932) != (item.size == 0) {
				t.Errorf("mode %s, %s: code=%d size=%d, want code %d", m.name, c.name, code, item.size, want)
			}
		}
	}
	plain := "message-id:<a@b> \r\n\r\nhello world\r\n.\r\n"
	for _, m := range yencModes() {
		if code, item := readAs(m, len(plain), plain); code != 1 || len(item.article) == 0 {
			t.Errorf("mode %s, short plain text: code=%d, want accepted", m.name, code)
		}
	}
}

// -maxartsize did not stop a line without an end (it was collected whole before
// the check) nor endless empty lines (they counted as 0 bytes).
func TestReadDotLinesBoundsMemory(t *gotesting.T) {
	yencModesSetup(t)
	cfg.opt.YencCRC, cfg.opt.MaxArtSize = false, 64<<10
	for name, body := range map[string]string{"endless line": strings.Repeat("a", 1<<20), "empty lines": strings.Repeat("\r\n", 1<<19)} {
		cli, srv := net.Pipe()
		sent := make(chan int, 1)
		go func() {
			n, _ := srv.Write([]byte("Message-ID: <a@b>\r\n\r\n" + body))
			srv.Close()
			sent <- n
		}()
		conn := &idleConn{Conn: cli}
		_, _, _, err := readDotLines(&ConnItem{c: testPool(t, ""), conn: conn, srvtp: textproto.NewConn(conn)}, testItem("<a@b>"), cmdARTICLE)
		cli.Close()
		if n := <-sent; err == nil || n > 128<<10 {
			t.Errorf("%s: %d bytes read, err=%v; want an error soon after 64 KiB", name, n, err)
		}
	}
}

// A provider that keeps sending a little of a reply renewed the idle timeout
// forever, also after the session had stopped. A reply that ends in time is kept.
func TestStopEndsTricklingReply(t *gotesting.T) {
	yencModesSetup(t)
	cfg.opt.YencCRC = false
	shortIdle(t, 2*time.Second)
	for _, endless := range []bool{false, true} {
		stop := make(chan struct{})
		c := testPool(t, serveScript(t, func(_ string, w net.Conn) {
			io.WriteString(w, "220 0 <a@b>\r\nMessage-ID: <a@b>\r\n\r\n")
			for i := 0; endless || i < 15; i++ { // 1.5 s, the stop comes after 1.2 s
				time.Sleep(100 * time.Millisecond)
				if _, err := io.WriteString(w, "a"); err != nil {
					return
				}
			}
			io.WriteString(w, "\r\n.\r\n")
		}))
		c.sessStop = stop
		ci, err := c.connect()
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			_, _, _, err := CMD(ci, testItem("<a@b>"), cmdARTICLE)
			done <- err
		}()
		time.Sleep(1200 * time.Millisecond)
		close(stop)
		select {
		case err := <-done:
			if (err != nil) != endless {
				t.Errorf("endless=%t: err=%v", endless, err)
			}
		case <-time.After(8 * time.Second):
			t.Fatalf("endless=%t: still reading 8 s after the stop", endless)
		}
	}
}

// yencModesAccept wants art, intact yEnc with text around the block, accepted in every mode.
func yencModesAccept(t *gotesting.T, name string, art []byte) {
	t.Helper()
	for _, m := range yencModes() {
		if code, err := yencModesRead(m, art); err != nil || code != 1 {
			t.Errorf("mode %s, %s: code=%d err=%v, want accepted", m.name, name, code, err)
		}
	}
}

// Modes 2 and 3 decoded text outside the yEnc block as data: a false bad article.
func TestYencModesTextAroundBlock(t *gotesting.T) {
	yencModesSetup(t)
	good := yencModesArticle(10_000, false)
	for _, text := range []string{"posted with example", "ends with ="} {
		yencModesAccept(t, "text before", bytes.Replace(good, []byte("=ybegin "), []byte(text+"\r\n=ybegin "), 1))
		yencModesAccept(t, "text after", append(bytes.Clone(good[:len(good)-3]), text+"\r\n.\r\n"...))
	}
}

// Mode 4 took a text line before =ybegin that looks like uuencode for the
// start of the data and skipped the yEnc block: a false bad article.
func TestYencModesTextLikeUuencode(t *gotesting.T) {
	yencModesSetup(t)
	good := yencModesArticle(10_000, false)
	for _, text := range []string{"M" + strings.Repeat("a", 59), "M" + strings.Repeat("a", 60), "begin 644 something"} {
		yencModesAccept(t, text, bytes.Replace(good, []byte("=ybegin "), []byte(text+"\r\n=ybegin "), 1))
	}
}

// checkSent wants article sent as want, by CMD_POST and by CMD_IHAVE. A Date
// header that is not older than a minute reads "Date: NOW" in want.
func checkSent(t *gotesting.T, name string, article []string, want string) {
	t.Helper()
	for _, c := range []struct {
		send    func(*ConnItem, *segmentChanItem) (int, string, uint64, error)
		replies string
	}{{CMD_POST, "340 send it\r\n240 ok\r\n"}, {CMD_IHAVE, "335 send it\r\n235 ok\r\n"}} {
		conn := memConn{bytes.NewReader([]byte(c.replies))}
		var out bytes.Buffer
		item := testItem("<a@b>")
		item.article = article
		code, _, _, err := c.send(&ConnItem{c: &ConnPool{provider: &Provider{Name: "fake"}}, conn: conn, srvtp: textproto.NewConn(conn), writer: bufio.NewWriter(&out)}, item)
		if err != nil {
			t.Fatalf("%s: code=%d err=%v", name, code, err)
		}
		lines := strings.Split(out.String(), "\r\n")
		for i, l := range lines {
			if d, err := time.Parse("Date: "+time.RFC1123Z, l); err == nil && time.Since(d) < time.Minute {
				lines[i] = "Date: NOW"
			}
		}
		if got := strings.Join(lines, "\n"); got != want {
			t.Errorf("%s (reply %d): sent\n%s\nwant\n%s", name, code, got, want)
		}
	}
}

// Header names have no case: "NNTP-Posting-Host:" is on the list as "Nntp-".
func TestCleanHeadersIgnoresCase(t *gotesting.T) {
	yencModesSetup(t)
	cfg.opt.CleanHeaders = true
	_, item := readAs(yencMode{}, 0, "NNTP-Posting-Host: h\r\n\tfolded\r\ndate: old\r\nPATH: p\r\nx: kept\r\nMessage-ID: <a@b>\r\nSubject: s\r\n folded\r\n\r\ndate: body\r\n.\r\n")
	checkSent(t, "other spellings", item.article, "x: kept\nMessage-ID: <a@b>\nSubject: s\n folded\nDate: NOW\nPath: not-for-mail\n\ndate: body\n.\n")
}

// Without -cleanhdr, or with a list that has no "Path:", an upload had two of them.
func TestUploadHasOneDateAndPath(t *gotesting.T) {
	yencModesSetup(t)
	old := cleanHeader
	defer func() { cleanHeader = old }()
	art := "Date: old\r\nPath: a!b\r\n !c\r\nX-Foo: 1\r\nMessage-ID: <a@b>\r\n\r\nhello\r\n.\r\n"
	want := "Message-ID: <a@b>\nDate: NOW\nPath: not-for-mail\n\nhello\n.\n"

	cfg.opt.CleanHeaders = false
	_, item := readAs(yencMode{}, 0, art)
	checkSent(t, "-cleanhdr=false", item.article, "X-Foo: 1\n"+want)

	cfg.opt.CleanHeaders, cleanHeader = true, []string{"X-", "Date:"}
	_, item = readAs(yencMode{}, 0, art)
	checkSent(t, "no Path: in the list", item.article, want)
}

// An article from the cache was sent with the Date of its download. Files of
// older versions may hold two Date or Path headers.
func TestUploadSetsDateOfCachedArticle(t *gotesting.T) {
	yencModesSetup(t)
	oldDate := "Mon, 01 Jan 2024 00:00:00 +0000"
	checkSent(t, "from the cache", []string{"date: " + oldDate, "Subject: s", " t", "PATH: a!b", " !c", "Message-ID: <a@b>", "Date: " + oldDate, "Path: not-for-mail", "", "Date: " + oldDate, "", ".x"},
		"Subject: s\n t\nMessage-ID: <a@b>\nDate: NOW\nPath: not-for-mail\n\nDate: "+oldDate+"\n\n..x\n.\n")
}
