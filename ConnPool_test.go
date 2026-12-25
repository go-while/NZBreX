package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"os"
	"strings"
	"sync/atomic"
	gotesting "testing" // Workers.go declares a const named testing
	"time"

	"github.com/go-while/go-loggedrwmutex"
)

// Plan 3.4: CloseConn dereferenced a nil item, and a second close of the same
// item (readDotLines closes on read errors, the caller closes again) decremented
// openConns twice. Negative drift made KillConnPool stop waiting early and let
// GetConn dial past MaxConns. Each call must still pass the shared-conn token on.
func TestCloseConnNilSafeAndDecrementsOnce(t *gotesting.T) {
	testCfg()
	if GCounter == nil {
		GCounter = NewCounter(10)
	}
	prov := &Provider{Name: "p", MaxConns: 2, OpenConns: 1, mux: &loggedrwmutex.LoggedSyncRWMutex{Name: "p"}}
	c := &ConnPool{provider: prov, openConns: 1, pool: make(chan *ConnItem, 2),
		mux: &loggedrwmutex.LoggedSyncRWMutex{Name: "pool-p"}}
	a, b := net.Pipe()
	defer b.Close()
	item := &ConnItem{c: c, conn: a}
	sharedCC := make(chan *ConnItem, 1)

	token := func(what string) {
		t.Helper()
		select {
		case got := <-sharedCC:
			if got != nil {
				t.Fatalf("%s: want a nil token, got %#v", what, got)
			}
		case <-time.After(time.Second):
			t.Fatalf("%s: no token sent to sharedCC", what)
		}
	}

	c.CloseConn(item, sharedCC)
	token("first close")
	c.CloseConn(item, sharedCC) // same item again
	token("second close")
	c.CloseConn(nil, sharedCC) // nil item
	token("nil item")
	c.CloseConn(nil, nil) // no panic, nothing to send

	if open, _ := c.GetStats(); open != 0 {
		t.Fatalf("openConns: want 0 after closing one conn, got %d", open)
	}
	time.Sleep(50 * time.Millisecond) // DecrementOpenConns runs in a goroutine
	prov.mux.RLock()
	defer prov.mux.RUnlock()
	if prov.OpenConns != 0 {
		t.Fatalf("provider.OpenConns: want 0, got %d", prov.OpenConns)
	}
}

func testPool(t *gotesting.T, addr string) *ConnPool {
	t.Helper()
	testCfg()
	if GCounter == nil {
		GCounter = NewCounter(10)
	}
	prov := &Provider{Name: "p", TCPMode: "tcp", MaxConns: 1, mux: &loggedrwmutex.LoggedSyncRWMutex{Name: "p"}}
	c := &ConnPool{provider: prov, rserver: addr, pool: make(chan *ConnItem, 1),
		mux: &loggedrwmutex.LoggedSyncRWMutex{Name: "pool-p"}}
	prov.ConnPool = c
	return c
}

// serve accepts one conn, writes greeting (if any), then keeps it open and silent.
func serve(t *gotesting.T, greeting string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		t.Cleanup(func() { conn.Close() })
		if greeting != "" {
			io.WriteString(conn, greeting)
		}
		io.Copy(io.Discard, conn)
	}()
	return ln.Addr().String()
}

func shortHandshake(t *gotesting.T) {
	old := connHandshakeTimeout
	connHandshakeTimeout = 300 * time.Millisecond
	t.Cleanup(func() { connHandshakeTimeout = old })
}

// Plan 3.14: the greeting was read with no deadline (UseNoDeadline), so a server
// that accepts and stays silent blocked connect, and GetConn, forever. It now
// times out and counts as a failed dial, so GetConn can mark the provider down.
func TestConnectSilentServerTimesOut(t *gotesting.T) {
	shortHandshake(t)
	c := testPool(t, serve(t, ""))
	type res struct {
		item *ConnItem
		err  error
	}
	done := make(chan res, 1)
	go func() { it, err := c.connect(); done <- res{it, err} }()
	select {
	case r := <-done:
		if r.item != nil || !errors.Is(r.err, errDial) {
			t.Fatalf("want no conn and an errDial error, got item=%v err=%v", r.item, r.err)
		}
	case <-time.After(5 * time.Second): // connect sleeps up to 1s before dialing
		t.Fatal("connect blocked on a silent server")
	}
}

// Plan 3.14: the greeting was read with ReadCodeLine(200), so "201 no posting"
// came back as an error and the conn was never used (and leaked).
func TestConnectAccepts201Greeting(t *gotesting.T) {
	shortHandshake(t)
	c := testPool(t, serve(t, "201 no posting\r\n"))
	it, err := c.connect()
	if err != nil || it == nil {
		t.Fatalf("201 greeting: want a conn and no error, got item=%v err=%v", it, err)
	}
	it.conn.Close()
}

// Plan 3.14: checkCapabilities held provider.mux across two reads with no
// deadline. A server that never answers CAPABILITIES held the lock forever.
func TestCheckCapabilitiesTimesOutWithoutHoldingLock(t *gotesting.T) {
	shortHandshake(t)
	connHandshakeTimeout = 3 * time.Second // well above the lock check's 1 s: it ends the exchange, and with it a held lock
	c := testPool(t, "")
	c.openConns = 1
	a, b := net.Pipe()
	defer b.Close()
	go io.Copy(io.Discard, b) // reads the command, never answers
	item := &ConnItem{c: c, conn: a, srvtp: textproto.NewConn(a)}

	done := make(chan error, 1)
	go func() { done <- checkCapabilities(c.provider, item) }()

	time.Sleep(100 * time.Millisecond)
	locked := make(chan struct{})
	go func() { c.provider.mux.Lock(); c.provider.mux.Unlock(); close(locked) }()
	select {
	case <-locked:
	case <-time.After(time.Second):
		t.Fatal("provider.mux is held while waiting for the server")
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("want an error from a server that never answers")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("checkCapabilities blocked on a silent server")
	}
}

// serveScript accepts one conn, greets, then answers each command line with reply(line, conn).
func serveScript(t *gotesting.T, reply func(line string, w net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		t.Cleanup(func() { conn.Close() })
		io.WriteString(conn, "200 ready\r\n")
		br := bufio.NewReader(conn)
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			reply(strings.TrimRight(line, "\r\n"), conn)
		}
	}()
	return ln.Addr().String()
}

func shortIdle(t *gotesting.T, d time.Duration) {
	old := connIdleTimeout
	connIdleTimeout = d
	t.Cleanup(func() { connIdleTimeout = old })
}

// A server that stops answering mid-session no longer blocks the caller forever.
func TestIdleTimeoutEndsSilentCommand(t *gotesting.T) {
	shortIdle(t, 300*time.Millisecond)
	addr := serveScript(t, func(string, net.Conn) {}) // never answers
	c := testPool(t, addr)
	ci, err := c.connect()
	if err != nil {
		t.Fatal(err)
	}
	defer ci.conn.Close()
	start := time.Now()
	id, err := ci.srvtp.Cmd("STAT <a@b>")
	if err == nil {
		ci.srvtp.StartResponse(id)
		_, _, err = ci.srvtp.ReadCodeLine(223)
		ci.srvtp.EndResponse(id)
	}
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("STAT to a silent server: err=%v, want a deadline error", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %v, want about the idle timeout", d)
	}
}

// The timeout is per read: a slow but steady article is not cut off.
// The idle timeout is 10x the gap between lines: with 300 ms it failed on a
// busy single-CPU VM (load 45) whenever one 100 ms sleep overran by 200 ms.
func TestIdleTimeoutKeepsSlowTransfer(t *gotesting.T) {
	shortIdle(t, time.Second)
	addr := serveScript(t, func(_ string, w net.Conn) {
		io.WriteString(w, "222 0 <a@b> body\r\n")
		for i := 0; i < 30; i++ { // 3 s in total, 3x the idle timeout
			time.Sleep(100 * time.Millisecond)
			fmt.Fprintf(w, "line %d\r\n", i)
		}
		io.WriteString(w, ".\r\n")
	})
	c := testPool(t, addr)
	ci, err := c.connect()
	if err != nil {
		t.Fatal(err)
	}
	defer ci.conn.Close()
	id, err := ci.srvtp.Cmd("BODY <a@b>")
	if err != nil {
		t.Fatal(err)
	}
	ci.srvtp.StartResponse(id)
	defer ci.srvtp.EndResponse(id)
	if _, _, err := ci.srvtp.ReadCodeLine(222); err != nil {
		t.Fatal(err)
	}
	lines, err := ci.srvtp.ReadDotLines()
	if err != nil || len(lines) != 30 {
		t.Fatalf("slow body: %d lines, err=%v; want 30 lines", len(lines), err)
	}
}

// connect sets up at most cap(dialSem) connections to a provider at once: the
// others wait for a handshake to finish (they used to start one by one, after a
// random pause of up to 50 ms x MaxConns each).
func TestConnectLimitsParallelDials(t *gotesting.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var cur, peak atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { conn.Close() })
			go func() {
				n := cur.Add(1)
				for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
				}
				time.Sleep(100 * time.Millisecond) // a slow handshake
				cur.Add(-1)                        // before the greeting: the client frees its slot only after reading it
				io.WriteString(conn, "200 test\r\n")
				io.Copy(io.Discard, conn)
			}()
		}
	}()
	c := testPool(t, ln.Addr().String())
	c.dialSem = make(chan struct{}, 2)

	start := time.Now()
	errs := make(chan error, 6)
	for range 6 {
		go func() {
			ci, err := c.connect()
			if err == nil {
				ci.conn.Close()
			}
			errs <- err
		}()
	}
	for range 6 {
		if err := <-errs; err != nil {
			t.Fatalf("connect: %v", err)
		}
	}
	if p := peak.Load(); p > 2 {
		t.Errorf("%d connections in setup at once, limit 2", p)
	}
	if took := time.Since(start); took < 250*time.Millisecond {
		t.Errorf("6 connects with 2 at a time took %v, want 3 rounds of ~100 ms", took)
	}
}

// closedAddr returns an address that refuses connections.
func closedAddr(t *gotesting.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// pipeItem returns an established conn of c; the caller counts it in openConns.
func pipeItem(t *gotesting.T, c *ConnPool) *ConnItem {
	a, b := net.Pipe()
	t.Cleanup(func() { a.Close(); b.Close() })
	return &ConnItem{c: c, conn: a, srvtp: textproto.NewConn(a)}
}

// An idle conn past DefaultConnExpire is closed and dialled anew. When that dial
// failed, its error came back together with the next good conn from the pool:
// callers dropped the conn and its slot was lost.
func TestGetConnFailedRedialKeepsNextConn(t *gotesting.T) {
	c := testPool(t, closedAddr(t))
	c.provider.MaxConns, c.openConns, c.pool = 2, 2, make(chan *ConnItem, 2)
	old, fresh := pipeItem(t, c), pipeItem(t, c)
	old.parktime = time.Now().Add(-DefaultConnExpire - 5*time.Second)
	fresh.parktime = time.Now()
	c.pool <- old
	c.pool <- fresh
	if got, err := c.GetConn(); err != nil || got != fresh {
		t.Fatalf("want the second conn and no error, got same=%v err=%v", got == fresh, err)
	}
	if open, _ := c.GetStats(); open != 1 {
		t.Errorf("openConns: want 1, got %d", open)
	}
}

// A caller waiting on a full pool only looked at parked conns: a slot freed by a
// closed conn never woke it.
func TestGetConnWaiterTakesFreedSlot(t *gotesting.T) {
	c := testPool(t, serve(t, "200 ready\r\n"))
	c.openConns = 1 // the only slot
	held := pipeItem(t, c)
	done := make(chan error, 1)
	go func() {
		ci, err := c.GetConn()
		if err == nil {
			ci.conn.Close()
		}
		done <- err
	}()
	time.Sleep(100 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("GetConn did not wait on a full pool: err=%v", err)
	default:
	}
	c.CloseConn(held, nil)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("GetConn after a slot was freed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("GetConn still waits although a slot is free")
	}
}

// GetConn giving up takes the provider out of the session, but only when none of
// its connections is up: one worker's failed dials stopped all the others. A
// refused greeting or login counts like a failed dial: every item paid the
// retries again.
func TestGetConnGiveUpMarksDown(t *gotesting.T) {
	refused := closedAddr(t)
	login := func(user, pass string) string { // a server with these answers to AUTHINFO
		return serveScript(t, func(line string, w net.Conn) {
			if strings.HasPrefix(line, "AUTHINFO USER") {
				io.WriteString(w, user+"\r\n")
			} else {
				io.WriteString(w, pass+"\r\n")
			}
		})
	}
	for _, tc := range []struct {
		name        string
		addr        string
		established int
		down        bool
	}{
		{"dial refused", refused, 0, true},
		{"dial refused, other conn up", refused, 1, false},
		{"password rejected", login("381 more", "481 rejected"), 0, true},
		{"user rejected", login("502 no access", ""), 0, true},
		{"greeting refused", serve(t, "502 no access\r\n"), 0, true},
		{"password rejected, other conn up", login("381 more", "481 rejected"), 1, false},
	} {
		c := testPool(t, tc.addr)
		c.s, c.wants_auth = &SESSION{}, true
		c.provider.MaxConns, c.provider.MaxConnErrors = 2, 1
		c.openConns, c.provider.OpenConns = tc.established, tc.established
		t.Run(tc.name, func(t *gotesting.T) {
			t.Parallel() // each sleeps DefaultConnectErrSleep
			if _, err := c.GetConn(); err == nil {
				t.Fatal("GetConn: want an error")
			}
			if got := c.provider.isDown(); got != tc.down {
				t.Errorf("isDown=%v, want %v", got, tc.down)
			}
		})
	}
}

// The proxy paid GetConn's dial retries again for every request while a provider
// was unreachable or rejected the login. It now pauses dialing, but still uses
// parked conns and dials again once a dial worked.
func TestProxyPausesDialingAfterGiveUp(t *gotesting.T) {
	rejects := serveScript(t, func(_ string, w net.Conn) { io.WriteString(w, "481 rejected\r\n") })
	var c *ConnPool
	for _, addr := range []string{rejects, closedAddr(t)} {
		c = testPool(t, addr)
		c.s, c.wants_auth = &SESSION{proxy: true}, addr == rejects
		c.provider.MaxConnErrors = 1
		if _, err := c.GetConn(); err == nil {
			t.Fatal("GetConn: want an error")
		}
		start := time.Now()
		_, err := c.GetConn()
		if took := time.Since(start); err == nil || took > time.Second {
			t.Fatalf("second GetConn: took %v, err=%v; want an error at once", took, err)
		}
		if c.provider.isDown() {
			t.Error("a proxy provider was marked down")
		}
	}

	parked := pipeItem(t, c)
	c.openConns = 1
	c.ParkConn(0, parked, "test")
	if got, err := c.GetConn(); err != nil || got != parked {
		t.Fatalf("a parked conn during the pause: got it=%v err=%v", got == parked, err)
	}
	c.CloseConn(parked, nil)

	c.rserver = serve(t, "200 ready\r\n")
	ci, err := c.NewConn() // a dial that was under way
	if err != nil {
		t.Fatal(err)
	}
	c.CloseConn(ci, nil)
	c.rserver = serve(t, "200 ready\r\n")
	if ci, err = c.GetConn(); err != nil {
		t.Fatalf("GetConn after a dial worked: %v", err)
	}
	c.CloseConn(ci, nil)
}

// /api/stats reports TOTAL_NewConns - TOTAL_DisConns as open_connections, but closed
// conns were counted only with -debugconnpool.
func TestClosedConnsAreCounted(t *gotesting.T) {
	c := testPool(t, serve(t, "200 ready\r\n"))
	opened, closed := GCounter.GetValue("TOTAL_NewConns"), GCounter.GetValue("TOTAL_DisConns")
	ci, err := c.GetConn()
	if err != nil {
		t.Fatal(err)
	}
	c.CloseConn(ci, nil)
	c.CloseConn(ci, nil) // a second close counts nothing
	opened, closed = GCounter.GetValue("TOTAL_NewConns")-opened, GCounter.GetValue("TOTAL_DisConns")-closed
	if opened != 1 || closed != 1 {
		t.Errorf("one conn opened and closed: counted %d opened, %d closed", opened, closed)
	}
}
