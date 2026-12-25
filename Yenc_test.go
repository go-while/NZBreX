package main

import (
	"maps"
	"os"
	"path/filepath"
	gotesting "testing"

	"github.com/javi11/nzbparser"
)

// yencMergeDir runs YencMerge for one file of an NZB that lists the part numbers nums, and returns
// what is in the yEnc folder afterwards (name: content). before is in it at the start: "x.1" is
// part 1 of file "x". change may change the file as the NZB lists it.
func yencMergeDir(t *gotesting.T, name string, nums []int, before map[string]string, change func(*nzbparser.NzbFile)) map[string]string {
	t.Helper()
	testCfg()
	oldOpt, oldCache, oldON, oldChan := *cfg.opt, cache, cacheON, core_chan
	t.Cleanup(func() { *cfg.opt, cache, cacheON, core_chan = oldOpt, oldCache, oldON, oldChan })
	cfg.opt.YencMerge, cfg.opt.Cachedir = true, t.TempDir()
	cache, cacheON, core_chan = &Cache{cachedir: cfg.opt.Cachedir}, true, make(chan struct{}, 1)
	core_chan <- struct{}{}

	s := &SESSION{nzbHashedname: "nzb", D: "1"}
	file := &nzbparser.NzbFile{Filename: name}
	for _, n := range nums {
		file.Segments = append(file.Segments, nzbparser.NzbSegment{Number: n, Bytes: 5})
	}
	for i := range file.Segments {
		s.segmentList = append(s.segmentList, &segmentChanItem{s: s, file: file, segment: &file.Segments[i], nzbhashname: &s.nzbHashedname})
	}
	if change != nil {
		change(file)
	}
	_, _, dir, _, _ := cache.GetYenc(s.segmentList[0])
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for n, data := range before {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var result string
	s.YencMerge(&result)
	<-core_chan // the merge goroutine gives its slot back after YencMerge has returned
	got := make(map[string]string)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		got[e.Name()] = string(data)
	}
	return got
}

// With a part missing no file is written, padded or not, and -yencdelparts keeps the parts.
func TestYencMergeMissingPart(t *gotesting.T) {
	parts := map[string]string{"x.bin.1": "aa", "x.bin.3": "cc"}
	delParts := func(*nzbparser.NzbFile) { cfg.opt.YencDelParts = true }
	if got := yencMergeDir(t, "x.bin", []int{1, 2, 3}, parts, delParts); !maps.Equal(got, parts) {
		t.Errorf("part 2 missing: got %q, want only the parts", got)
	}
	parts["x.bin.2"] = "bb"
	if got := yencMergeDir(t, "x.bin", []int{1, 2, 3}, parts, delParts); !maps.Equal(got, map[string]string{"x.bin": "aabbcc"}) {
		t.Errorf("all parts there: got %q, want only x.bin", got)
	}
}

// A .tmp left by an earlier merge is not part of the file, and none is left behind.
func TestYencMergeOldTmp(t *gotesting.T) {
	got := yencMergeDir(t, "x.bin", []int{1, 2}, map[string]string{"x.bin.1": "aa", "x.bin.2": "bb", "x.bin.tmp": "old"}, nil)
	if want := map[string]string{"x.bin.1": "aa", "x.bin.2": "bb", "x.bin": "aabb"}; !maps.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	parts := map[string]string{"x.par2.1": "aa", "x.par2.3": "cc"}
	if got := yencMergeDir(t, "x.par2", []int{1, 2, 3}, parts, nil); !maps.Equal(got, parts) {
		t.Errorf("par2 with a missing part: got %q, want only the parts", got)
	}
}

// Parts without an item are missing too: the NZB leaves the number out, or its message-id is invalid.
func TestYencMergeUnlistedPart(t *gotesting.T) {
	parts := map[string]string{"x.bin.1": "aa", "x.bin.3": "cc"}
	if got := yencMergeDir(t, "x.bin", []int{1, 3}, parts, nil); !maps.Equal(got, parts) {
		t.Errorf("part 2 not listed: got %q, want only the parts", got)
	}
	delete(parts, "x.bin.3")
	skipped := func(f *nzbparser.NzbFile) { f.Segments = append(f.Segments, nzbparser.NzbSegment{Number: 2}) }
	if got := yencMergeDir(t, "x.bin", []int{1}, parts, skipped); !maps.Equal(got, parts) {
		t.Errorf("last part skipped: got %q, want only the parts", got)
	}
	// numbered from 0, and a subject that counts something else: nothing is missing
	total := func(f *nzbparser.NzbFile) { f.TotalSegments = 20 }
	if got := yencMergeDir(t, "x.bin", []int{0, 1}, map[string]string{"x.bin.0": "aa", "x.bin.1": "bb"}, total); got["x.bin"] != "aabb" {
		t.Errorf("numbered from 0: got %q, want x.bin", got)
	}
}

// Two articles for the same part share the part file: it is merged once, and written through one .tmp each.
func TestYencMergeRepeatedPart(t *gotesting.T) {
	got := yencMergeDir(t, "x.bin", []int{1, 1, 2}, map[string]string{"x.bin.1": "aa", "x.bin.2": "bb"}, nil)
	if got["x.bin"] != "aabb" {
		t.Errorf("got %q, want x.bin with each part once", got)
	}
	item := &segmentChanItem{s: &SESSION{D: "1"}, file: &nzbparser.NzbFile{Filename: "x.bin"}, segment: &nzbparser.NzbSegment{Number: 1}, nzbhashname: new(string)}
	c := &Cache{}
	item.hashedId = SHA256str("<a>")
	_, _, _, _, tmpA := c.GetYenc(item)
	item.hashedId = SHA256str("<b>")
	if _, _, _, _, tmpB := c.GetYenc(item); tmpA == tmpB {
		t.Errorf("both articles are written through %q", tmpA)
	}
}

func TestYencNames(t *gotesting.T) {
	for _, c := range []struct {
		names []string
		free  bool // the last one
	}{
		{[]string{"x.bin", "y.bin"}, true},
		{[]string{"x.bin", "x.bin"}, false},
		{[]string{"X.bin", "x.BIN"}, false},
		{[]string{"x", "x.001"}, false},
		{[]string{"x.001", "x"}, false},
		{[]string{"x.001", "x.002", "x.001.par2"}, true}, // a split file
		{[]string{"x", "x.", "x.a1"}, true},
	} {
		names := make(yencNames)
		for i, name := range c.names {
			if want := c.free || i < len(c.names)-1; names.take(name) != want {
				t.Errorf("%v: %q free=%t, want %t", c.names, name, !want, want)
			}
		}
	}
}
