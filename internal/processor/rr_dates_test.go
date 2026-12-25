package processor

import (
	"strings"
	"testing"
	"time"
)

// A peer or an archive can send a Date header as long as the article limit allows. Reading
// it must not search the whole value again for every zone or number in it.
func TestRRDatesLongValue(t *testing.T) {
	h := TestIntakeDLHelper{t}

	var got time.Time
	var ok bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		got, ok = ParseNNTPDateStrict("Mon, 1 Jan 2024 10:00:00" + strings.Repeat(" UT+1", 40000))
	}()
	h.waitClosed(done, "200 KB of zones")
	if want := time.Date(2024, 1, 1, 9, 0, 0, 0, time.UTC); !ok || !got.Equal(want) {
		t.Errorf("200 KB of zones = %v, %v; want %v, true", got, ok, want)
	}

	// no year: every "25" is checked against the ":25 " at the end of the value
	done = make(chan struct{})
	go func() {
		defer close(done)
		got, ok = bruteForceDateParseOK("Jan 5 ::::::::" + strings.Repeat(" 25", 350000) + " :25 x")
	}()
	h.waitClosed(done, "1 MB of numbers")
	if ok {
		t.Errorf("1 MB of numbers = %v, true; want no date", got)
	}
}

func TestRRDatesZoneForms(t *testing.T) {
	for in, want := range map[string]string{
		"1 Jun 2004 06:02:22 EST":                "1 Jun 2004 06:02:22 -0500",
		"1 Jun 2004 06:02:22 GMT+1":              "1 Jun 2004 06:02:22 +0100",
		"1 Jun 2004 06:02:22 utc + 02":           "1 Jun 2004 06:02:22 +0200",
		"1 Jun 2004 06:02:22 GMT+5:30":           "1 Jun 2004 06:02:22 +0530",
		"1 Jun 2004 06:02:22BST-1":               "1 Jun 2004 06:02:22 -0100",
		"1 Jun 2004 06:02:22 GMT BST+1":          "1 Jun 2004 06:02:22 +0100",
		"1 Jun 2004 06:02:22 GMT EST BST+1":      "1 Jun 2004 06:02:22 +0100",
		"1 Jun 2004 06:02:22 UT+1 UT+2":          "1 Jun 2004 06:02:22 +0200",
		"1 Jun 2004 06:02:22 CET-1 +01:00":       "1 Jun 2004 06:02:22 +0100",
		"GMT+1 1 Jun 2004 06:02:22":              "+0100 1 Jun 2004 06:02:22",
		"Tue, 1 Jun 2004 06:02:22 GMT+2 (x) EST": "Tue, 1 Jun 2004 06:02:22 +0200 (x) -0500",
	} {
		if got := normalizeDateString(in); got != want {
			t.Errorf("normalizeDateString(%q) = %q, want %q", in, got, want)
		}
	}
}
