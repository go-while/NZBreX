package main

// End-to-end tests for the files that -yencout -yencmerge write.

import (
	"bytes"
	"os"
	"path/filepath"
	"syscall"
	gotesting "testing"
	"time"

	"github.com/go-while/nntp-testkit/fakeserver"
	"github.com/go-while/nntp-testkit/yenc"
)

// e2eSameName returns two different files, posted under the same name.
func e2eSameName() []e2eFile {
	files := []e2eFile{
		e2eMakeFile("x.bin", yenc.Random, 250_000, 100_000, 1, yenc.Options{}),
		e2eMakeFile("x.bin", yenc.Random, 250_000, 100_000, 2, yenc.Options{}),
	}
	for i := range files[1].ids {
		files[1].ids[i] = "other-" + files[1].ids[i]
	}
	return files
}

// A run stopped before all parts are there leaves no file with the final name, which
// would keep the next run from writing the complete one.
func TestE2EStoppedRunDoesNotMerge(t *gotesting.T) {
	files := e2eFiles()
	reader := fakeserver.StoreOptions{ReaderOnly: true}
	slow := fakeserver.New(t, fakeserver.Options{Store: e2eStore(files, nil), StoreOpts: reader,
		Faults: fakeserver.Faults{Delay: map[string]time.Duration{"ARTICLE": 2 * time.Second}}})
	dir := t.TempDir()
	e2eWriteNZB(t, filepath.Join(dir, "job.nzb"), files)
	merge := []string{"-dlall", "-crc32", "-yencout", "-yencmerge"}
	cmd := e2eCmd(t, dir, []e2eProvider{e2eProv("a", slow, false)},
		append([]string{"-nzbdir", dir, "-dirrefresh", "1", "-cd", "cache"}, merge...)...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	glob := func(name string) []string {
		got, _ := filepath.Glob(filepath.Join(dir, "cache", "*", "yenc", name))
		return got
	}
	for end := time.Now().Add(60 * time.Second); len(glob("*.bin.*[0-9]")) == 0 && time.Now().Before(end); {
		time.Sleep(50 * time.Millisecond)
	}
	stopped := len(glob("*.bin.*[0-9]"))
	cmd.Process.Signal(syscall.SIGTERM)
	cmd.Wait()
	if stopped == 0 || stopped == e2eSegments(files) {
		t.Fatalf("stopped with %d parts, nothing tested\n%s", stopped, e2eTail(out.Bytes()))
	}
	if got := glob("*.bin"); len(got) > 0 {
		t.Errorf("the stopped run merged %v\n%s", got, e2eTail(out.Bytes()))
	}
	srv := fakeserver.New(t, fakeserver.Options{Store: e2eStore(files, nil), StoreOpts: reader})
	e2eCheckMerged(t, dir, files, e2eRun(t, dir, []e2eProvider{e2eProv("a", srv, false)}, files, merge...))
}

// Two files with the same name in one NZB become two files.
func TestE2EMergeSameName(t *gotesting.T) {
	files := e2eSameName()
	srv := fakeserver.New(t, fakeserver.Options{Store: e2eStore(files, nil), StoreOpts: fakeserver.StoreOptions{ReaderOnly: true}})
	dir := t.TempDir()
	out := e2eRun(t, dir, []e2eProvider{e2eProv("a", srv, false)}, files, "-dlall", "-crc32", "-yencout", "-yencmerge")
	files[1].name = "2-x.bin"
	e2eCheckMerged(t, dir, files, out)
}

// A file named like a part of another one: both are merged.
func TestE2EMergeNamedLikeAPart(t *gotesting.T) {
	files := e2eSameName()
	files[1].name = "x.bin.2" // the parts of x.bin: x.bin.1, x.bin.2, x.bin.3
	srv := fakeserver.New(t, fakeserver.Options{Store: e2eStore(files, nil), StoreOpts: fakeserver.StoreOptions{ReaderOnly: true}})
	dir := t.TempDir()
	out := e2eRun(t, dir, []e2eProvider{e2eProv("a", srv, false)}, files, "-dlall", "-crc32", "-yencout", "-yencmerge")
	files[1].name = "2-x.bin.2"
	e2eCheckMerged(t, dir, files, out)
}

// Another NZB with the same name and the same file name in it gets its own file, not
// the parts of the first one.
func TestE2EMergeSameNZBName(t *gotesting.T) {
	files := e2eSameName()
	srv := fakeserver.New(t, fakeserver.Options{Store: e2eStore(files, nil), StoreOpts: fakeserver.StoreOptions{ReaderOnly: true}})
	dir := t.TempDir()
	for i := range files {
		out := e2eRun(t, dir, []e2eProvider{e2eProv("a", srv, false)}, files[i:i+1], "-dlall", "-crc32", "-yencout", "-yencmerge")
		e2eCheckMerged(t, dir, files[i:i+1], out)
		merged, _ := filepath.Glob(filepath.Join(dir, "cache", "*", "yenc", "x.bin"))
		for _, m := range merged { // the user takes it away
			os.Remove(m)
		}
	}
}
