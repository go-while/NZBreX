package main

import (
	"bufio"
	"fmt"
	"log"
	"net"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-while/NZBreX/yenc" // fork of chrisfarms with little mods
)

// cacheWrite is an article on its way to the cache writer. It has its own reference
// to the lines: a finished upload drops the item's, possibly before the write.
type cacheWrite struct {
	item    *segmentChanItem
	article []string
}

type Cache struct {
	//mux               sync.RWMutex // wrote a mutex-less cache without race conditions!
	cachedir          string
	checkOnly         bool
	crw               int
	cache_reader_chan chan *segmentChanItem
	cache_writer_chan chan *cacheWrite
	yenc_writer_chan  chan *yenc_item
	cache_check_chan  chan *segmentChanItem
	maxartsize        int
	yenc_write        bool
	debug             bool
}

func NewCache(cachedir string, crw int, checkOnly bool, maxartsize int, yenc_write bool, debug bool) (c *Cache) {
	if cachedir == "" {
		dlog(always, "ERROR NewCache: cachedir is empty!")
		return nil
	}
	c = &Cache{
		crw:        crw,
		cachedir:   cachedir,
		checkOnly:  checkOnly,
		maxartsize: maxartsize,
		yenc_write: yenc_write,
		debug:      debug,
	}
	if !Mkdir(c.cachedir) {
		dlog(always, "ERROR creating Cachedir: '%s/'", c.cachedir)
		return nil
	}
	c.cache_check_chan = make(chan *segmentChanItem, c.crw)
	c.cache_reader_chan = make(chan *segmentChanItem, c.crw)
	c.cache_writer_chan = make(chan *cacheWrite, c.crw)
	c.yenc_writer_chan = make(chan *yenc_item, c.crw)

	for i := 1; i <= c.crw; i++ {
		go c.GoCacheReader(i)
		go c.GoCacheChecker(i)
		if !c.checkOnly {
			go c.GoCacheWriter(i)
			if yenc_write {
				go c.GoYencWriter(i)
			}
		}
	}
	return
} // end func NewCache

func (c *Cache) Add2Cache(item *segmentChanItem) {
	if !cacheON {
		return
	}
	item.mux.RLock()
	w := &cacheWrite{item: item, article: item.article}
	item.mux.RUnlock()
	GCounter.Incr("cacheQueueCnt") // before the send, see WriteYenc: the divider waits until all are written
	c.cache_writer_chan <- w
} // end func c.Add2Cache

func (c *Cache) MkSubDir(nzbhashname string) (exists bool) {
	subdir := filepath.Join(c.cachedir, nzbhashname)
	if DirExists(subdir) {
		dlog(c.debug, "Cache SubDir exists: '%s'", subdir)
		return true
	}
	if !Mkdir(subdir) {
		dlog(always, "ERROR cache.MkSubDir: '%s/%s'", c.cachedir, nzbhashname)
		return false
	}
	dlog(c.debug, "Cache SubDir created: '%s'", subdir)
	return true
} // func c.MkSubDir

func (c *Cache) CheckCache(item *segmentChanItem) (exists bool) {
	c.cache_check_chan <- item // request
	exists = <-item.checkChan  // infinite wait for request
	return
} // end func c.CheckCache

func (c *Cache) ReadCache(item *segmentChanItem) (n int) {
	item.mux.RLock()
	if len(item.article) > 0 {
		item.mux.RUnlock()
		return item.size
	}
	item.mux.RUnlock()

	c.cache_reader_chan <- item // request
	// FIXME TODO ReadCache add select with timeout
	n = <-item.readChan // infinite wait for notify that file has been read from cache

	if n > 0 {
		item.mux.Lock()
		item.flagCache = true
		if item.size == 0 {
			item.size = n
		}
		item.flaginDL = false
		item.flaginDLMEM = false
		item.mux.Unlock()
	}
	return
} // end func c.ReadCache

// cachedArticle reports whether the .art file is there and not empty: older versions could leave an empty one.
func cachedArticle(filename string) bool {
	info, err := os.Stat(filename)
	return err == nil && info.Size() > 0
}

func (c *Cache) GoCacheChecker(cid int) {
	for {
		item := <-c.cache_check_chan
		if item == nil {
			c.cache_check_chan <- nil
			return
		}
		filename := filepath.Join(c.cachedir, *item.nzbhashname, item.hashedId+".art")
		exists := cachedArticle(filename)
		dlog(c.debug, "GoCacheChecker exists=%t seg.Id='%s' hashedId='%s'", exists, item.segment.ID, item.hashedId)
		if exists {
			decoded := cfg.opt.YencWrite && c.hasYenc(item)
			item.mux.Lock()
			item.flagCache = true
			if decoded {
				item.flagisYenc = true
			}
			item.mux.Unlock()
		}
		item.checkChan <- exists // notify
	}
} // end func c.GoCacheChecker

// hasYenc reports whether an earlier run wrote the yEnc part of the item, or merged its file.
func (c *Cache) hasYenc(item *segmentChanItem) bool {
	_, _, _, part, _ := c.GetYenc(item)
	return FileExists(part) || cfg.opt.YencMerge && FileExists(strings.TrimSuffix(part, filepath.Ext(part)))
}

func (c *Cache) GoCacheReader(cid int) {
	//var read_bytes uint64
	for {
		item := <-c.cache_reader_chan
		if item == nil {
			c.cache_reader_chan <- nil
			return
		}
		size := c.CacheReader(item)
		dlog(c.debug, "GoCacheReader size=%d id='%s'", size, item.hashedId)
		//read_bytes += uint64(size)
		item.readChan <- size // notify
	}
} // end func c.GoCacheReader

func (c *Cache) GoCacheWriter(cid int) {
	var wrote_bytes uint64
	for {
		w := <-c.cache_writer_chan
		if w == nil {
			c.cache_writer_chan <- nil
			return
		}
		n := c.CacheWriter(w.item, w.article)
		wrote_bytes += uint64(n)
		afterCacheWrite(w.item) // gives the mem slot back if the worker left that to us
		GCounter.Decr("cacheQueueCnt")
		w.item.s.wakeDivider()
	}
} // end func c.GoCacheWriter

func (c *Cache) GoYencWriter(cid int) {
	var wrote_bytes uint64
	dlog(always, "GoYencWriter %d started", cid)
	for {
		dlog(cfg.opt.DebugCache, "GoYencWriter %d waiting for item...", cid)
		yitem := <-c.yenc_writer_chan
		if yitem == nil {
			dlog(always, "YencWriter %d received nil item. closing. wrote total %d bytes", cid, wrote_bytes)
			c.yenc_writer_chan <- nil
			return
		}
		dlog(c.debug, "GoYencWriter %d processing seg.Id='%s'", cid, yitem.item.segment.ID)
		n := c.YencWriter(yitem)
		wrote_bytes += uint64(n)
		dlog(c.debug, "GoYencWriter %d finished seg.Id='%s' wrote=%d bytes", cid, yitem.item.segment.ID, n)
	}
} // end func c.GoCacheWriter

func (c *Cache) CacheReader(item *segmentChanItem) (read_bytes int) {
	item.mux.Lock()
	if item.hashedId == "" {
		item.hashedId = SHA256str("<" + item.segment.ID + ">")
	}
	item.mux.Unlock()
	filename := filepath.Join(c.cachedir, *item.nzbhashname, item.hashedId+".art")
	var article []string
	if fileobj, err := os.ReadFile(filename); err != nil {
		// read from diskcache failed
		dlog(c.debug, "CacheReader 404 os.ReadFile err='%v'", err)
	} else {
		// TODO: store as wireformat \r\n needs changes as sendDotLines won't work
		// parses the byte object from file to []string
		article = strings.Split(strings.TrimSuffix(string(fileobj), LF), LF)
		if c.checkArticle(item, article) {
			read_bytes = len(fileobj)
		} else {
			article = nil
			err := os.Remove(filename)
			dlog(always, "WARN CacheReader: removed the damaged article seg.Id='%s' f='%s' err='%v'", item.segment.ID, filename, err)
		}
	} // end os.ReadFile
	item.mux.Lock()
	item.article = article // checkArticle left its own copy there
	item.flagCache = read_bytes > 0
	if item.flagCache {
		item.flaginDL = false
	}
	item.mux.Unlock()
	return
} // end func c.CacheReader

// cachePool stands for the connection when readDotLines reads an article from the cache.
var cachePool = &ConnPool{provider: &Provider{Name: "cache"}}

// checkArticle passes a cached article through readDotLines: the checks of a downloaded
// one, and with -yencout its part is written. The caller keeps flaginDL set meanwhile.
func (c *Cache) checkArticle(item *segmentChanItem, article []string) bool {
	var wire strings.Builder
	for _, line := range article {
		if strings.HasPrefix(line, DOT) {
			wire.WriteString(DOT)
		}
		wire.WriteString(line + CRLF)
	}
	wire.WriteString(DOT + CRLF)
	srvtp := &textproto.Conn{Reader: textproto.Reader{R: bufio.NewReader(strings.NewReader(wire.String()))}}
	code, _, _, err := readDotLines(&ConnItem{c: cachePool, conn: struct{ net.Conn }{}, srvtp: srvtp}, item, cmdARTICLE)
	return err == nil && code != 99932
} // end func c.checkArticle

func (c *Cache) CacheWriter(item *segmentChanItem, article []string) (wrote_bytes int) {
	start := time.Now()
	item.mux.Lock()
	if len(article) == 0 {
		dlog(always, "ERROR CacheWriter: item.article is empty seg.Id='%s'", item.segment.ID)
		item.mux.Unlock()
		return 0
	}

	if item.hashedId == "" {
		item.hashedId = SHA256str("<" + item.segment.ID + ">")
	}
	item.mux.Unlock()

	cachedir := filepath.Join(c.cachedir, *item.nzbhashname)
	filename := filepath.Join(cachedir, item.hashedId+".art")
	if !DirExists(cachedir) && !Mkdir(cachedir) {
		dlog(always, "ERROR CacheWriter Mkdir failed dir='%s'", cachedir)
		return 0
	} else if cachedArticle(filename) {
		item.mux.Lock()
		item.flagCache = true
		item.mux.Unlock()
		return 0
	}

	filename_tmp := filename + ".tmp"
	file, err := os.OpenFile(filename_tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		dlog(always, "ERROR CacheWriter OpenFile err='%v'", err)
		return 0
	}
	defer func() {
		if wrote_bytes == 0 { // error return
			file.Close()
			os.Remove(filename_tmp)
		}
	}()

	datawriter := bufio.NewWriterSize(file, DefaultCacheWriteBuffer)
	for _, line := range article {
		if n, err := datawriter.WriteString(line + LF); err != nil {
			dlog(always, "ERROR GoCacheWriter datawriter.Write err='%v'", err)
			return 0
		} else {
			wrote_bytes += n
		}
	}

	if err := datawriter.Flush(); err != nil {
		dlog(always, "ERROR CacheWriter datawriter.Flush err='%v'", err)
		return 0
	}

	// before the rename: Windows does not rename an open file
	if err := file.Close(); err != nil {
		dlog(always, "ERROR CacheWriter file.Close err='%v'", err)
		return 0
	}

	// it exists: the NZB lists the article twice, and another writer was faster
	if err := os.Rename(filename_tmp, filename); err != nil && !FileExists(filename) {
		dlog(always, "ERROR GoCacheWriter move .tmp failed err='%v'", err)
		return 0
	}

	item.mux.Lock()
	item.flagCache = true
	item.flaginDL = false
	if GCounter.GetValue("postProviders") == 0 || cfg.opt.UploadLater {
		item.article = []string{} // free memory
	}
	item.mux.Unlock()

	if c.debug {
		writeSpeedinMegaBytes := -0.1
		if wrote_bytes > 0 {
			writeSpeedinMegaBytes = float64(wrote_bytes) / 1024.0 / 1024.0 / float64(time.Since(start).Milliseconds()) * 1000
		}
		dlog(always, "CacheWrote seg.Id='%s' h_Id='%s' => f='%s' (b=%d) took=(%d ms) speed=(%.2f MByte/s)", item.segment.ID, item.hashedId, filename, wrote_bytes, time.Since(start).Milliseconds(), writeSpeedinMegaBytes)
	}
	return
} // end func c.CacheWriter

func (c *Cache) GetYenc(item *segmentChanItem) (filename string, filename_tmp string, yencdir string, fp string, fp_tmp string) {
	//filename = fmt.Sprintf("%s.part.%d.yenc", filepath.Base(item.file.Filename), item.segment.Number)
	filename = fmt.Sprintf("%s.%0"+item.s.D+"d", yencBaseName(item.file), item.segment.Number)
	// a part posted twice may be written by two writers at once: each needs its own .tmp
	filename_tmp = fmt.Sprintf("%s.%.8s.tmp", filename, item.hashedId)
	yencdir = filepath.Join(c.cachedir, item.s.yencHashedname, "yenc")
	fp = filepath.Join(yencdir, filename)
	fp_tmp = filepath.Join(yencdir, filename_tmp)
	return
} // end func GetYenc

func (c *Cache) WriteYenc(item *segmentChanItem, yPart *yenc.Part) {
	// proxy items have no session, file or nzb name: GetYenc and the writer
	// would dereference nil (in another goroutine, so nothing could recover it).
	if proxy || item == nil || item.mux == nil || item.s == nil || item.file == nil || item.nzbhashname == nil {
		return
	}
	if c.yenc_writer_chan == nil {
		dlog(always, "ERROR cache.WriteYenc yenc_writer_chan is nil")
		return
	}
	if len(yPart.Body) == 0 {
		dlog(always, "ERROR WriteYenc: empty Body seg.Id='%s'", item.segment.ID)
		return
	}

	// Set flag BEFORE incrementing counter to avoid race
	item.mux.Lock()
	item.flaginYenc = true
	item.mux.Unlock()

	// Before the send: YencWriter may Decr as soon as it has the item. Counted
	// after it, a fast writer hit 0, the late Incr left the count at 1 and the
	// divider waited for it until noProgressTimeout.
	GCounter.Incr("yencQueueCnt")
	GCounter.Incr("TOTAL_yencQueueCnt")
wait:
	for {
		select {
		case c.yenc_writer_chan <- &yenc_item{item: item, yPart: yPart}: // enqueue
			break wait
		default:
			// chan full
			log.Printf("WriteYenc waiting to enqueue seg.Id='%s' yenc_queue_cnt=%d channel=%d/%d", item.segment.ID, GCounter.GetValue("yencQueueCnt"), len(c.yenc_writer_chan), cap(c.yenc_writer_chan))
			time.Sleep(time.Second)
		}
	}
} // emd func WriteYenc

func (c *Cache) YencWriter(yitem *yenc_item) (wrote_bytes int) {
	defer GCounter.Decr("yencQueueCnt")
	dlog(always, "YencWriter processing seg.Id='%s'", yitem.item.segment.ID)
	yitem.item.mux.Lock()
	if yitem.item.hashedId == "" {
		yitem.item.hashedId = SHA256str("<" + yitem.item.segment.ID + ">")
	}
	yitem.item.mux.Unlock()

	_, _, yencdir, fp, fp_tmp := c.GetYenc(yitem.item)

	if FileExists(fp) {
		dlog(c.debug, "YencWriter file already exists, skipping: '%s'", fp)
		yitem.item.mux.Lock()
		yitem.item.flaginYenc = false
		yitem.item.flagisYenc = true // File exists, so yenc IS done
		yitem.item.mux.Unlock()
		return 0
	}

	if !Mkdir(yencdir) {
		dlog(always, "ERROR YencWriter Mkdir failed dir='%s'", yencdir)
		c.resetYencFlagsOnErr(yitem.item)
		return 0
	}

	dlog(always, "DEBUG: Writing yenc part: '%s'", fp_tmp)
	file, err := os.OpenFile(fp_tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		dlog(always, "ERROR YencWriter OpenFile failed fp_tmp='%s' err='%v'", fp_tmp, err)
		c.resetYencFlagsOnErr(yitem.item)
		return 0
	}
	defer file.Close() // for the error returns

	datawriter := bufio.NewWriterSize(file, DefaultYencWriteBuffer)
	if n, err := datawriter.Write(yitem.yPart.Body); err != nil {
		dlog(always, "ERROR YencWriter datawriter.Write err='%v'", err)
		c.resetYencFlagsOnErr(yitem.item)
		return 0
	} else {
		wrote_bytes += n
	}

	if err := datawriter.Flush(); err != nil {
		dlog(always, "ERROR YencWriter datawriter.Flush err='%v'", err)
		c.resetYencFlagsOnErr(yitem.item)
		return 0
	}

	// before the rename: Windows does not rename an open file
	if err := file.Close(); err != nil {
		dlog(always, "ERROR YencWriter file.Close err='%v'", err)
		c.resetYencFlagsOnErr(yitem.item)
		return 0
	}

	if err := os.Rename(fp_tmp, fp); err != nil {
		dlog(always, "ERROR YencWriter move .tmp failed err='%v'", err)
		c.resetYencFlagsOnErr(yitem.item)
		return 0
	}

	yitem.item.mux.Lock()
	yitem.item.flaginYenc = false
	yitem.item.flagisYenc = true
	yitem.item.mux.Unlock()
	yitem.yPart.Body = nil
	yitem.yPart = nil
	return
} // end func c.YencWriter

func (c *Cache) resetYencFlagsOnErr(item *segmentChanItem) {
	//doMemReturn := true
	item.mux.Lock()
	item.flaginYenc = false
	item.flagisYenc = false
	/* // watch out for broken wings #99ffff!
	if item.flaginUP {
		doMemReturn = false
	}
	*/
	item.mux.Unlock()
	/*
		if doMemReturn {
			memlim.MemReturn("resetYencFlagsOnErr", item)
		}
	*/
} // end func resetYencFlagsOnErr
