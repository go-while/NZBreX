package main

import (
	"crypto/tls"
	"net"
	gotesting "testing" // Workers.go declares a const named testing
	"time"
)

// A TLS client that never starts the handshake kept its connection, and one of
// the proxyMaxPreAuth slots, forever.
func TestProxyLoginTimeoutCoversTLSHandshake(t *gotesting.T) {
	testCfg()
	old := proxyLoginTimeout
	proxyLoginTimeout = 300 * time.Millisecond
	defer func() { proxyLoginTimeout = old }()
	cli, srv := net.Pipe()
	defer cli.Close()
	proxyPreAuthConns.Add(1) // as the accept loop does
	done := make(chan struct{})
	go func() { handleConnection(tls.Server(srv, &tls.Config{})); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a silent TLS client is never disconnected")
	}
}
