package main

import (
	"bufio"
	"errors"
	"net"
	"net/textproto"
	gotesting "testing"
	"time"

	"github.com/go-while/go-loggedrwmutex"
)

// IsSegmentStupid counts providers, not list lengths: a provider in both
// missingOn and ignoreDlOn (bad CRC, 451) used to count twice, so a part that
// another provider still had was given up (found by TestE2EBadCopyFallsBack).
func TestIsSegmentStupid(t *gotesting.T) {
	s := &SESSION{providerList: []*Provider{{Name: "a"}, {Name: "b"}}}
	set := func(ids ...int) map[int]bool {
		m := map[int]bool{}
		for _, id := range ids {
			m[id] = true
		}
		return m
	}
	for _, c := range []struct {
		name                         string
		available, missing, ignoreDl map[int]bool
		dead                         bool
	}{
		{"bad crc on a, b has it", set(1), set(0), set(0), false},
		{"451 on a, b has it", set(1), set(0), set(0), false},
		{"bad crc on a and b", set(), set(0, 1), set(0, 1), true},
		{"missing everywhere", set(), set(0, 1), set(), true},
		{"a missing, b not checked yet", set(), set(0), set(), false},
		{"a missing, b ignored (check failed)", set(), set(0), set(1), true},
		{"available on both", set(0, 1), set(), set(), false},
		{"available on a but ignored, b missing", set(0), set(1), set(0), true},
	} {
		item := testItem(c.name)
		item.availableOn, item.missingOn, item.ignoreDlOn = c.available, c.missing, c.ignoreDl
		if got := s.IsSegmentStupid(item, true); got != c.dead {
			t.Errorf("%s: dead=%t, want %t", c.name, got, c.dead)
		}
	}
}

// testReupItem returns a session with one provider per group name, all taking POST
// and IHAVE, and a downloaded article that is missing on all of them.
func testReupItem(groups ...string) (*SESSION, *segmentChanItem) {
	testCfg()
	if GCounter == nil {
		GCounter = NewCounter(10)
	}
	s, item := &SESSION{}, testItem("<up@test>")
	item.article, item.memlocked = []string{"Subject: x", "", "body"}, 1
	item.availableOn, item.missingOn, item.uploadedTo = map[int]bool{}, map[int]bool{}, map[int]bool{}
	item.unwantedOn, item.retryOn, item.errorOn = map[int]bool{}, map[int]bool{}, map[int]bool{}
	for id, group := range groups {
		p := &Provider{Name: group, Group: group, id: id, mux: &loggedrwmutex.LoggedSyncRWMutex{Name: group}}
		p.capabilities.post, p.capabilities.ihave = true, true
		p.ConnPool = &ConnPool{provider: p, mux: &loggedrwmutex.LoggedSyncRWMutex{Name: "pool-" + group}}
		s.providerList = append(s.providerList, p)
		item.missingOn[id] = true
	}
	return s, item
}

// testReup uploads item to provider pid, whose server answers the command with first
// and, if final is set, the article with final.
func testReup(s *SESSION, pid int, item *segmentChanItem, first, final string) (connKept bool, err error) {
	cli, srv := net.Pipe()
	defer cli.Close()
	go func() {
		defer srv.Close()
		c := textproto.NewConn(srv)
		c.ReadLine()
		c.PrintfLine("%s", first)
		if final != "" {
			c.ReadDotLines()
			c.PrintfLine("%s", final)
		}
	}()
	sharedCC := make(chan *ConnItem, 1)
	sharedCC <- &ConnItem{c: s.providerList[pid].ConnPool, conn: cli, srvtp: textproto.NewConn(cli), writer: bufio.NewWriter(cli)}
	item.flaginUP = true
	_, err = s.GoReupsRoutine(1, s.providerList[pid], item, sharedCC)
	return <-sharedCC != nil, err
}

// 436 keeps the article for a retry, on every account of the group, and gives the
// group up after maxItemFails: a server may answer 436 for ever.
func TestReupIHAVE436(t *gotesting.T) {
	s, item := testReupItem("b", "b", "c")
	s.providerList[0].PreferIHAVE = true
	for n := 1; n <= maxItemFails; n++ {
		clear(item.retryOn) // pushUP does it when the wait is over
		if kept, err := testReup(s, 0, item, "335 Send it", "436 Try again later"); !kept || err != nil {
			t.Fatalf("try %d: conn kept=%t err=%v, want it kept without an error", n, kept, err)
		}
		if len(item.article) == 0 {
			t.Fatalf("try %d: the article is gone, no retry possible", n)
		}
		for pid := range 2 {
			if last := n == maxItemFails; item.retryOn[pid] == last || item.errorOn[pid] != last {
				t.Errorf("try %d: account %d: retryOn=%t errorOn=%t", n, pid, item.retryOn[pid], item.errorOn[pid])
			}
		}
	}
	if item.retryOn[2] || item.errorOn[2] {
		t.Error("the other group is marked too")
	}
}

// Failures elsewhere do not use up a provider's tries: b used to be given up at its
// first broken connection, or its first 436, after a had failed three times.
func TestUploadFailsPerProvider(t *gotesting.T) {
	s, item := testReupItem("a", "b", "c")
	for range maxItemFails {
		item.flaginUP = true
		item.FlagError(0)
	}
	item.flaginUP = true
	item.FlagError(1)
	s.providerList[2].PreferIHAVE = true
	if _, err := testReup(s, 2, item, "436 Try again later", ""); err != nil {
		t.Fatal(err)
	}
	if !item.errorOn[0] || item.errorOn[1] || !item.retryOn[1] || item.errorOn[2] || !item.retryOn[2] {
		t.Errorf("errorOn=%v retryOn=%v, want a given up, b and c retried", item.errorOn, item.retryOn)
	}
}

// Replies that do not judge the article: it is kept and retried on a new connection,
// not marked as unwanted.
func TestReupReplyNotAboutArticle(t *gotesting.T) {
	for _, c := range []struct {
		ihave        bool
		first, final string
	}{
		{false, "400 Idle timeout", ""},
		{false, "480 Authentication required", ""},
		{false, "502 Access denied", ""},
		{false, "340 Send it", "400 Shutting down"},
		{true, "400 Idle timeout", ""},
		{true, "480 Authentication required", ""},
		{true, "503 Try later", ""},
		{true, "335 Send it", "400 Shutting down"},
	} {
		s, item := testReupItem("b")
		s.providerList[0].PreferIHAVE = c.ihave
		kept, err := testReup(s, 0, item, c.first, c.final)
		if kept || err == nil {
			t.Errorf("ihave=%t %q %q: conn kept=%t err=%v, want it closed and an error", c.ihave, c.first, c.final, kept, err)
		}
		if item.unwantedOn[0] || !item.retryOn[0] || len(item.article) == 0 {
			t.Errorf("ihave=%t %q %q: unwanted=%t retry=%t article lines=%d, want a retry with the article",
				c.ihave, c.first, c.final, item.unwantedOn[0], item.retryOn[0], len(item.article))
		}
	}
}

// The conn a worker keeps for its routines may sit unused for minutes, and the server
// closes it: three uploads on such conns gave the article up.
func TestSharedConnGetReplacesIdleConn(t *gotesting.T) {
	c := testPool(t, serve(t, "200 ready\r\n"))
	c.openConns = 1
	cli, srv := net.Pipe()
	defer srv.Close()
	old := &ConnItem{c: c, conn: cli, srvtp: textproto.NewConn(cli)}
	c.ParkConn(1, old, "test")
	sharedCC, err := GetNewSharedConnChannel(1, c.provider)
	if err != nil || old.parktime.IsZero() {
		t.Fatalf("a worker's first conn: err=%v, returned at %v", err, old.parktime)
	}
	<-sharedCC
	for _, idle := range []time.Duration{0, DefaultConnExpire + time.Second} {
		SharedConnReturn(sharedCC, old, c.provider)
		old.parktime = old.parktime.Add(-idle)
		got, err := SharedConnGet(sharedCC, c.provider)
		if err != nil || (got == old) != (idle == 0) {
			t.Fatalf("idle for %v: same conn=%t err=%v", idle, got == old, err)
		}
		if open, _ := c.GetStats(); open != 1 || len(sharedCC) != 0 {
			t.Errorf("idle for %v: %d open conns, %d tokens left, want 1 and 0", idle, open, len(sharedCC))
		}
		if got != old {
			c.CloseConn(got, nil)
		}
	}
}

// A failed download keeps the source for a retry; maxItemFails failures give the whole
// group up. An account that is down uses up none of the group's tries.
func TestDownFailedCounts(t *gotesting.T) {
	s, item := testReupItem("a", "a", "d")
	item.missingOn, item.ignoreDlOn = map[int]bool{}, map[int]bool{}
	item.availableOn = map[int]bool{0: true, 1: true, 2: true}
	s.providerList[0].markDown(errors.New("test"))
	for range 2 * maxItemFails {
		s.flagDownFailed(item, s.providerList[0])
	}
	if item.availableOn[0] || !item.availableOn[1] || item.ignoreDlOn[1] || item.fails != 0 {
		t.Fatalf("a1 is down: availableOn=%v ignoreDlOn=%v fails=%d, want only a1 out", item.availableOn, item.ignoreDlOn, item.fails)
	}
	for n := 1; n <= maxItemFails; n++ {
		item.flaginDL = true
		s.flagDownFailed(item, s.providerList[1])
		if last := n == maxItemFails; item.flaginDL || item.availableOn[1] == last || item.ignoreDlOn[1] != last {
			t.Errorf("failure %d: flaginDL=%t availableOn=%v ignoreDlOn=%v", n, item.flaginDL, item.availableOn, item.ignoreDlOn)
		}
	}
	if !item.availableOn[2] || item.ignoreDlOn[2] {
		t.Error("the other group is marked too")
	}
}
