package yenc

import (
	"runtime"
	"testing"
)

// The total= field comes from the article: it must not decide how much memory
// the decoder allocates.
func TestDecodeHugeTotal(t *testing.T) {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	d := NewDecoder(nil, []byte("=ybegin part=1 total=2000000 line=128 size=1 name=x\r\n"), nil, 1)
	if _, _, err := d.Decode(); err == nil {
		t.Error("article without a body: no error")
	}
	runtime.ReadMemStats(&after)
	if n := after.TotalAlloc - before.TotalAlloc; n > 1<<20 {
		t.Errorf("decoding a header line allocated %d bytes, want less than 1 MB", n)
	}
}
