package main

import (
	"flag"
	gotesting "testing" // Workers.go declares a const named testing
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
