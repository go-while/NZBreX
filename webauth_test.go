package main

import (
	"bytes"
	"fmt"
	"log"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	gotesting "testing" // Workers.go declares a const named testing
	"time"

	"golang.org/x/crypto/bcrypt"
)

func guardRouter(allowed map[string]bool) http.Handler {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	return webGuard(allowed, ok)
}

func doReq(r http.Handler, method, host string, hdr map[string]string) int {
	req := httptest.NewRequest(method, "http://"+host+"/x", nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w.Code
}

// Plan 4.4: POST /upload, /api/jobs/start-all and /api/jobs/:id/start were
// plain cross-site requests; DNS rebinding could reach a loopback server.
func TestWebGuardBlocksCrossSiteAndUnknownHosts(t *gotesting.T) {
	r := guardRouter(webAllowedHosts("127.0.0.1:11911", false))
	hdr := map[string]string{webRequestHeader: "1"}
	cases := []struct {
		name, method, host string
		hdr                map[string]string
		want               int
	}{
		{"GET needs no header", "GET", "127.0.0.1:11911", nil, 200},
		{"POST without header", "POST", "127.0.0.1:11911", nil, 403},
		{"POST with header", "POST", "127.0.0.1:11911", hdr, 200},
		{"POST localhost", "POST", "localhost:11911", hdr, 200},
		{"POST cross-site", "POST", "127.0.0.1:11911", map[string]string{webRequestHeader: "1", "Sec-Fetch-Site": "cross-site"}, 403},
		{"POST foreign Origin", "POST", "127.0.0.1:11911", map[string]string{webRequestHeader: "1", "Origin": "http://evil.example"}, 403},
		{"POST same Origin", "POST", "127.0.0.1:11911", map[string]string{webRequestHeader: "1", "Origin": "http://127.0.0.1:11911", "Sec-Fetch-Site": "same-origin"}, 200},
		{"rebound host", "GET", "evil.example:11911", nil, http.StatusMisdirectedRequest},
	}
	for _, c := range cases {
		if got := doReq(r, c.method, c.host, c.hdr); got != c.want {
			t.Errorf("%s: status %d, want %d", c.name, got, c.want)
		}
	}
	// with a login and no -webhosts any Host is accepted
	if got := doReq(guardRouter(webAllowedHosts(":11911", true)), "GET", "nzbrex.example.org", nil); got != 200 {
		t.Errorf("login, no -webhosts: status %d, want 200", got)
	}
}

func writeWebUser(t *gotesting.T, file, user, pass string, expireAt int64) {
	t.Helper()
	passwdHashCost = bcrypt.MinCost // fast tests; verifyUser's dummy hash keeps the default cost
	if err := appendPasswdUser(&UserData{Username: user, Password: pass, ExpireAt: expireAt}, file); err != nil {
		t.Fatal(err)
	}
}

func TestWebAuthLoginCacheAndReload(t *gotesting.T) {
	file := filepath.Join(t.TempDir(), "webpasswd")
	writeWebUser(t, file, "webadmin0001", "secretpass01", 0)
	writeWebUser(t, file, "webexpired01", "secretpass01", time.Now().Add(-time.Hour).Unix())
	a, err := newWebAuth(file)
	if err != nil {
		t.Fatal(err)
	}
	if !a.check("webadmin0001", "secretpass01") {
		t.Fatal("valid login rejected")
	}
	if a.check("webadmin0001", "wrongpass001") || a.check("nosuchuser01", "secretpass01") || a.check("webexpired01", "secretpass01") {
		t.Fatal("bad login accepted")
	}
	start := time.Now()
	for i := 0; i < 50; i++ {
		a.check("webadmin0001", "secretpass01")
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("50 cached checks took %v: the cache is not used", d)
	}
	// a new user from -webadduser (.new.* file) is picked up without a restart
	writeWebUser(t, file+".new.1.1", "webadmin0002", "secretpass02", 0)
	if !a.check("webadmin0002", "secretpass02") {
		t.Fatal("user added via .new file not picked up")
	}
}

// Plan 5.2: an unknown user returned before bcrypt (timing oracle).
func TestVerifyUserUnknownCostsBcrypt(t *gotesting.T) {
	file := filepath.Join(t.TempDir(), "pw")
	writeWebUser(t, file, "someuser0001", "secretpass01", 0)
	users, err := parsePasswdFile(file, passwdOpts{neverExpires: true})
	if err != nil {
		t.Fatal(err)
	}
	timeIt := func(user string) time.Duration {
		start := time.Now()
		for i := 0; i < 5; i++ {
			verifyUser(users, user, "wrongpass001")
		}
		return time.Since(start)
	}
	known, unknown := timeIt("someuser0001"), timeIt("nosuchuser01")
	if unknown < known/3 {
		t.Fatalf("unknown user took %v, known user with a wrong password %v: the miss path skips bcrypt", unknown, known)
	}
}

// Plan 5.2: loadPasswdFile cleared the live map first, so a failed or empty
// reload locked everyone out until restart.
func TestLoadPasswdFileKeepsUsersOnBadReload(t *gotesting.T) {
	file := filepath.Join(t.TempDir(), "proxypasswd")
	writeWebUser(t, file, "proxyuser001", "secretpass01", time.Now().Add(time.Hour).Unix())
	old := passwdMap
	t.Cleanup(func() { proxyMutex.Lock(); passwdMap = old; proxyMutex.Unlock() })
	if err := loadPasswdFile(file); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("garbage\n"), 0600); err != nil {
		t.Fatal(err)
	}
	loadPasswdFile(file)
	if !verifyPassword("proxyuser001", "secretpass01") {
		t.Fatal("an empty reload removed the loaded users")
	}
	os.Remove(file)
	loadPasswdFile(file)
	if !verifyPassword("proxyuser001", "secretpass01") {
		t.Fatal("a failed reload removed the loaded users")
	}
}

// D1: no login is only allowed on loopback.
func TestStartWebServerRefusesPublicWithoutLogin(t *gotesting.T) {
	testCfg()
	old := webPasswdFile
	webPasswdFile = ""
	t.Cleanup(func() { webPasswdFile = old })
	if err := StartWebServer("0.0.0.0:0", &PROCESSOR{}); err == nil || !strings.Contains(err.Error(), "without a login") {
		t.Fatalf("public bind without login: err=%v", err)
	}
	for addr, want := range map[string]bool{"127.0.0.1:1": true, "[::1]:1": true, "localhost:1": true, ":1": false, "0.0.0.0:1": false, "10.1.2.3:1": false} {
		if got := isLoopbackAddr(addr); got != want {
			t.Errorf("isLoopbackAddr(%q) = %t, want %t", addr, got, want)
		}
	}
}

// Plan 4.4: uploads went to a fixed /tmp dir under the client's file name:
// same-name uploads overwrote each other, a planted symlink was followed.
func TestSaveUploadUniqueAndNoSymlinkFollow(t *gotesting.T) {
	old := webUploadDir
	webUploadDir = t.TempDir()
	t.Cleanup(func() { webUploadDir = old })

	if n := uploadName(`..\..\etc/pass wd.nzb`); strings.ContainsAny(n, `/\ `) || !strings.HasSuffix(n, ".nzb") {
		t.Fatalf("unsafe upload name %q", n)
	}
	a, b := uploadName("same.nzb"), uploadName("same.nzb")
	if a == b {
		t.Fatalf("two uploads of the same name got the same file name %q", a)
	}

	// a symlink planted at the next name must make the save fail, not be followed
	target := filepath.Join(t.TempDir(), "victim")
	os.WriteFile(target, []byte("keep"), 0600)
	next := webUploadSeq.Load() + 1
	os.Symlink(target, filepath.Join(webUploadDir, uploadName("x.nzb")))
	webUploadSeq.Store(next - 1) // the save reuses that name
	fh := multipartFile(t, "x.nzb", "data")
	if _, _, err := saveUpload(fh); err == nil {
		t.Fatal("save over a planted symlink succeeded")
	}
	if got, _ := os.ReadFile(target); string(got) != "keep" {
		t.Fatalf("symlink target was overwritten: %q", got)
	}
}

func multipartFile(t *gotesting.T, name, data string) *multipart.FileHeader {
	t.Helper()
	body := &strings.Builder{}
	w := multipart.NewWriter(body)
	fw, _ := w.CreateFormFile("file", name)
	fw.Write([]byte(data))
	w.Close()
	req := httptest.NewRequest("POST", "/", strings.NewReader(body.String()))
	req.Header.Set("Content-Type", w.FormDataContentType())
	if err := req.ParseMultipartForm(1 << 20); err != nil {
		t.Fatal(err)
	}
	return req.MultipartForm.File["file"][0]
}

// Brute force: after webLoginMaxFails wrong passwords from one address it
// gets 429 (no bcrypt) for webLoginBlock. Other addresses keep working; a
// success resets the count.
func TestWebLoginRateLimit(t *gotesting.T) {
	file := filepath.Join(t.TempDir(), "webpasswd")
	writeWebUser(t, file, "webadmin0001", "secretpass01", 0)
	writeWebUser(t, file, "webadmin0002", "secretpass02", 0)
	a, err := newWebAuth(file)
	if err != nil {
		t.Fatal(err)
	}
	oldMax, oldBlock := webLoginMaxFails, webLoginBlock
	webLoginMaxFails, webLoginBlock = 5, 300*time.Millisecond
	t.Cleanup(func() { webLoginMaxFails, webLoginBlock = oldMax, oldBlock })
	h := webTestServer(t, a)
	login := func(ip, user, pass string) (int, string) {
		req := httptest.NewRequest("GET", "http://127.0.0.1:11911/api/jobs", nil)
		req.RemoteAddr = ip + ":40000"
		req.SetBasicAuth(user, pass)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code, w.Header().Get("Retry-After")
	}

	if c, _ := login("192.0.2.10", "webadmin0002", "secretpass02"); c != 200 { // now cached
		t.Fatalf("first login: %d", c)
	}
	for i := 0; i < 4; i++ {
		login("192.0.2.10", "webadmin0001", "wrongpass001")
	}
	if c, _ := login("192.0.2.10", "webadmin0001", "secretpass01"); c != 200 {
		t.Fatalf("good login after 4 failures: %d", c)
	}
	for i := 0; i < 4; i++ { // the success reset the count
		if c, _ := login("192.0.2.10", "webadmin0001", "wrongpass001"); c != 401 {
			t.Fatalf("failure %d after the reset: %d, want 401", i+1, c)
		}
	}
	if c, _ := login("192.0.2.10", "webadmin0001", "wrongpass002"); c != 401 {
		t.Fatalf("5th failure: %d, want 401", c)
	}
	// blocked now: even the right password (uncached) is refused without a check
	if c, ra := login("192.0.2.10", "webadmin0001", "secretpass99"); c != 429 || ra == "" {
		t.Fatalf("blocked address: %d Retry-After=%q, want 429 with Retry-After", c, ra)
	}
	// 200 here would tell the blocked client that the password is right
	if c, _ := login("192.0.2.10", "webadmin0002", "secretpass02"); c != 429 {
		t.Errorf("cached login without its cookie from a blocked address: %d, want 429", c)
	}
	if c, _ := login("192.0.2.20", "webadmin0001", "secretpass01"); c != 200 {
		t.Errorf("another address: %d, want 200", c)
	}
	time.Sleep(350 * time.Millisecond)
	if c, _ := login("192.0.2.10", "webadmin0001", "wrongpass003"); c != 401 {
		t.Errorf("after the block: %d, want 401", c)
	}
}

// The failed-login table stays bounded when many addresses guess.
func TestWebLoginFailTableBounded(t *gotesting.T) {
	oldMax := webLoginTrackMax
	webLoginTrackMax = 100
	t.Cleanup(func() { webLoginTrackMax = oldMax })
	a := &webAuth{fails: make(map[string]*loginFails)}
	now := time.Now()
	for i := 0; i < 1000; i++ {
		a.loginFailed(fmt.Sprintf("198.51.100.%d-%d", i/250, i), now)
	}
	if n := len(a.fails); n > webLoginTrackMax {
		t.Fatalf("%d records kept, cap %d", n, webLoginTrackMax)
	}
}

// Behind a reverse proxy every client has the same address: wrong logins of one
// client locked out the others as soon as their cached check expired. The cookie of
// an earlier login passes the block, the right password alone does not.
func TestWebLoginBlockSparesKnownLogins(t *gotesting.T) {
	file := filepath.Join(t.TempDir(), "webpasswd")
	writeWebUser(t, file, "webadmin0001", "secretpass01", 0)
	writeWebUser(t, file, "webadmin0002", "secretpass02", 0)
	a, err := newWebAuth(file)
	if err != nil {
		t.Fatal(err)
	}
	h := webTestServer(t, a)
	first := webLoginFrom(h, "192.0.2.10", "webadmin0002", "secretpass02")
	cookies := first.Result().Cookies()
	if first.Code != 200 || len(cookies) != 1 {
		t.Errorf("first login: %d with %d cookies, want 200 with one", first.Code, len(cookies))
	}
	login := func(user, pass string) int { return webLoginFrom(h, "192.0.2.10", user, pass, cookies...).Code }
	for i := 0; i < webLoginMaxFails; i++ {
		webLoginFrom(h, "192.0.2.10", "webadmin0001", "wrongpass001")
	}
	expire := func() {
		a.mu.Lock()
		clear(a.cache)
		a.mu.Unlock()
	}

	expire()
	if c := login("webadmin0002", "secretpass02"); c != 200 {
		t.Errorf("known login from a blocked address: %d, want 200", c)
	}
	if c := webLoginFrom(h, "192.0.2.10", "webadmin0002", "secretpass02").Code; c != 429 {
		t.Errorf("the same login without its cookie: %d, want 429 like a wrong password", c)
	}
	// the cookie is for its own login only, and that success did not lift the block
	if c := login("webadmin0001", "secretpass01"); c != 429 {
		t.Errorf("another login with the cookie: %d, want 429", c)
	}
	// a changed password is checked, not waved through
	expire()
	a.mu.Lock()
	a.users = map[string]*UserData{}
	a.mu.Unlock()
	if c := login("webadmin0002", "secretpass02"); c != 401 {
		t.Errorf("known login that is not valid any more: %d, want 401", c)
	}
}

// webLoginFrom sends one request with a login from ip.
func webLoginFrom(h http.Handler, ip, user, pass string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", "http://127.0.0.1:11911/api/jobs", nil)
	req.RemoteAddr = ip + ":40000"
	req.SetBasicAuth(user, pass)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// Guesses sent at the same moment all passed the block check before the first
// failure was counted, and every one of them was compared. The last one is right,
// and its login is cached: it must not get past the others.
func TestWebLoginLimitHoldsForParallelGuesses(t *gotesting.T) {
	file := filepath.Join(t.TempDir(), "webpasswd")
	writeWebUser(t, file, "webadmin0001", "secretpass01", 0)
	a, err := newWebAuth(file)
	if err != nil {
		t.Fatal(err)
	}
	oldMax := webLoginMaxFails
	webLoginMaxFails = 2
	t.Cleanup(func() { webLoginMaxFails = oldMax })
	h := webTestServer(t, a)
	if c := webLoginFrom(h, "192.0.2.20", "webadmin0001", "secretpass01").Code; c != 200 {
		t.Fatalf("good login: %d, want 200", c)
	}

	const guesses = 20
	for i := 0; i < webAuthMaxChecks; i++ { // hold all guesses in the line
		a.checks <- struct{}{}
	}
	codes := make(chan int, guesses)
	for i := 0; i < guesses; i++ {
		go func() {
			codes <- webLoginFrom(h, "192.0.2.10", "webadmin0001", fmt.Sprintf("wrongpass%03d", i)).Code
		}()
	}
	time.Sleep(500 * time.Millisecond)
	last := make(chan int, 1)
	go func() { last <- webLoginFrom(h, "192.0.2.10", "webadmin0001", "secretpass01").Code }()
	time.Sleep(100 * time.Millisecond)
	for i := 0; i < webAuthMaxChecks; i++ {
		<-a.checks
	}
	count := map[int]int{}
	for i := 0; i < guesses; i++ {
		count[<-codes]++
	}
	// the checks already running when the limit is reached may still finish
	if max := webLoginMaxFails + webAuthMaxChecks; count[401] > max || count[401]+count[429] != guesses {
		t.Errorf("%d parallel guesses: %v, want at most %d times 401 and else 429", guesses, count, max)
	}
	if c := <-last; c != 429 {
		t.Errorf("the right password after them: %d, want 429", c)
	}
	if c := webLoginFrom(h, "192.0.2.20", "webadmin0001", "secretpass01").Code; c != 200 {
		t.Errorf("good login from another address after the burst: %d, want 200", c)
	}
}

// The user name comes from base64 and may hold any byte but a colon.
func TestWebFailedLoginLogIsQuoted(t *gotesting.T) {
	file := filepath.Join(t.TempDir(), "webpasswd")
	writeWebUser(t, file, "webadmin0001", "secretpass01", 0)
	a, err := newWebAuth(file)
	if err != nil {
		t.Fatal(err)
	}
	h := webTestServer(t, a)
	var out bytes.Buffer
	old := log.Writer()
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(old) })
	if c := webLoginFrom(h, "192.0.2.10", "nobody0001\nfake line\x1b[2J", "wrongpass001").Code; c != 401 {
		t.Fatalf("wrong login: %d, want 401", c)
	}
	if got := out.String(); !strings.Contains(got, "nobody0001") || strings.Contains(got, "\nfake line") || strings.Contains(got, "\x1b") {
		t.Errorf("log of the failed login: %q", got)
	}
}
