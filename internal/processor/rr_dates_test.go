package processor

import (
	"strings"
	"testing"
	"time"
)

// A peer or an archive can send a Date header as long as the article limit allows. Reading
// it must not search the whole value again for every zone in it.
func TestRRDatesLongValue(t *testing.T) {
	var got time.Time
	var ok bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		got, ok = ParseNNTPDateStrict("Mon, 1 Jan 2024 10:00:00" + strings.Repeat(" UT+1", 20000))
	}()
	TestIntakeDLHelper{t}.waitClosed(done, "100 KB of zones")
	if want := time.Date(2024, 1, 1, 9, 0, 0, 0, time.UTC); !ok || !got.Equal(want) {
		t.Errorf("100 KB of zones = %v, %v; want %v, true", got, ok, want)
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

// A Date value from an archive can hold bytes that are not UTF-8. Before a spelled-out zone name
// they made the parser cut outside the value and panic, which ends the fetcher or the importer.
func TestRRDatesLongZoneBehindRawBytes(t *testing.T) {
	for in, want := range map[string]string{
		"1 M\xe4r 2004 10:00:00 Eastern Standard Time":       "1 M\xe4r 2004 10:00:00 -0500",
		"\xe4\xf6 1 Jun 2004 10:00:00 pacific daylight TIME": "\xe4\xf6 1 Jun 2004 10:00:00 -0700",
		"1 Jun 2004 10:00:00 Mountain Standard Time (x)":     "1 Jun 2004 10:00:00 -0700 (x)",
	} {
		if got := normalizeDateString(in); got != want {
			t.Errorf("normalizeDateString(%q) = %q, want %q", in, got, want)
		}
	}
}
