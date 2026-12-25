package main

import (
	"os"
	"path/filepath"
	"regexp"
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
