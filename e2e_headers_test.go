package main

// End-to-end test of the headers NZBreX sends.

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	gotesting "testing"
	"time"

	"github.com/go-while/nntp-testkit/fakeserver"
	"github.com/go-while/nntp-testkit/yenc"
)

// The part missing on b is in the cache since 2024: b gets it with today's Date.
func TestE2ECachedArticleGetsNewDate(t *gotesting.T) {
	files := []e2eFile{e2eMakeFile("small.bin", yenc.Random, 30_000, 10_000, 3, yenc.Options{})}
	missing := files[0].ids[1]
	srvA := fakeserver.New(t, fakeserver.Options{Store: e2eStore(files, nil), StoreOpts: fakeserver.StoreOptions{ReaderOnly: true}})
	stB := e2eStore(files, func(id string) bool { return id == missing })
	srvB := fakeserver.New(t, fakeserver.Options{Store: stB})

	dir := t.TempDir()
	cached := filepath.Join(dir, "cache", fmt.Sprintf("%x", sha256.Sum256([]byte("job.nzb"))))
	if err := os.MkdirAll(cached, 0o755); err != nil {
		t.Fatal(err)
	}
	art := append(files[0].article(1, nil).Headers, "Message-ID: <"+missing+">", "Date: Mon, 01 Jan 2024 00:00:00 +0000", "Path: not-for-mail", "")
	art = append(art, files[0].parts[1]...)
	name := fmt.Sprintf("%x.art", sha256.Sum256([]byte("<"+missing+">")))
	if err := os.WriteFile(filepath.Join(cached, name), []byte(strings.Join(art, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := e2eRun(t, dir, []e2eProvider{e2eProv("a", srvA, false), e2eProv("b", srvB, true)}, files)

	posted := stB.Posted()
	if n := srvA.Count("ARTICLE"); n != 0 || len(posted) != 1 {
		t.Fatalf("%d downloads, %d posts to b; want 0 and 1\n%s", n, len(posted), e2eTail([]byte(out)))
	}
	var dates []string
	for _, h := range posted[0].Headers {
		if d, ok := strings.CutPrefix(h, "Date: "); ok {
			dates = append(dates, d)
		}
	}
	if len(dates) != 1 {
		t.Fatalf("Date headers %q, want one", dates)
	}
	if d, err := time.Parse(time.RFC1123Z, dates[0]); err != nil || time.Since(d) > 10*time.Minute {
		t.Errorf("b got Date %q (err %v), want the time of the upload", dates[0], err)
	}
}
