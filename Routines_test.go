package main

import gotesting "testing"

// IsSegmentStupid counts providers, not list lengths: a provider in both
// missingOn and ignoreDlOn (bad CRC, 451) used to count twice, so a part that
// another provider still had was given up (found by TestE2EBadCopyFallsBack).
func TestIsSegmentStupid(t *gotesting.T) {
	s := &SESSION{providerList: []*Provider{{Name: "a"}, {Name: "b"}}}
	set := func(ids ...int) map[int]bool {
		m := map[int]bool{}
		for _, id := range ids {
			m[id] = true
		}
		return m
	}
	for _, c := range []struct {
		name                         string
		available, missing, ignoreDl map[int]bool
		dead                         bool
	}{
		{"bad crc on a, b has it", set(1), set(0), set(0), false},
		{"451 on a, b has it", set(1), set(0), set(0), false},
		{"bad crc on a and b", set(), set(0, 1), set(0, 1), true},
		{"missing everywhere", set(), set(0, 1), set(), true},
		{"a missing, b not checked yet", set(), set(0), set(), false},
		{"a missing, b ignored (check failed)", set(), set(0), set(1), true},
		{"available on both", set(0, 1), set(), set(), false},
		{"available on a but ignored, b missing", set(0), set(1), set(0), true},
	} {
		item := testItem(c.name)
		item.availableOn, item.missingOn, item.ignoreDlOn = c.available, c.missing, c.ignoreDl
		if got := s.IsSegmentStupid(item, true); got != c.dead {
			t.Errorf("%s: dead=%t, want %t", c.name, got, c.dead)
		}
	}
}
