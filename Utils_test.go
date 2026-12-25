package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	tst "testing"

	"github.com/go-while/go-loggedrwmutex"
)

func TestSafeFileName(t *tst.T) {
	for _, c := range []struct {
		in, want string
		ok       bool
	}{
		{"debian.iso", "debian.iso", true},
		{"../../../escape-test.bin", "escape-test.bin", true},
		{`..\..\win.bin`, "win.bin", true},
		{"/etc/passwd", "passwd", true},
		{"dir/", "dir", true},
		{"..", "", false},
		{".", "", false},
		{"", "", false},
		{"/", "", false},
		{"a\x00b", "", false},
	} {
		got, ok := safeFileName(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("safeFileName(%q) = %q, %v; want %q, %v", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestValidMessageID(t *tst.T) {
	long := "<" + strings.Repeat("a", 248) + ">"
	for _, c := range []struct {
		id string
		ok bool
	}{
		{"<a@b>", true},
		{"<part1of10.abc$def@news.example.org>", true},
		{"<a<b@c>", true}, // '<' is allowed inside
		{long, true},
		{"<" + strings.Repeat("a", 249) + ">", false}, // 251 bytes
		{"<>", false},
		{"a@b", false},
		{"<a@b", false},
		{"<a b@c>", false},
		{"<a@b>c>", false},
		{"<a\tb@c>", false},
		{"<a\x7fb@c>", false},
		{"<a\xc3\xa4@c>", false},
	} {
		if got := validMessageID(c.id); got != c.ok {
			t.Errorf("validMessageID(%q) = %v, want %v", c.id, got, c.ok)
		}
	}
}

// logQuote escapes what a client could use to fake log lines or send terminal escapes.
func TestLogQuote(t *tst.T) {
	for in, want := range map[string]string{
		"/jobs":             `"/jobs"`,
		"/x\nFAKE LOG LINE": `"/x\nFAKE LOG LINE"`,
		"a\r\nb":            `"a\r\nb"`,
		"name\x1b[31m.nzb":  `"name\x1b[31m.nzb"`,
		"ümlaut.nzb":        `"ümlaut.nzb"`,
	} {
		if got := logQuote(in); got != want || strings.ContainsAny(got, "\r\n\x1b") {
			t.Errorf("logQuote(%q) = %s, want %s", in, got, want)
		}
	}
}

// The providers of a group share its queues: a differing NoDownload or NoUpload is
// refused in either order (first false, then true used to pass).
func TestGroupConflict(t *tst.T) {
	for _, c := range []struct {
		first, second *Provider
		want          string
	}{
		{&Provider{}, &Provider{}, ""},
		{&Provider{NoDownload: true, NoUpload: true}, &Provider{NoDownload: true, NoUpload: true}, ""},
		{&Provider{NoDownload: true}, &Provider{}, "NoDownload"},
		{&Provider{}, &Provider{NoDownload: true}, "NoDownload"},
		{&Provider{NoUpload: true}, &Provider{}, "NoUpload"},
		{&Provider{}, &Provider{NoUpload: true}, "NoUpload"},
	} {
		err := groupConflict(c.first, c.second)
		if (err == nil) != (c.want == "") || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("NoDownload %t,%t NoUpload %t,%t: err=%v, want %q",
				c.first.NoDownload, c.second.NoDownload, c.first.NoUpload, c.second.NoUpload, err, c.want)
		}
	}
}

// An enabled provider without a Host gets no ConnPool: it used to be in the list and crash the workers.
func TestLoadProviderListSkipsEmptyHost(t *tst.T) {
	testCfg()
	old := cfg.opt.ProvFile
	defer func() { cfg.opt.ProvFile = old }()
	cfg.opt.ProvFile = filepath.Join(t.TempDir(), "provider.json")
	js := `[{"Enabled":true,"Name":"empty","Host":"","Port":119,"MaxConns":1},
		{"Enabled":true,"Name":"b","Host":"127.0.0.1","Port":119,"MaxConns":1}]`
	if err := os.WriteFile(cfg.opt.ProvFile, []byte(js), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &SESSION{mux: &loggedrwmutex.LoggedSyncRWMutex{Name: "TEST"}, stopChan: make(chan struct{})}
	// the wait group is never released: the pools' goroutines stay parked in Wait and touch nothing
	if err := cfg.loadProviderList(s, new(sync.WaitGroup)); err != nil {
		t.Fatal(err)
	}
	for _, p := range s.providerList {
		if p.ConnPool == nil {
			t.Errorf("provider '%s' is in the list without a ConnPool", p.Name)
		}
	}
	if n := len(s.providerList); n == 0 || s.providerList[n-1].Name != "b" {
		t.Errorf("provider b is missing: %v", s.providerList)
	}
}

// A bad provider.json is an error of this job: it ended the whole web server, and the
// pools made before the bad entry kept their goroutines.
func TestLoadProviderListBadConfig(t *tst.T) {
	testCfg()
	old := cfg.opt.ProvFile
	defer func() { cfg.opt.ProvFile = old }()
	cfg.opt.ProvFile = filepath.Join(t.TempDir(), "provider.json")
	for want, second := range map[string]string{
		"duplicate":  `"Name":"a"`,
		"NoDownload": `"Name":"b","Group":"a","NoDownload":true`,
		"NoUpload":   `"Name":"b","Group":"a","NoUpload":true`,
	} {
		js := `[{"Enabled":true,"Name":"a","Host":"127.0.0.1","Port":119,"MaxConns":1},
			{"Enabled":true,` + second + `,"Host":"127.0.0.1","Port":119,"MaxConns":1}]`
		if err := os.WriteFile(cfg.opt.ProvFile, []byte(js), 0o600); err != nil {
			t.Fatal(err)
		}
		s := &SESSION{mux: &loggedrwmutex.LoggedSyncRWMutex{Name: "TEST"}, stopChan: make(chan struct{})}
		before := runtime.NumGoroutine()
		// the wait group is never released: a goroutine of a pool would stay
		if err := cfg.loadProviderList(s, new(sync.WaitGroup)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err=%v", want, err)
		}
		if n := runtime.NumGoroutine() - before; n > 0 {
			t.Errorf("%s: %d goroutines left", want, n)
		}
	}
}
