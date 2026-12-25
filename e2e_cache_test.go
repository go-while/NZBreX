package main

// End-to-end tests: articles that an earlier run left in the cache.

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	gotesting "testing"

	"github.com/go-while/nntp-testkit/fakeserver"
	"github.com/go-while/nntp-testkit/yenc"
)

// e2eSource is a server that takes no posts and has the parts skip returns false for.
func e2eSource(t *gotesting.T, files []e2eFile, skip func(id string) bool) *fakeserver.Server {
	return fakeserver.New(t, fakeserver.Options{Store: e2eStore(files, skip), StoreOpts: fakeserver.StoreOptions{ReaderOnly: true}})
}

// e2eFillCache downloads the parts skip returns false for into the cache of dir. It
// returns a function that gives the cache file of a message-id.
func e2eFillCache(t *gotesting.T, dir string, files []e2eFile, skip func(id string) bool) func(id string) string {
	t.Helper()
	e2eRun(t, dir, []e2eProvider{e2eProv("a", e2eSource(t, files, skip), false)}, files, "-dlall")
	return func(id string) string {
		got, _ := filepath.Glob(filepath.Join(dir, "cache", "*", fmt.Sprintf("%x.art", sha256.Sum256([]byte("<"+id+">")))))
		if len(got) != 1 {
			t.Fatalf("cache files of %s: %v, want one", id, got)
		}
		return got[0]
	}
}

// e2eCacheText is part i of f as a cache file, with another message-id or body.
func e2eCacheText(f e2eFile, i int, id string, body []string) string {
	return strings.Join(slices.Concat([]string{"Message-ID: <" + id + ">"}, f.article(i, nil).Headers, []string{""}, body, []string{""}), "\n")
}

// A cache file that is not the intact article is not posted to b: it is removed, and
// the article comes from a.
func TestE2EDamagedCacheFile(t *gotesting.T) {
	f := e2eMakeFile("small.bin", yenc.Random, 30_000, 10_000, 3, yenc.Options{})
	files, id := []e2eFile{f}, f.ids[1]
	badCRC := yenc.EncodeParts(f.name, f.data, 10_000, yenc.Options{BadCRC: true})[1]
	for _, c := range []struct{ name, text, arg string }{
		{"bad crc", e2eCacheText(f, 1, id, badCRC), "-crc32"},
		{"another article", e2eCacheText(f, 1, "other@nzbrex.e2e", f.parts[1]), "-crc32=false"},
		{"no body", e2eCacheText(f, 1, id, nil), "-crc32=false"},
		{"empty file", "", "-crc32=false"},
	} {
		t.Run(c.name, func(t *gotesting.T) {
			dir := t.TempDir()
			path := e2eFillCache(t, dir, files, nil)(id)
			if err := os.WriteFile(path, []byte(c.text), 0o644); err != nil {
				t.Fatal(err)
			}
			stB := e2eStore(files, func(s string) bool { return s == id })
			srvB := fakeserver.New(t, fakeserver.Options{Store: stB})
			out := e2eRun(t, dir, []e2eProvider{e2eProv("a", e2eSource(t, files, nil), false), e2eProv("b", srvB, true)}, files, c.arg)
			if p := stB.Posted(); len(p) != 1 || p[0].MessageID != "<"+id+">" || !slices.Equal(p[0].Body, f.parts[1]) {
				t.Errorf("b got %d posts, want the intact article\n%s", len(p), e2eTail([]byte(out)))
			}
			if got, _ := os.ReadFile(path); string(got) == c.text {
				t.Errorf("the damaged file is still in the cache\n%s", e2eTail([]byte(out)))
			}
		})
	}
}

// A short text whose removed headers were most of its size is no damaged copy.
func TestCachedShortText(t *gotesting.T) {
	yencModesSetup(t) // with -crc32
	name := "nzb"
	c := &Cache{cachedir: t.TempDir()}
	item := testItem("<a@b>")
	item.hashedId, item.nzbhashname, item.segment.Bytes = "a", &name, 900
	path := filepath.Join(c.cachedir, name, "a.art")
	if err := os.Mkdir(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("Message-ID: <a@b>\nSubject: s\n\nshort\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if n := c.CacheReader(item); n == 0 || !FileExists(path) {
		t.Errorf("read %d bytes, the file is there: %t", n, FileExists(path))
	}
}

// -yencout -yencmerge also gives the files whose articles were cached without it.
func TestE2EYencOutFromCache(t *gotesting.T) {
	files := e2eFiles()
	merge := func(args ...string) []string { return append(args, "-crc32", "-yencout", "-yencmerge") }
	for _, c := range []struct {
		name, notCached string
		args            []string
	}{
		{"all cached", "", merge("-dlall", "-yenctest", "1")},
		{"one not cached", files[0].ids[1], merge("-dlall", "-yenctest", "2")},
		{"few mem slots", "", merge("-mem", "2", "-yenctest", "3")},
		{"twice", "", merge("-dlall", "-yencdelparts")},
	} {
		t.Run(c.name, func(t *gotesting.T) {
			dir := t.TempDir()
			e2eFillCache(t, dir, files, func(id string) bool { return id == c.notCached })
			srv := e2eSource(t, files, nil)
			provs := []e2eProvider{e2eProv("a", srv, false)}
			out := e2eRun(t, dir, provs, files, c.args...)
			e2eCheckMerged(t, dir, files, out)
			if n := srv.Count("ARTICLE"); n > 1 || (n == 1) != (c.notCached != "") {
				t.Errorf("%d downloads, want only what is not in the cache", n)
			}
			if c.name == "twice" { // the files are there: nothing is decoded again
				e2eRun(t, dir, provs, files, c.args...)
				if parts, _ := filepath.Glob(filepath.Join(dir, "cache", "*", "yenc", "*.bin.*")); len(parts) > 0 {
					t.Errorf("parts written again: %v", parts)
				}
			}
		})
	}
	t.Run("plain text", func(t *gotesting.T) { // nothing to decode: the run ends
		dir := t.TempDir()
		plain := []e2eFile{{name: "plain.txt", parts: [][]string{{"hello world", ".", "..x"}}, ids: []string{"plain@nzbrex.e2e"}}}
		e2eFillCache(t, dir, plain, nil)
		e2eRun(t, dir, []e2eProvider{e2eProv("a", e2eSource(t, plain, nil), false)}, plain, "-dlall", "-crc32", "-yencout")
	})
}

// Articles that no provider has any more are still uploaded, and decoded, from the cache.
func TestE2ECachedArticleWithoutSource(t *gotesting.T) {
	f := e2eMakeFile("small.bin", yenc.Random, 6000, 1000, 3, yenc.Options{})
	files, id := []e2eFile{f}, f.ids[1]
	gone := func(string) bool { return true }
	for _, c := range []struct {
		name  string
		posts int // articles stored on b
	}{{"uploaded", 6}, {"one damaged", 5}, {"refused", 0}} {
		t.Run(c.name, func(t *gotesting.T) {
			dir := t.TempDir()
			path := e2eFillCache(t, dir, files, nil)(id)
			opts := fakeserver.Options{Store: e2eStore(files, gone)}
			switch c.name {
			case "one damaged":
				if err := os.WriteFile(path, []byte(e2eCacheText(f, 1, id, f.parts[1][:3])), 0o644); err != nil {
					t.Fatal(err)
				}
			case "refused":
				opts.Faults.Override = map[string][]string{"POST": {"440 posting not permitted"}}
			}
			srvB := fakeserver.New(t, opts)
			out := e2eRun(t, dir, []e2eProvider{e2eProv("a", e2eSource(t, files, gone), false), e2eProv("b", srvB, true)}, files, "-crc32", "-mem", "2")
			posted := opts.Store.Posted()
			if len(posted) != c.posts || srvB.Count("POST") < max(c.posts, 5) {
				t.Errorf("b got %d articles in %d POST commands, want %d\n%s", len(posted), srvB.Count("POST"), c.posts, e2eTail([]byte(out)))
			}
			for _, p := range posted {
				if i := slices.Index(f.ids, strings.Trim(p.MessageID, "<>")); i < 0 || !slices.Equal(p.Body, f.parts[i]) {
					t.Errorf("%s was not posted as it was cached", p.MessageID)
				}
			}
		})
	}
	t.Run("yencout", func(t *gotesting.T) {
		dir := t.TempDir()
		e2eFillCache(t, dir, files, nil)
		out := e2eRun(t, dir, []e2eProvider{e2eProv("a", e2eSource(t, files, gone), false)}, files, "-dlall", "-crc32", "-yencout", "-yencmerge")
		e2eCheckMerged(t, dir, files, out)
	})
}
