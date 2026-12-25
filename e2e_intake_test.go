package main

// End-to-end tests of what NZBreX does with a wrong answer to ARTICLE.

import (
	gotesting "testing"

	"github.com/go-while/nntp-testkit/fakeserver"
	"github.com/go-while/nntp-testkit/yenc"
)

// a answers ARTICLE for the part missing on b with something that is not the
// article. NZBreX ends normally and posts nothing to b.
func TestE2EWrongAnswerIsNotPosted(t *gotesting.T) {
	files := []e2eFile{e2eMakeFile("small.bin", yenc.Random, 30_000, 10_000, 3, yenc.Options{})}
	missing := files[0].ids[1]
	for _, c := range []struct {
		name  string
		reply []string
	}{
		{"empty reply", []string{"220 0 <" + missing + ">", "."}},
		{"no body", append(append([]string{"220 0 <" + missing + ">", "Message-ID: <" + missing + ">"}, files[0].article(1, nil).Headers...), "", ".")},
		{"another article", append(append([]string{"220 0 <" + missing + ">", "Message-ID: <other@nzbrex.e2e>"}, files[0].article(1, nil).Headers...), "", "hello world", ".")},
	} {
		t.Run(c.name, func(t *gotesting.T) {
			srvA := fakeserver.New(t, fakeserver.Options{Store: e2eStore(files, nil), StoreOpts: fakeserver.StoreOptions{ReaderOnly: true},
				Faults: fakeserver.Faults{Override: map[string][]string{"ARTICLE": c.reply}}})
			stB := e2eStore(files, func(id string) bool { return id == missing })
			srvB := fakeserver.New(t, fakeserver.Options{Store: stB})
			out := e2eRun(t, t.TempDir(), []e2eProvider{e2eProv("a", srvA, false), e2eProv("b", srvB, true)}, files)
			if srvA.Count("ARTICLE") == 0 {
				t.Fatalf("a was never asked for the article\n%s", e2eTail([]byte(out)))
			}
			for _, p := range stB.Posted() {
				t.Errorf("b got %s with %d body lines, want no post\n%s", p.MessageID, len(p.Body), e2eTail([]byte(out)))
			}
		})
	}
}
