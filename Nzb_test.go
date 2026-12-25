package main

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	gotesting "testing" // Workers.go declares a const named testing

	"github.com/go-while/nntp-testkit/fakeserver"
)

// The bytes attribute of a segment went unchecked into make(): an absurd value
// ended the process in a panic.
func TestE2EAbsurdSegmentBytes(t *gotesting.T) {
	files := e2eFiles()
	srv := fakeserver.New(t, fakeserver.Options{Store: e2eStore(files, nil), StoreOpts: fakeserver.StoreOptions{ReaderOnly: true}})
	dir := t.TempDir()
	nzb := filepath.Join(dir, "absurd.nzb")
	e2eWriteNZB(t, nzb, files)
	data, err := os.ReadFile(nzb)
	if err != nil {
		t.Fatal(err)
	}
	sizes := []string{"1000000000000000", "-5", "9223372036854775807", "0"}
	i := 0
	out := regexp.MustCompile(`bytes="\d+"`).ReplaceAllStringFunc(string(data), func(string) string {
		i++
		return `bytes="` + sizes[(i-1)%len(sizes)] + `"`
	})
	if err := os.WriteFile(nzb, []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
	log := e2eRun(t, dir, []e2eProvider{e2eProv("a", srv, false)}, files,
		"-nzb", "absurd.nzb", "-dlall", "-crc32", "-yencout", "-yencmerge")
	e2eCheckMerged(t, dir, files, log)
}

// An NZB may have maxNzbSize bytes unpacked and not one more, however it is packed,
// and at most maxNzbSegments segments.
func TestLoadNzbFileSizeLimit(t *gotesting.T) {
	defer func(n int64) { maxNzbSize = n }(maxNzbSize)
	var gz, zp bytes.Buffer
	g := gzip.NewWriter(&gz)
	io.WriteString(g, testNZB)
	g.Close()
	z := zip.NewWriter(&zp)
	w, err := z.Create("a.nzb")
	if err != nil {
		t.Fatal(err)
	}
	io.WriteString(w, testNZB)
	z.Close()
	for name, data := range map[string]string{"a.nzb": testNZB, "a.nzb.gz": gz.String(), "a.zip": zp.String()} {
		path := writeFile(t, name, data)
		maxNzbSize = int64(len(testNZB))
		if nzb, err := loadNzbFile(path); err != nil || nzb.Segments != 2 {
			t.Errorf("%s at the limit: err %v, want 2 segments", name, err)
		}
		maxNzbSize--
		if _, err := loadNzbFile(path); err == nil || !strings.Contains(err.Error(), "too large") {
			t.Errorf("%s one byte over the limit: err %v, want too large", name, err)
		}
	}
	defer func(n int) { maxNzbSegments = n }(maxNzbSegments)
	maxNzbSize, maxNzbSegments = int64(len(testNZB)), 1
	if _, err := loadNzbFile(writeFile(t, "a.nzb", testNZB)); err == nil || !strings.Contains(err.Error(), "2 segments") {
		t.Errorf("one segment over the limit: err %v, want too large", err)
	}
}
