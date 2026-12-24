package main

import (
	"runtime"
	gotesting "testing" // Workers.go declares a const named testing

	"github.com/go-while/NZBreX/yenc"
	"github.com/go-while/go-loggedrwmutex"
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
