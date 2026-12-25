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

// e2eReader is a server that takes no posts and has the parts skip returns false for.
func e2eReader(t *gotesting.T, files []e2eFile, skip func(id string) bool) *fakeserver.Server {
	return fakeserver.New(t, fakeserver.Options{Store: e2eStore(files, skip), StoreOpts: fakeserver.StoreOptions{ReaderOnly: true}})
}

// e2eFillCache downloads the parts skip returns false for into the cache of dir. It
// returns a function that gives the cache file of a message-id.
func e2eFillCache(t *gotesting.T, dir string, files []e2eFile, skip func(id string) bool) func(id string) string {
	t.Helper()
	e2eRun(t, dir, []e2eProvider{e2eProv("a", e2eReader(t, files, skip), false)}, files, "-dlall")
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
			out := e2eRun(t, dir, []e2eProvider{e2eProv("a", e2eReader(t, files, nil), false), e2eProv("b", srvB, true)}, files, c.arg)
			if p := stB.Posted(); len(p) != 1 || p[0].MessageID != "<"+id+">" || !slices.Equal(p[0].Body, f.parts[1]) {
				t.Errorf("b got %d posts, want the intact article\n%s", len(p), e2eTail([]byte(out)))
			}
			if got, _ := os.ReadFile(path); string(got) == c.text {
				t.Errorf("the damaged file is still in the cache\n%s", e2eTail([]byte(out)))
			}
		})
	}
}
