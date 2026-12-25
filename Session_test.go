package main

import (
	"bufio"
	"net"
	"strings"
	"sync"
	gotesting "testing" // Workers.go declares a const named testing
	"time"

	"github.com/go-while/go-loggedrwmutex"
)

// Plan 2.2: CAPABILITIES before AUTHINFO used to dereference a nil
// ps.CliTp and panic, killing the whole process.
func TestProxyCapabilitiesBeforeAuth(t *gotesting.T) {
	srv, cli := net.Pipe()
	defer cli.Close()
	go handleConnection(srv)

	cli.SetDeadline(time.Now().Add(5 * time.Second))
	r := bufio.NewReader(cli)
	welcome, err := r.ReadString('\n')
	if err != nil {
		t.Fatalf("welcome: %v", err)
	}
	if !strings.HasPrefix(welcome, "20") {
		t.Fatalf("unexpected welcome %q", welcome)
	}
	if _, err := cli.Write([]byte("CAPABILITIES\r\n")); err != nil {
		t.Fatal(err)
	}
	first, err := r.ReadString('\n')
	if err != nil {
		t.Fatalf("CAPABILITIES response: %v", err)
	}
	if !strings.HasPrefix(first, "101 ") {
		t.Fatalf("want 101, got %q", first)
	}
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("capability list not terminated: %v", err)
		}
		if line == ".\r\n" {
			break
		}
	}
	cli.Write([]byte("QUIT\r\n"))
}

// GoWorkDivider records why it quit with work left. A stop is not a give-up:
// its callers handle it.
func TestDividerUnfinished(t *gotesting.T) {
	testCfg()
	for _, want := range []string{"checkersGone", "stopped"} {
		s := &SESSION{
			mux:      &loggedrwmutex.LoggedSyncRWMutex{Name: "TEST-SESSION"},
			stopChan: make(chan struct{}),
			divWake:  make(chan struct{}, 1),
			providerList: []*Provider{{Name: "a", Group: "a", Enabled: true, MaxConns: 1,
				mux: &loggedrwmutex.LoggedSyncRWMutex{Name: "a"}}},
			segmentList: []*segmentChanItem{testItem("a")},
		}
		s.makeSegmentChans(1)
		s.checkersExit(s.providerList[0], 1) // could not connect
		if want == "stopped" {
			s.stop()
		}
		var start, done sync.WaitGroup
		done.Add(1)
		s.GoWorkDivider(&start, &done)
		if s.unfinished != want {
			t.Errorf("unfinished=%q, want %q", s.unfinished, want)
		}
		if !closedWithin(s.segmentChansCheck["a"], 5*time.Second) { // it reads cfg, which later tests change
			t.Error("the feeder is still running")
		}
	}
}
