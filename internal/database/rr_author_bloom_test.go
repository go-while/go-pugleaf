package database

import (
	"fmt"
	"testing"
)

// TestRRAuthorBloomSmallGroupGrows: the filter of a group converted with one author still says
// no to addresses that never posted there after 30 more authors came.
func TestRRAuthorBloomSmallGroupGrows(t *testing.T) {
	b := NewAuthorBloom()
	b.SetGroup("rr.small", 1, []string{"author0@example.org"}, DefaultAuthorBloomBitsPerKey)
	var more []string
	for i := 1; i <= 30; i++ {
		more = append(more, fmt.Sprintf("author%d@example.org", i))
	}
	b.AddKeys("rr.small", more, 31)
	maybe := 0
	for i := 0; i < 100; i++ {
		maybe += len(b.Candidates(fmt.Sprintf("stranger%d@example.net", i)))
	}
	if maybe != 0 {
		t.Errorf("the filter says maybe to %d of 100 addresses that are not in the group", maybe)
	}
	if len(b.Candidates("author30@example.org")) != 1 {
		t.Error("an author of the group is not found")
	}
}
