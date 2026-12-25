package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	gotesting "testing" // Workers.go declares a const named testing
	"time"

	"github.com/go-while/NZBreX/yenc"
	"github.com/go-while/go-loggedrwmutex"
	"github.com/go-while/nntp-testkit/fakeserver"
	"github.com/javi11/nzbparser"
)

// A queued yEnc part is counted before the writer can have it: YencWriter's
// Decr came first otherwise, found 0, and the late Incr left yencQueueCnt at 1
// (the session then waited 3 minutes with everything downloaded).
func TestWriteYencCountsBeforeSend(t *gotesting.T) {
	testCfg()
	const n = 5000
	name := "nzb"
	c := &Cache{yenc_writer_chan: make(chan *yenc_item, 1)}
	early := make(chan int)
	go func() {
		bad := 0
		for i := 0; i < n; i++ {
			for len(c.yenc_writer_chan) == 0 {
				runtime.Gosched()
			}
			<-c.yenc_writer_chan
			if GCounter.GetValue("yencQueueCnt") == 0 {
				bad++
			}
			GCounter.Decr("yencQueueCnt")
		}
		early <- bad
	}()
	for i := 0; i < n; i++ {
		item := &segmentChanItem{mux: &loggedrwmutex.LoggedSyncRWMutex{}, s: &SESSION{}, file: &nzbparser.NzbFile{}, nzbhashname: &name}
		for len(c.yenc_writer_chan) > 0 {
			runtime.Gosched() // a full chan makes WriteYenc sleep 1 s
		}
		c.WriteYenc(item, &yenc.Part{Body: []byte("x")})
	}
	if bad := <-early; bad > 0 {
		t.Errorf("%d of %d parts reached the writer before they were counted", bad, n)
	}
	if v := GCounter.GetValue("yencQueueCnt"); v != 0 {
		t.Errorf("yencQueueCnt=%d after all parts were written, want 0", v)
	}
}

// testCache is a cache without running writers, and an article for it that goes to the file art.
func testCache(t *gotesting.T) (c *Cache, item *segmentChanItem, art string) {
	t.Helper()
	testCfg()
	oldMem, oldCache, oldOpt := memlim, cacheON, *cfg.opt
	t.Cleanup(func() { memlim, cacheON, *cfg.opt = oldMem, oldCache, oldOpt })
	memlim, cacheON = NewMemLimiter(1), true
	c = NewCache(t.TempDir(), 2, true, 0, false, false)
	name := "nzb"
	item = testItem("a@test")
	item.s, item.file, item.nzbhashname = &SESSION{D: "1"}, &nzbparser.NzbFile{Filename: "x.bin"}, &name
	item.hashedId, item.article = "a", []string{"line 1", "line 2"}
	return c, item, filepath.Join(c.cachedir, name, "a.art")
}

// runCacheWriter writes what is queued in c.
func runCacheWriter(c *Cache) {
	c.cache_writer_chan <- nil
	c.GoCacheWriter(1)
	<-c.cache_writer_chan
}

func wantFile(t *gotesting.T, name, want string) {
	t.Helper()
	if got, err := os.ReadFile(name); err != nil || string(got) != want {
		t.Errorf("%s: %.60q (err %v), want %q", filepath.Base(name), got, err, want)
	}
	if FileExists(name + ".tmp") {
		t.Errorf("%s.tmp is left", filepath.Base(name))
	}
}

// Articles and yEnc parts get their final name. On Windows the rename failed,
// because the .tmp file was still open.
func TestCacheWriterFiles(t *gotesting.T) {
	c, item, art := testCache(t)
	_, _, yencdir, part, _ := c.GetYenc(item)
	if !Mkdir(yencdir) {
		t.Fatal("no yenc dir")
	}
	c.Add2Cache(item)
	runCacheWriter(c)
	wantFile(t, art, "line 1\nline 2\n")
	GCounter.Incr("yencQueueCnt") // as WriteYenc does
	c.YencWriter(&yenc_item{item: item, yPart: &yenc.Part{Body: []byte("data")}})
	wantFile(t, part, "data")
	if !item.flagCache || !item.flagisYenc {
		t.Errorf("flagCache=%t flagisYenc=%t, want both", item.flagCache, item.flagisYenc)
	}
}

// A .tmp file left by an earlier run is replaced as a whole: the end of a longer
// one stayed behind the article.
func TestCacheWriterOldTmp(t *gotesting.T) {
	c, item, art := testCache(t)
	_, _, _, part, partTmp := c.GetYenc(item)
	for _, name := range []string{art + ".tmp", partTmp} {
		if !Mkdir(filepath.Dir(name)) {
			t.Fatal("no cache dir")
		}
		if err := os.WriteFile(name, []byte(strings.Repeat("old\n", 100)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	c.Add2Cache(item)
	runCacheWriter(c)
	wantFile(t, art, "line 1\nline 2\n")
	GCounter.Incr("yencQueueCnt")
	c.YencWriter(&yenc_item{item: item, yPart: &yenc.Part{Body: []byte("data")}})
	wantFile(t, part, "data")
}

// An upload that ends before the cache write empties item.article: the article was
// not cached, or as an empty file, which every later run kept.
func TestCacheWriterAfterUpload(t *gotesting.T) {
	for _, emptyFile := range []bool{false, true} {
		c, item, art := testCache(t)
		if emptyFile {
			if !Mkdir(filepath.Dir(art)) || os.WriteFile(art, nil, 0o644) != nil {
				t.Fatal("cannot write the empty file")
			}
			item.checkChan = make(chan bool, 1)
			if c.CheckCache(item) { // -dlall and -dlmissing would not download it
				t.Error("the empty file counts as cached")
			}
		}
		c.Add2Cache(item)
		if !emptyFile {
			item.article = []string{} // what GoReupsRoutine does
		}
		runCacheWriter(c)
		wantFile(t, art, "line 1\nline 2\n")
	}
}

// A cached article that no provider will take leaves the memory, with -yencout
// too, and also if the divider returned its slot before it was written.
func TestCacheWriterFreesArticle(t *gotesting.T) {
	for _, slotFirst := range []bool{false, true} {
		_, item, _ := testCache(t)
		cfg.opt.YencWrite = true
		memlim.MemLockWait(item, "test", nil)
		if slotFirst {
			retireItem("test", item) // the divider
		}
		item.retireWhenCached = true // retireAfterDownload
		item.flagCache = true        // CacheWriter
		afterCacheWrite(item)
		if used, _ := memlim.Usage(); used != 0 || len(item.article) > 0 {
			t.Errorf("slotFirst=%t: %d slots used, %d lines in memory, want 0", slotFirst, used, len(item.article))
		}
	}
}

// The session goes on until the queued articles are in the cache: with -nzb the
// process ends after it.
func TestCacheWriterEndsSession(t *gotesting.T) {
	c, item, art := testCache(t)
	cfg.opt.DlAll = true
	item.checkedOn, item.flagisDL, item.availableOn = 1, true, map[int]bool{0: true}
	s := &SESSION{
		mux:           &loggedrwmutex.LoggedSyncRWMutex{Name: "TEST-SESSION"},
		divWake:       make(chan struct{}, 1),
		bootedWorkers: 1,
		providerList:  []*Provider{{Name: "a", Group: "a"}},
		segmentList:   []*segmentChanItem{item},
	}
	item.s = s
	c.Add2Cache(item)
	var start, done sync.WaitGroup
	done.Add(1)
	quit := make(chan struct{})
	go func() { s.GoWorkDivider(&start, &done); close(quit) }()
	select {
	case <-quit:
		t.Error("the session ended before the article was written")
	case <-time.After(6 * time.Second):
	}
	runCacheWriter(c)
	<-quit
	wantFile(t, art, "line 1\nline 2\n")
	if s.unfinished != "" {
		t.Errorf("unfinished=%q, want none", s.unfinished)
	}
}

// An article that cannot be stored leaves the memory as well, whether the cache
// write or the download routine is done first.
func TestCacheWriterFailedWrite(t *gotesting.T) {
	for _, writeFirst := range []bool{false, true} {
		c, item, art := testCache(t)
		if err := os.WriteFile(filepath.Dir(art), nil, 0o644); err != nil { // no directory for it
			t.Fatal(err)
		}
		item.missingOn = map[int]bool{}
		memlim.MemLockWait(item, "test", nil)
		c.Add2Cache(item)
		if writeFirst {
			runCacheWriter(c)
		}
		item.s.retireAfterDownload(item)
		if !writeFirst {
			runCacheWriter(c)
		}
		if used, _ := memlim.Usage(); used != 0 || len(item.article) > 0 {
			t.Errorf("writeFirst=%t: %d slots used, %d lines in memory, want 0", writeFirst, used, len(item.article))
		}
	}
}

// A -dlall run that cannot write to the cache fails. It was reported as done.
func TestE2ECacheWriteFails(t *gotesting.T) {
	srv := fakeserver.New(t, fakeserver.Options{Store: e2eStore(e2eFiles(), nil), StoreOpts: fakeserver.StoreOptions{ReaderOnly: true}})
	dir := t.TempDir()
	e2eWriteNZB(t, filepath.Join(dir, "job.nzb"), e2eFiles())
	if err := os.Mkdir(filepath.Join(dir, "cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	testCache(t) // SHA256str returns "" without a cache
	// a file where the directory of this NZB has to be
	if err := os.WriteFile(filepath.Join(dir, "cache", SHA256str("job.nzb")), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := e2eCmd(t, dir, []e2eProvider{e2eProv("a", srv, false)}, "-nzb", "job.nzb", "-cd", "cache", "-dlall")
	out, _ := cmd.CombinedOutput()
	if code := cmd.ProcessState.ExitCode(); code != 1 || !strings.Contains(string(out), "gave up (notCached)") {
		t.Errorf("exit code %d, want 1 and the reason\n%s", code, e2eTail(out))
	}
}
