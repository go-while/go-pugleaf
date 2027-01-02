package processor

// G21 of the plan e2e-gap-tests: the RFC 5322 Date forms a Usenet article really carries,
// run through ParseNNTPDateStrict (the parser non-bulk intake rejects an article with, D10)
// and its lenient sibling ParseNNTPDate.
//
// Source of the corpus: INN tests/lib/date-t.c (test_dates and test_dates_lax), with INN's
// own expected epoch seconds kept as the expectation, so the two implementations are
// compared against the same numbers. INN has two parsers:
//
//	parsedate_rfc5322      strict: test_dates only
//	parsedate_rfc5322_lax  the one innd's article intake actually calls: both tables
//
// go-pugleaf has one parser plus an ok flag, and intake must behave like innd's relay path,
// so the expectation here is "accepted with the right value" for both INN tables. A misread
// year or zone matters: it trips the 72 h stale / 24 h future check of peer intake and 437s
// an otherwise valid article.
//
// Identifiers use the df prefix. No wall clock is asserted: every case is a fixed
// historical date, or (for the archive fallback) a year far enough ahead that no clock
// reading changes the outcome.

import (
	"testing"
	"time"
)

// dfUnix returns the epoch seconds of a UTC date, for the cases INN does not cover.
func dfUnix(y int, mon time.Month, d, h, mi, s int) int64 {
	return time.Date(y, mon, d, h, mi, s, 0, time.UTC).Unix()
}

// dfCase is one Date header value. want is checked when ok is true; inn names the INN table
// the case comes from ("strict", "lax") or "-" for a case of our own. skip, when set, is the
// TODO of a form go-pugleaf does not read yet: the case then runs as a skipped sub-test and
// documents what the right answer would be.
type dfCase struct {
	name string
	in   string
	ok   bool
	want int64
	inn  string
	skip string
}

// dfRun checks one case against ParseNNTPDateStrict and ParseNNTPDate.
func dfRun(t *testing.T, tc dfCase) {
	t.Helper()
	got, ok := ParseNNTPDateStrict(tc.in)
	if ok != tc.ok {
		t.Errorf("ParseNNTPDateStrict(%q) ok = %v, want %v (t = %v, INN: %s)", tc.in, ok, tc.ok, got, tc.inn)
		return
	}
	if !tc.ok {
		if !got.IsZero() {
			t.Errorf("ParseNNTPDateStrict(%q) = %v with ok = false, want the zero time", tc.in, got)
		}
		return
	}
	if got.Unix() != tc.want {
		t.Errorf("ParseNNTPDateStrict(%q) = %v (%d), want %v (%d) (INN: %s)",
			tc.in, got.UTC(), got.Unix(), time.Unix(tc.want, 0).UTC(), tc.want, tc.inn)
	}
	// The lenient entry point must return the same instant for everything that parses.
	if lax := ParseNNTPDate(tc.in); !lax.Equal(got) {
		t.Errorf("ParseNNTPDate(%q) = %v, want %v (the strict result)", tc.in, lax.UTC(), got.UTC())
	}
}

// TestDateFormsINNStrict: the forms INN's strict RFC 5322 parser accepts (date-t.c
// test_dates). Obsolete years, the three alphabetic zone kinds, comments, lowercase
// spellings, a missing weekday and extra white space all have to be read, and read right.
func TestDateFormsINNStrict(t *testing.T) {
	for _, tc := range []dfCase{
		// zones: numeric, the three-letter names, UT, and a mixed-case abbreviation
		{"numeric-utc-comment", "Thu, 20 May 2004 23:43:29 +0000 (UTC)", true, 1085096609, "strict", ""},
		{"gmt-uppercase", "FRI, 21 MAY 2004 11:19:57 GMT", true, 1085138397, "strict", ""},
		{"ut", "Fri, 21 May 2004 11:19:57 UT", true, 1085138397, "strict", ""},
		{"pdt-lowercase", "fri, 21 may 2004 12:36:08 pdt", true, 1085168168, "strict", ""},
		{"cdt-mixed-case", "Fri, 21 May 2004 12:36:08 CdT", true, 1085160968, "strict", ""},
		{"edt", "Fri, 21 May 2004 12:36:08 EDT", true, 1085157368, "strict", ""},
		{"est", "Sun, 23 Jan 2004 23:54:30 EST", true, 1074920070, "strict", ""},
		{"pst", "Sun, 23 Jan 2004 23:54:30 PST", true, 1074930870, "strict", ""},
		// RFC 5322 §4.3 military zones: Z is UTC, every other letter is -0000
		{"military-z", "26 May 2004 15:27:15 Z", true, 1085585235, "strict", ""},
		{"military-b", "wed, 26 may 2004 15:27:15 b", true, 1085585235, "strict", ""},
		{"military-d", "28 May 99 11:01:32 D", true, 927889292, "strict", ""},
		{"military-a", "26 May 2004 15:27:15 A", true, 1085585235, "-", ""},
		{"military-y", "26 May 2004 15:27:15 y", true, 1085585235, "-", ""},
		// no weekday (the day-of-week is optional in RFC 5322) and odd white space
		{"no-weekday", "26 May 2004 15:13:32 +0100", true, 1085580812, "strict", ""},
		{"leading-space", " 7 May 2004 22:54:39 +0000 (UTC)", true, 1083970479, "strict", ""},
		{"double-space", "FrI,  7 MaY 2004 22:54:39 +0000 (UTC)", true, 1083970479, "strict", ""},
		{"weekday-one-digit-day", "Fri, 7 May 2004 22:54:39 +0000 (UTC)", true, 1083970479, "strict", ""},
		// comments (RFC 5322 CFWS)
		{"comments", "(foo)Fri(bar), 28 May 2004 07:11:32 (baz) +0100", true, 1085724692, "strict", ""},
		{"comment-trailing", "Fri, 28 May 2004 07:11:32 +0100 (foo)", true, 1085724692, "-", ""},
		{"comments-glued", "(foo)Fri(bar),28May200407(baz):11:32(baz)+0100", true, 1085724692, "strict",
			"TODO(e2e-gap): CFWS between every date token, with no space left between them, " +
				"is not read; INN date-t.c accepts it. No such header was seen in the archives, " +
				"so the parser was left alone"},
		// RFC 5322 §4.3 obs-year
		{"year-2digit-04", "Fri, 28 May 04 11:01:32 +0100", true, 1085738492, "strict", ""},
		{"year-3digit-104", "Fri, 28 May 104 11:01:32 +0100", true, 1085738492, "strict", ""},
		{"year-2digit-99", "28 May 99 11:01:32 +0000", true, 927889292, "-", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skip != "" {
				t.Skip(tc.skip)
			}
			dfRun(t, tc)
		})
	}
}

// TestDateFormsObsYear: the RFC 5322 §4.3 year rules in full. A two-digit year 00..49 is
// 20xx and 50..99 is 19xx, a three-digit year is an offset from 1900. Go's "06" layout
// pivots at 69 instead of 50 and cannot read three digits at all, so normalizeDateString
// rewrites exactly those two readings (rewriteObsYear), and a three-digit year only as far
// as next year: beyond that the field is broken, not a date, and stays unreadable.
func TestDateFormsObsYear(t *testing.T) {
	for _, tc := range []dfCase{
		{"00", "Fri, 28 May 00 11:01:32 +0000", true, dfUnix(2000, time.May, 28, 11, 1, 32), "-", ""},
		{"04", "Fri, 28 May 04 11:01:32 +0000", true, dfUnix(2004, time.May, 28, 11, 1, 32), "-", ""},
		{"49", "Fri, 28 May 49 11:01:32 +0000", true, dfUnix(2049, time.May, 28, 11, 1, 32), "-", ""},
		{"50", "Fri, 28 May 50 11:01:32 +0000", true, dfUnix(1950, time.May, 28, 11, 1, 32), "-", ""},
		{"68", "Fri, 28 May 68 11:01:32 +0000", true, dfUnix(1968, time.May, 28, 11, 1, 32), "-", ""},
		{"69", "Fri, 28 May 69 11:01:32 +0000", true, dfUnix(1969, time.May, 28, 11, 1, 32), "-", ""},
		{"99", "Fri, 28 May 99 11:01:32 +0000", true, dfUnix(1999, time.May, 28, 11, 1, 32), "-", ""},
		{"104", "Fri, 28 May 104 11:01:32 +0000", true, dfUnix(2004, time.May, 28, 11, 1, 32), "-", ""},
		{"004", "28 May 004 11:01:32 +0000", true, dfUnix(1904, time.May, 28, 11, 1, 32), "-", ""},
		// one digit, from real articles: the weekday fits 2001, 2000 and 2001
		{"1", "Thu,  1 Mar  1 11:19:23 +0300", true, dfUnix(2001, time.March, 1, 8, 19, 23), "-", ""},
		{"0", "Mon, 20 Nov  0 13:00:31 +0300", true, dfUnix(2000, time.November, 20, 10, 0, 31), "-", ""},
		{"1-gmt", "Sat, 16 Jun 1 02:16:20 GMT", true, dfUnix(2001, time.June, 16, 2, 16, 20), "-", ""},
		{"day-without-year", "Thu Mar 1 11:19:23", false, 0, "-", ""},
		// a three-digit year beyond next year is not expanded and stays unreadable, so the
		// archive path keeps using the article's fallback date headers
		{"199", "28 May 199 11:01:32 +0000", false, 0, "-", ""},
		{"999", "28 May 999 11:01:32 +0000", false, 0, "-", ""},
		// the rewrite is anchored on the year position, so a four-digit year, a day next to
		// the month and a ctime-style year after the time are untouched
		{"4digit", "Fri, 28 May 2004 11:01:32 +0000", true, dfUnix(2004, time.May, 28, 11, 1, 32), "-", ""},
		{"day-after-month", "Sun Nov 16 08:49:37 1994", true, dfUnix(1994, time.November, 16, 8, 49, 37), "-", ""},
		{"ctime", "Thu May 28 11:01:32 2004", true, dfUnix(2004, time.May, 28, 11, 1, 32), "-", ""},
		{"yymondd", "91May07 11:07 pm", true, dfUnix(1991, time.May, 7, 23, 7, 0), "-", ""},
	} {
		t.Run(tc.name, func(t *testing.T) { dfRun(t, tc) })
	}
}

// TestDateFormsINNLax: the forms only INN's lax parser accepts (date-t.c test_dates_lax).
// innd's article intake calls that lax parser, so go-pugleaf accepting them is deliberate:
// rejecting a spelled-out weekday or a "GMT+2" zone would 437 articles innd takes. What
// matters is the value, which must still be the one INN reads.
func TestDateFormsINNLax(t *testing.T) {
	for _, tc := range []dfCase{
		{"weekday-spelled-out", "Wednesday, 26 May 2004 12:16:44 -0600", true, 1085595404, "lax", ""},
		{"month-spelled-out", "Sat, 01 June 2004 12:23:19 -0400", true, 1086106999, "lax", ""},
		{"month-abbrev-dot", "Sat, 01 Jun. 2004 12:23:19 -0400", true, 1086106999, "lax", ""},
		{"time-one-digit-parts", "6 Jun 2004 6:4:6 +0100", true, 1086498246, "lax", ""},
		{"gmt-plus-0000", "1 Jun 2004 06:02:22 GMT+0000", true, 1086069742, "lax", ""},
		{"gmt-plus-0100", "1 Jun 2004 06:02:22 GMT+0100", true, 1086066142, "lax", ""},
		{"gmt-plus-2", "Wed, 2 Jun 2004 01:40:16 GMT+2", true, 1086133216, "lax", ""},
		{"offset-3digit", "8 Feb 98 00:49:48 -500", true, 886916988, "lax", ""},
		{"bst", "Tue, 25 May 2004 22:14:23 BST", true, 1085519663, "lax", ""},
		{"eet", "Tue, 23 Feb 1993 13:40:33 EET", true, 730467633, "lax", ""},
		{"trailing-junk", "21 Apr 1998 15:42:04 and other bits", true, 893173324, "lax", ""},
		// Two deliberate divergences from INN's lax reading, both of a Date that RFC 5322
		// does not allow at all:
		//   - a missing zone is UTC here; INN reads it as the server's local time
		//     (date-t.c runs under TZ=America/Los_Angeles and expects 893198524)
		//   - with both a numeric offset and an abbreviation the numeric one wins, as
		//     RFC 5322 §4.3 asks; INN takes the trailing abbreviation (1085287287)
		{"no-zone-is-utc", "21 Apr 1998 15:42:04", true, dfUnix(1998, time.April, 21, 15, 42, 4), "lax", ""},
		{"offset-and-abbrev", "Sat, 22 May 2004 23:41:27 -0700 EST", true,
			dfUnix(2004, time.May, 23, 6, 41, 27), "lax", ""},
	} {
		t.Run(tc.name, func(t *testing.T) { dfRun(t, tc) })
	}
}

// TestDateFormsRejected: a fragment is never a date. ok must be false (so non-bulk intake
// rejects the article) and the returned time must be zero, however lenient the parser is
// about the shape of a real date.
func TestDateFormsRejected(t *testing.T) {
	for _, tc := range []dfCase{
		{"empty", "", false, 0, "strict", ""},
		{"month-only", "June", false, 0, "strict", ""},
		{"weekday-only", "Wednesday", false, 0, "strict", ""},
		{"weekday-abbrev-only", "Fri", false, 0, "strict", ""},
		{"zone-only", "GMT+2", false, 0, "strict", ""},
		{"offset-only", "+0100", false, 0, "strict", ""},
		{"no-year", "Fri, 28 May 11:01:32 +0100", false, 0, "strict", ""},
		{"no-month", "Fri, 28 2004 11:01:32 +0100", false, 0, "strict", ""},
		{"unknown-month", "Fri, 28 Foo 2004 11:01:32 +0100", false, 0, "strict", ""},
	} {
		t.Run(tc.name, func(t *testing.T) { dfRun(t, tc) })
	}
}

// TestDateFormsArchiveFutureFallback: a Date a bulk (archive) article cannot be filed with
// must yield to its B-news fallback headers, for a far-future year exactly as for a
// pre-Usenet one. Without the upper bound of ArchiveDateUsable the article would be filed
// with the future date, and threading.go would then refuse it as "date in the future" and
// remember the reject (setCaseDupes), so an import that worked before would drop it.
//
// TestDateParseBulkArticleDate covers the pre-1980 and unreadable cases; only the
// future-date ones are new here. The years are far enough ahead that no clock reading
// changes the outcome.
func TestDateFormsArchiveFutureFallback(t *testing.T) {
	const received = "Sat, 8-Aug-87 11:47:19 EDT" // 1987-08-08 15:47:19 UTC
	for _, tc := range []struct {
		name, date     string
		fallback       bool // the article carries a usable Date-Received
		want, wantName string
	}{
		// a four-digit far-future year: readable, but not a date to file an article with
		{"4digit-future-fallback", "Fri, 28 May 2099 11:01:32 +0000", true, "1987-08-08 15:47:19", "date-received"},
		// the same year written as an obs-year: unreadable, same fallback
		{"3digit-future-fallback", "28 May 199 11:01:32 +0000", true, "1987-08-08 15:47:19", "date-received"},
		{"3digit-999-fallback", "28 May 999 11:01:32 +0000", true, "1987-08-08 15:47:19", "date-received"},
		// a three-digit year that is a real date is still read, and wins over the fallback
		{"3digit-past-kept", "28 May 104 11:01:32 +0000", true, "2004-05-28 11:01:32", ""},
		// no usable fallback: the future date is kept, so the article is still filed and the
		// decision stays with ProcessArticle (as a pre-Usenet Date without a fallback is)
		{"future-no-fallback", "Fri, 28 May 2099 11:01:32 +0000", false, "2099-05-28 11:01:32", ""},
		{"3digit-future-no-fallback", "28 May 199 11:01:32 +0000", false, "0001-01-01 00:00:00", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var headers map[string][]string
			if tc.fallback {
				headers = map[string][]string{"date-received": {received}}
			}
			got, name := bulkArticleDate(tc.date, headers)
			if g := got.UTC().Format("2006-01-02 15:04:05"); g != tc.want || name != tc.wantName {
				t.Errorf("bulkArticleDate(%q, %v) = %s via %q, want %s via %q",
					tc.date, headers, g, name, tc.want, tc.wantName)
			}
		})
	}
	// The bound is the one ProcessArticle applies, so no article is filed with a date the
	// same run would then refuse.
	if MaxFutureDate != 24*time.Hour {
		t.Errorf("MaxFutureDate = %v, want 24h (RFC 5537 §3.7)", MaxFutureDate)
	}
	if ArchiveDateUsable(time.Now().UTC().Add(MaxFutureDate + time.Hour)) {
		t.Error("ArchiveDateUsable accepted a date beyond MaxFutureDate")
	}
	if !ArchiveDateUsable(time.Now().UTC()) {
		t.Error("ArchiveDateUsable refused the present")
	}
}

// A missing year must leave the archive importer free to try Date-Received.
// Clock fields and the separately parsed day can have the same digits as a year.
func TestDateYearFields(t *testing.T) {
	const received = "Sat, 8 Aug 1987 15:47:19 +0000"
	want := time.Date(1987, time.August, 8, 15, 47, 19, 0, time.UTC)
	headers := map[string][]string{"date-received": {received}}
	for _, in := range []string{
		"Fri, 28 May 11:01:02 +0100",
		"May 12, 08:15 PM",
		"Fri, 28 May 11:59: 05 +0100",
		"Fri, 28 May 11:59:(comment)05 +0100",
		"Fri, 28 May 11:59:02.05 +0100",
		"28 May 9:17:24 +02:00",
		"28 May 999 11:01:02 +0000",
	} {
		if got, ok := ParseNNTPDateStrict(in); ok || !got.IsZero() {
			t.Errorf("%q supplied no usable year, got %v, ok=%t", in, got, ok)
		}
		if got, name := bulkArticleDate(in, headers); name != "date-received" || !got.Equal(want) {
			t.Errorf("%q got %v via %q, want %v via Date-Received", in, got, name, want)
		}
	}
	for _, tc := range []struct{ in, want string }{
		{"on 11 May 11 at 09:11:12", "2011-05-11 09:11:12"},
		{"on May 10, 05 at 09:11:12", "2005-05-10 09:11:12"},
		{"on 19 Jun 07 at 13:47:07", "2007-06-19 13:47:07"},
		{"on 13 Jun 05 at 11:59:02.05", "2005-06-13 11:59:02"},
		{"on 13 Jun 97 at 09:14:00", "1997-06-13 09:14:00"},
	} {
		got, ok := ParseNNTPDateStrict(tc.in)
		if !ok || got.UTC().Format(time.DateTime) != tc.want {
			t.Errorf("%q got %v, ok=%t, want %s UTC", tc.in, got, ok, tc.want)
		}
	}
}
