package main

import (
	"bufio"
	"crypto/tls"
	"net"
	"os"
	"path/filepath"
	"strings"
	gotesting "testing" // Workers.go declares a const named testing
	"time"

	"golang.org/x/crypto/bcrypt"
)

// proxyPasswdFile makes an empty proxy passwd file the configured one.
func proxyPasswdFile(t *gotesting.T) string {
	t.Helper()
	testCfg()
	oldFile, oldUsers, oldCost := cfg.opt.ProxyPasswdFile, passwdMap, passwdHashCost
	cfg.opt.ProxyPasswdFile = filepath.Join(t.TempDir(), "proxypasswd")
	passwdHashCost = bcrypt.MinCost
	t.Cleanup(func() {
		proxyMutex.Lock()
		defer proxyMutex.Unlock()
		cfg.opt.ProxyPasswdFile, passwdMap, passwdHashCost = oldFile, oldUsers, oldCost
	})
	return cfg.opt.ProxyPasswdFile
}

func addProxyUser(t *gotesting.T, file, name, password string) {
	t.Helper()
	u := &UserData{Username: name, Password: password, MaxConns: 1, ExpireAt: time.Now().Add(time.Hour).Unix()}
	if err := addUserToProxyPasswdFile(u, file); err != nil {
		t.Fatal(err)
	}
}

// startLogin connects and sends name and password; the answer to them is not read yet.
func startLogin(t *gotesting.T, name, password string) (*bufio.Reader, net.Conn) {
	t.Helper()
	r, c := proxyClient(t)
	expect(t, r, "20")
	send(t, c, "AUTHINFO USER "+name)
	expect(t, r, "381")
	send(t, c, "AUTHINFO PASS "+password)
	return r, c
}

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

// The passwd file was only read again after a login that succeeded with the old
// list: a new user got 481, and a replaced password still worked once.
func TestProxyLoginUsesChangedPasswdFile(t *gotesting.T) {
	file := proxyPasswdFile(t)
	addProxyUser(t, file, "oldreader01", "oldpassword1")
	if err := loadPasswdFile(file); err != nil {
		t.Fatal(err)
	}
	try := func(name, password, want string) {
		t.Helper()
		proxyMutex.Lock()
		proxyCron = time.Now().Add(-2 * time.Minute) // the next login reloads
		proxyMutex.Unlock()
		r, c := startLogin(t, name, password)
		line, _ := r.ReadString('\n')
		if !strings.HasPrefix(line, want) {
			t.Errorf("%s with %s: got %q, want %s", name, password, line, want)
		}
		if strings.HasPrefix(line, "281") {
			send(t, c, "QUIT")
			expect(t, r, "205")
		}
	}
	addProxyUser(t, file+".new.1", "newreader01", "newpassword1") // as -proxyadduser
	try("newreader01", "newpassword1", "281")

	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	addProxyUser(t, file, "oldreader01", "newpassword2")
	try("oldreader01", "oldpassword1", "481")
	try("oldreader01", "newpassword2", "281")
}
