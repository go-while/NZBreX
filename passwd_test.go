package main

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	gotesting "testing"
	"time"
)

// Adding a name that was already in the file made the parser drop the name:
// neither the old nor the new password worked.
func TestAddingExistingUserReplacesPassword(t *gotesting.T) {
	file := filepath.Join(t.TempDir(), "webpasswd")
	writeWebUser(t, file, "webadmin0001", "secretpass01", 0)
	writeWebUser(t, file+".new.1.1", "webadmin0001", "secretpass02", 0)
	a, err := newWebAuth(file)
	if err != nil {
		t.Fatal(err)
	}
	if !a.check("webadmin0001", "secretpass02") || a.check("webadmin0001", "secretpass01") {
		t.Error("the new password must work and the old one must not")
	}
	// on a running server, and more than once
	writeWebUser(t, file+".new.2.1", "webadmin0001", "secretpass03", 0)
	writeWebUser(t, file+".new.3.1", "webadmin0001", "secretpass04", 0)
	if !a.check("webadmin0001", "secretpass04") || a.check("webadmin0001", "secretpass02") || a.check("webadmin0001", "secretpass03") {
		t.Error("the last password must work and the ones before must not")
	}
}

// A replaced line must not come back when the line that replaced it expires.
func TestExpiredUserLineReplacesEarlierOne(t *gotesting.T) {
	file := filepath.Join(t.TempDir(), "proxypasswd")
	writeWebUser(t, file, "proxyuser001", "secretpass01", time.Now().Add(time.Hour).Unix())
	writeWebUser(t, file, "proxyuser001", "secretpass02", time.Now().Add(-time.Hour).Unix())
	users, err := parsePasswdFile(file, passwdOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(users) != 0 {
		t.Error("the replaced line came back after the newer one expired")
	}
}

// The new line was glued to a last line without a line feed: the user was lost.
func TestMergeIntoFileWithoutFinalNewline(t *gotesting.T) {
	file := filepath.Join(t.TempDir(), "webpasswd")
	writeWebUser(t, file, "webadmin0001", "secretpass01", 0)
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, b[:len(b)-1], 0600); err != nil {
		t.Fatal(err)
	}
	writeWebUser(t, file+".new.1", "webadmin0002", "secretpass02", 0)
	mergeNewPasswdFiles(file)
	users, err := parsePasswdFile(file, passwdOpts{neverExpires: true})
	if err != nil {
		t.Fatal(err)
	}
	if users["webadmin0001"] == nil || users["webadmin0002"] == nil || len(users) != 2 {
		t.Errorf("users after the merge: %v, want both", users)
	}
}

// Logins at the same moment each imported the same .new file.
func TestParallelReloadsImportOnce(t *gotesting.T) {
	padding := []byte(strings.Repeat("# padding: the import takes long enough to overlap\n", 40000))
	for round := 0; round < 10; round++ {
		file := filepath.Join(t.TempDir(), "webpasswd")
		writeWebUser(t, file, "webadmin0001", "secretpass01", 0)
		a, err := newWebAuth(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file+".new.1", padding, 0600); err != nil {
			t.Fatal(err)
		}
		writeWebUser(t, file+".new.1", "webadmin0002", "secretpass02", 0)
		var wg sync.WaitGroup
		for i := 0; i < 16; i++ {
			wg.Go(a.reloadIfChanged)
		}
		wg.Wait()
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if n := strings.Count(string(b), "webadmin0002|"); n != 1 {
			t.Fatalf("round %d: the new user is in the file %d times, want once", round, n)
		}
	}
}

// A .new file seen between its creation and the write was removed: the user was lost.
func TestMergeLeavesUnwrittenFile(t *gotesting.T) {
	file := filepath.Join(t.TempDir(), "webpasswd")
	writeWebUser(t, file, "webadmin0001", "secretpass01", 0)
	if err := os.WriteFile(file+".new.1", nil, 0600); err != nil {
		t.Fatal(err)
	}
	mergeNewPasswdFiles(file)
	if _, err := os.Stat(file + ".new.1"); err != nil {
		t.Errorf("the empty .new file is gone: %v", err)
	}
}
