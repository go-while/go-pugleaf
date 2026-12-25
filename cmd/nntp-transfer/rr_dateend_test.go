package main

import "testing"

// TestRRDateEndWithoutTimeIsTheWholeDay: "-date-end 2024-12-31", as the help example reads,
// covers all of December 31 (it stopped at midnight, so that day was not sent and the group
// still counted as done for the range). An end with a time, and -date-beg, stay as given.
func TestRRDateEndWithoutTimeIsTheWholeDay(t *testing.T) {
	const layout = "2006-01-02 15:04:05"
	for in, want := range map[string]string{
		"2024-12-31":          "2024-12-31 23:59:59",
		"9999-12-31":          "9999-12-31 23:59:58",
		"2024-12-31T00:00:00": "2024-12-31 00:00:00",
		"2024-12-31 12:30:00": "2024-12-31 12:30:00",
	} {
		parsed, err := parseDateTime(in)
		if err != nil {
			t.Fatalf("parseDateTime(%q): %v", in, err)
		}
		if got := endOfDay(parsed, in).Format(layout); got != want {
			t.Errorf("-date-end %q ends at %s, want %s", in, got, want)
		}
	}
	beg, err := parseDateTime("2024-12-31")
	if err != nil || beg.Format(layout) != "2024-12-31 00:00:00" {
		t.Errorf("-date-beg 2024-12-31 starts at %s (err %v), want midnight", beg.Format(layout), err)
	}
}
