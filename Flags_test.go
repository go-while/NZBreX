package main

import (
	"flag"
	"math"
	"os"
	gotesting "testing" // Workers.go declares a const named testing
	"time"
)

// A boolean flag takes no separate value: the flag package stops there and drops the rest.
func TestLeftoverArgsError(t *gotesting.T) {
	for _, c := range []struct {
		args []string
		ok   bool
	}{
		{[]string{"-verbose=false", "-checkonly", "-nzb", "a.nzb"}, true},
		{[]string{}, true},
		{[]string{"-verbose", "false", "-checkonly"}, false},
		{[]string{"-nzb", "a.nzb", "-checkonly", "false"}, false},
		{[]string{"-checkonly", "", "-nzb", "a.nzb"}, false}, // an empty "$VAR" in a script
	} {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		fs.Bool("verbose", true, "")
		fs.Bool("checkonly", false, "")
		fs.String("nzb", "", "")
		if err := fs.Parse(c.args); err != nil {
			t.Fatalf("%q: %v", c.args, err)
		}
		if err := leftoverArgsError(fs.Args()); (err == nil) != c.ok {
			t.Errorf("%q: err=%v, want ok=%v", c.args, err, c.ok)
		}
	}
}

// Without -crc32 nothing is decoded: -yencout and -yencmerge used to be switched off silently.
func TestYencOutputNeedsCrc32(t *gotesting.T) {
	for _, c := range []struct {
		opt CFG
		ok  bool
	}{
		{CFG{}, true},
		{CFG{YencCRC: true, YencWrite: true, YencMerge: true}, true},
		{CFG{YencWrite: true}, false},
		{CFG{YencMerge: true}, false},
	} {
		if err := yencOutputError(&c.opt); (err == nil) != c.ok {
			t.Errorf("crc32=%t yencout=%t yencmerge=%t: err=%v, want ok=%v", c.opt.YencCRC, c.opt.YencWrite, c.opt.YencMerge, err, c.ok)
		}
	}
}

// maxconns 0 means no limit: a field that is not a number must not become 0.
func TestParseProxyMaxConns(t *gotesting.T) {
	for _, c := range []struct {
		in   string
		want int
		ok   bool
	}{
		{"4", 4, true}, {" 4 ", 4, true}, {"0", 0, true},
		{"4x", 0, false}, {"", 0, false}, {" ", 0, false}, {"-1", 0, false},
	} {
		if got, err := parseProxyMaxConns(c.in); got != c.want || (err == nil) != c.ok {
			t.Errorf("%q: got %d, err=%v; want %d, ok=%v", c.in, got, err, c.want, c.ok)
		}
	}
}

// -testrapidyenc must not pass when it tested nothing or missed a bad CRC.
func TestRapidyencFilesTestReportsFailures(t *gotesting.T) {
	if errs := rapidyencDecoderFilesTest(); len(errs) != 0 {
		t.Fatalf("in the source tree: %v", errs)
	}
	good, err := os.ReadFile("yenc/singlepart_test.yenc")
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	if errs := rapidyencDecoderFilesTest(); len(errs) != 4 {
		t.Errorf("without the 4 test files: want 4 errors, got %v", errs)
	}
	if err := os.Mkdir("yenc", 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"singlepart_test", "multipart_test", "singlepart_test_badcrc", "multipart_test_badcrc"} {
		if err := os.WriteFile("yenc/"+name+".yenc", good, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if errs := rapidyencDecoderFilesTest(); len(errs) != 2 {
		t.Errorf("both _badcrc files decode without an error: want 2 errors, got %v", errs)
	}
}

// time.NewTicker panics when the interval overflows to a value <= 0.
func TestClampPrintStats(t *gotesting.T) {
	for _, n := range []int64{-1, 0, 5, 86400} {
		if got := clampPrintStats(n); got != n {
			t.Errorf("%d became %d", n, got)
		}
	}
	for _, n := range []int64{9999999999, math.MaxInt64} {
		if got := time.Second * time.Duration(clampPrintStats(n)); got < 24*time.Hour {
			t.Errorf("%d: interval %v", n, got)
		}
	}
}
