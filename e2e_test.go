package main

// End-to-end tests: the test binary runs itself as NZBreX (see TestMain), with
// real flags, against nntp-testkit's fake NNTP servers filled with yEnc posts
// from its yenc package. Nothing leaves 127.0.0.1.
//
//	go test -run E2E -v .
//	go test -tags rapidyenc -run E2E -v .

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	gotesting "testing"
	"time"

	"github.com/go-while/NZBreX/rapidyenc"
	"github.com/go-while/nntp-testkit/fakeserver"
	"github.com/go-while/nntp-testkit/yenc"
)

// e2eArgsEnv holds the NZBreX arguments, one per line, when the test binary is
// started as NZBreX.
const e2eArgsEnv = "NZBREX_E2E_ARGS"

func TestMain(m *gotesting.M) {
	if a, ok := os.LookupEnv(e2eArgsEnv); ok {
		os.Args = append([]string{"NZBreX"}, strings.Split(a, "\n")...)
		main() // exits
	}
	os.Exit(m.Run())
}

const e2eGroup = "alt.binaries.nzbrex.e2e"

// e2eFile is one file posted in parts.
type e2eFile struct {
	name  string
	data  []byte
	parts [][]string // body lines per part
	ids   []string   // message-ids without <>
}

func e2eMakeFile(name string, p yenc.Profile, size, partSize int, seed uint64, o yenc.Options) e2eFile {
	f := e2eFile{name: name, data: yenc.Data(p, size, seed)}
	f.parts = yenc.EncodeParts(name, f.data, partSize, o)
	for i := range f.parts {
		f.ids = append(f.ids, fmt.Sprintf("%s.p%d@nzbrex.e2e", name, i+1))
	}
	return f
}

// article is part i as posted; body overrides the encoded lines (a broken copy).
func (f e2eFile) article(i int, body []string) fakeserver.Article {
	if body == nil {
		body = f.parts[i]
	}
	return fakeserver.Article{
		MessageID: "<" + f.ids[i] + ">",
		Headers: []string{
			"From: e2e <e2e@nzbrex.e2e>",
			fmt.Sprintf(`Subject: e2e - "%s" yEnc (%d/%d)`, f.name, i+1, len(f.parts)),
			"Newsgroups: " + e2eGroup,
		},
		Body: body,
	}
}

// e2eStore holds every part of files, except those skip returns true for.
func e2eStore(files []e2eFile, skip func(id string) bool) *fakeserver.Store {
	st := fakeserver.NewStore()
	st.AddGroup(e2eGroup, "NZBreX e2e")
	for _, f := range files {
		for i, id := range f.ids {
			if skip == nil || !skip(id) {
				st.AddArticle(e2eGroup, f.article(i, nil))
			}
		}
	}
	return st
}

func e2eWriteNZB(t *gotesting.T, path string, files []e2eFile) {
	t.Helper()
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">` + "\n")
	for _, f := range files {
		subj := fmt.Sprintf(`e2e - "%s" yEnc (1/%d)`, f.name, len(f.parts))
		fmt.Fprintf(&b, ` <file poster="e2e &lt;e2e@nzbrex.e2e&gt;" date="1767225600" subject="%s">`+"\n", html.EscapeString(subj))
		fmt.Fprintf(&b, "  <groups><group>%s</group></groups>\n  <segments>\n", e2eGroup)
		for i, id := range f.ids {
			n := 0
			for _, l := range f.parts[i] {
				n += len(l) + 2
			}
			fmt.Fprintf(&b, "   <segment bytes=\"%d\" number=\"%d\">%s</segment>\n", n, i+1, id)
		}
		b.WriteString("  </segments>\n </file>\n")
	}
	b.WriteString("</nzb>\n")
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

// e2eProvider is one entry of provider.json.
type e2eProvider struct {
	Name, Group, Host  string
	Port               int
	Enabled            bool
	NoUpload           bool
	NoDownload         bool
	Newsreader         bool
	SSL, SkipSslCheck  bool
	Username, Password string
	TCPMode            string
	MaxConns           int
	MaxConnErrors      int
	PreferIHAVE        bool
}

func e2eProv(name string, srv *fakeserver.Server, upload bool) e2eProvider {
	return e2eProvider{Name: name, Group: name, Host: srv.Host(), Port: srv.Port(), Enabled: true,
		NoUpload: !upload, Newsreader: true, TCPMode: "tcp4", MaxConns: 2, MaxConnErrors: 3}
}

// e2eRun runs NZBreX in dir with provider.json and job.nzb there, and returns
// its output. A non-zero exit fails the test.
func e2eRun(t *gotesting.T, dir string, provs []e2eProvider, files []e2eFile, args ...string) string {
	t.Helper()
	pj, err := json.MarshalIndent(provs, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "provider.json"), pj, 0o600); err != nil {
		t.Fatal(err)
	}
	e2eWriteNZB(t, filepath.Join(dir, "job.nzb"), files)
	args = append([]string{"-nzb", "job.nzb", "-provider", "provider.json", "-cd", "cache", "-printstats", "0"}, args...)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0])
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), e2eArgsEnv+"="+strings.Join(args, "\n"))
	out, err := cmd.CombinedOutput()
	if d := os.Getenv("NZBREX_E2E_LOGDIR"); d != "" { // keep every run's output
		name := strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
		_ = os.WriteFile(filepath.Join(d, fmt.Sprintf("%s.%d.log", name, time.Now().UnixNano())), out, 0o644)
	}
	if err != nil {
		t.Fatalf("NZBreX %s: %v\n%s", strings.Join(args, " "), err, e2eTail(out))
	}
	return string(out)
}

func e2eTail(out []byte) string {
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if len(lines) > 60 {
		lines = append([]string{"..."}, lines[len(lines)-60:]...)
	}
	return strings.Join(lines, "\n")
}

// e2eCheckMerged compares the files -yencmerge wrote with the posted data.
func e2eCheckMerged(t *gotesting.T, dir string, files []e2eFile, out string) {
	t.Helper()
	for _, f := range files {
		got, err := filepath.Glob(filepath.Join(dir, "cache", "*", "yenc", f.name))
		if err != nil || len(got) != 1 {
			t.Fatalf("merged %s: found %v (err %v)\n%s", f.name, got, err, e2eTail([]byte(out)))
		}
		data, err := os.ReadFile(got[0])
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(data, f.data) {
			var parts []string
			ents, _ := os.ReadDir(filepath.Dir(got[0]))
			for _, e := range ents {
				if fi, err := e.Info(); err == nil {
					parts = append(parts, fmt.Sprintf("%s=%d", e.Name(), fi.Size()))
				}
			}
			t.Errorf("merged %s: %d bytes, differs from the %d posted; yenc dir: %v\n%s", f.name, len(data), len(f.data), parts, e2eTail([]byte(out)))
		}
	}
}

// e2eFiles: random data in three parts, and data with many '.', tab and space
// at line edges, posted with raw dots (the server dot-stuffs them).
func e2eFiles() []e2eFile {
	return []e2eFile{
		e2eMakeFile("random.bin", yenc.Random, 2*300_000+12_345, 300_000, 1, yenc.Options{}),
		e2eMakeFile("edges.bin", yenc.Edges, 250_000, 100_000, 2, yenc.Options{RawDots: true}),
	}
}

func e2eSegments(files []e2eFile) int {
	n := 0
	for _, f := range files {
		n += len(f.ids)
	}
	return n
}

// -dlall with -yencout -yencmerge rebuilds the posted files, in every -yenctest
// mode, and downloads each article once.
func TestE2EDownloadAndMerge(t *gotesting.T) {
	files := e2eFiles()
	type mode struct {
		name string
		args []string
	}
	modes := []mode{{"mode=1", []string{"-yenctest", "1"}}, {"mode=2", []string{"-yenctest", "2"}},
		{"mode=3", []string{"-yenctest", "3"}}, {"mode=4", []string{"-yenctest", "4"}}}
	if rapidyenc.CBackend {
		modes = append(modes, mode{"mode=4-yencgo", []string{"-yenctest", "4", "-yencgo"}})
	}
	for _, m := range modes {
		t.Run(m.name, func(t *gotesting.T) {
			srv := fakeserver.New(t, fakeserver.Options{Store: e2eStore(files, nil), StoreOpts: fakeserver.StoreOptions{ReaderOnly: true}})
			dir := t.TempDir()
			out := e2eRun(t, dir, []e2eProvider{e2eProv("a", srv, false)}, files,
				append([]string{"-dlall", "-crc32", "-yencout", "-yencmerge"}, m.args...)...)
			e2eCheckMerged(t, dir, files, out)
			if n, want := srv.Count("ARTICLE")+srv.Count("BODY"), e2eSegments(files); n != want {
				t.Errorf("%d downloads, want %d (one per article)", n, want)
			}
			if strings.Contains(out, "CRC32 failed") {
				t.Errorf("intact articles reported as bad:\n%s", e2eTail([]byte(out)))
			}
		})
	}
}

// Refresh: the article missing on b is downloaded from a and posted to b;
// nothing else is downloaded or posted.
func TestE2ERefreshPostsMissing(t *gotesting.T) {
	files := e2eFiles()
	missing := files[0].ids[1]
	srvA := fakeserver.New(t, fakeserver.Options{Store: e2eStore(files, nil), StoreOpts: fakeserver.StoreOptions{ReaderOnly: true}})
	stB := e2eStore(files, func(id string) bool { return id == missing })
	srvB := fakeserver.New(t, fakeserver.Options{Store: stB})
	dir := t.TempDir()
	out := e2eRun(t, dir, []e2eProvider{e2eProv("a", srvA, false), e2eProv("b", srvB, true)}, files, "-crc32")

	if n := srvA.Count("ARTICLE") + srvA.Count("BODY"); n != 1 {
		t.Errorf("%d downloads from a, want 1 (only %s)", n, missing)
	}
	posted := stB.Posted()
	if len(posted) != 1 || srvB.Count("POST") != 1 {
		t.Fatalf("b got %d posts (%d POST commands), want 1\n%s", len(posted), srvB.Count("POST"), e2eTail([]byte(out)))
	}
	if posted[0].MessageID != "<"+missing+">" {
		t.Errorf("b got %s, want <%s>", posted[0].MessageID, missing)
	}
	if !slices.Equal(posted[0].Body, files[0].parts[1]) {
		t.Errorf("posted body differs from the original (%d lines, want %d)", len(posted[0].Body), len(files[0].parts[1]))
	}
	if !strings.Contains(out, "up: 1 ") && !strings.Contains(out, "up:  1 ") && !strings.Contains(out, "up:   1 ") {
		t.Logf("results line without 'up: 1':\n%s", e2eTail([]byte(out)))
	}
}

// A damaged copy on a (wrong CRC, or no =yend line) is detected and the part
// comes from b instead; the merged file is intact.
func TestE2EBadCopyFallsBack(t *gotesting.T) {
	for _, c := range []struct {
		name string
		o    yenc.Options
	}{{"bad crc", yenc.Options{BadCRC: true}}, {"no yend", yenc.Options{NoEnd: true}}} {
		t.Run(c.name, func(t *gotesting.T) {
			files := e2eFiles()
			bad := files[0]
			broken := yenc.EncodeParts(bad.name, bad.data, 300_000, c.o)[1]
			// NZBreX picks among the known sources in map order. b answers STAT
			// late, so a is usually the only known source at first and gets the
			// download; when b still wins, the run tested nothing and is repeated.
			for attempt := 1; ; attempt++ {
				stA := e2eStore(files, func(id string) bool { return id == bad.ids[1] })
				stA.AddArticle(e2eGroup, bad.article(1, broken))
				srvA := fakeserver.New(t, fakeserver.Options{Store: stA, StoreOpts: fakeserver.StoreOptions{ReaderOnly: true}})
				srvB := fakeserver.New(t, fakeserver.Options{Store: e2eStore(files, nil), StoreOpts: fakeserver.StoreOptions{ReaderOnly: true},
					Faults: fakeserver.Faults{Delay: map[string]time.Duration{"STAT": 800 * time.Millisecond}}})
				dir := t.TempDir()
				out := e2eRun(t, dir, []e2eProvider{e2eProv("a", srvA, false), e2eProv("b", srvB, false)}, files,
					"-dlall", "-crc32", "-yencout", "-yencmerge")
				askedA := slices.ContainsFunc(srvA.Lines(), func(l string) bool {
					return strings.HasSuffix(l, " <"+bad.ids[1]+">") && !strings.HasPrefix(l, "STAT")
				})
				if !askedA {
					if attempt == 5 {
						t.Fatalf("a was never asked for the damaged part in %d runs, nothing tested\n%s", attempt, e2eTail([]byte(out)))
					}
					continue
				}
				if !strings.Contains(out, "CRC32 failed seg.Id='<"+bad.ids[1]+">' @ 'a'") {
					t.Errorf("damaged copy on a not reported\n%s", e2eTail([]byte(out)))
				}
				e2eCheckMerged(t, dir, files, out)
				return
			}
		})
	}
}

// a drops every ARTICLE/BODY halfway; NZBreX gives up on a for them and gets
// the files from b. b answers STAT late, so a is usually the first known source;
// that b still wins all six articles by map order is next to impossible.
func TestE2EDroppedConnFallsBack(t *gotesting.T) {
	files := e2eFiles()
	faults := fakeserver.Faults{DropInMultiline: map[string]int{"ARTICLE": 50, "BODY": 50}}
	srvA := fakeserver.New(t, fakeserver.Options{Store: e2eStore(files, nil), StoreOpts: fakeserver.StoreOptions{ReaderOnly: true}, Faults: faults})
	srvB := fakeserver.New(t, fakeserver.Options{Store: e2eStore(files, nil), StoreOpts: fakeserver.StoreOptions{ReaderOnly: true},
		Faults: fakeserver.Faults{Delay: map[string]time.Duration{"STAT": 800 * time.Millisecond}}})
	dir := t.TempDir()
	out := e2eRun(t, dir, []e2eProvider{e2eProv("a", srvA, false), e2eProv("b", srvB, false)}, files,
		"-dlall", "-crc32", "-yencout", "-yencmerge")
	e2eCheckMerged(t, dir, files, out)
	if srvA.Count("ARTICLE")+srvA.Count("BODY") == 0 {
		t.Errorf("a was never asked for an article: no connection dropped, nothing tested\n%s", e2eTail([]byte(out)))
	}
}

// TLS and AUTHINFO: a provider that needs both.
func TestE2ETLSAndAuth(t *gotesting.T) {
	files := e2eFiles()
	tlsCfg, _ := fakeserver.TLSConfig(t)
	srv := fakeserver.New(t, fakeserver.Options{TLS: tlsCfg, Store: e2eStore(files, nil),
		StoreOpts: fakeserver.StoreOptions{ReaderOnly: true, User: "e2euser", Pass: "e2epass"}})
	p := e2eProv("a", srv, false)
	p.SSL, p.SkipSslCheck = true, true // self-signed
	p.Username, p.Password = "e2euser", "e2epass"
	dir := t.TempDir()
	out := e2eRun(t, dir, []e2eProvider{p}, files, "-dlall", "-crc32", "-yencout", "-yencmerge")
	e2eCheckMerged(t, dir, files, out)
	if srv.Count("AUTHINFO") == 0 {
		t.Errorf("no AUTHINFO sent")
	}
}
