package common

// Tests of the outbound header serializers (plan nntp-client-transfer, slice
// cli-commands): ReconstructHeaders (CLI-1 parts 1-2, NC-1) and RelayHeaders
// (A-intake-6 sender half, decisions 1 and 2). No package variable is mutated:
// the X-Goo* switch is passed to relayHeaders directly.

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/models"
)

const (
	cliHdrHost  = "news.test.invalid"
	cliHdrMsgID = "<r1@test.invalid>"
	cliHdrDate  = "Sat, 12 Sep 2026 10:11:12 +0000"
)

// cliHdrArticle returns an article with valid columns and the given stored header block.
func cliHdrArticle(headersJSON, path string) *models.Article {
	return &models.Article{
		MessageID:   cliHdrMsgID,
		Subject:     "hello",
		FromHeader:  "A <a@b.invalid>",
		DateString:  cliHdrDate,
		Path:        path,
		HeadersJSON: headersJSON,
	}
}

// cliHdrLines joins lines with LF like the parser stores headers_json.
func cliHdrLines(lines ...string) string {
	return strings.Join(lines, "\n")
}

// cliHdrWithPrefix returns the elements of headers that start with prefix.
func cliHdrWithPrefix(headers []string, prefix string) []string {
	var out []string
	for _, h := range headers {
		if strings.HasPrefix(h, prefix) {
			out = append(out, h)
		}
	}
	return out
}

// CLI-1 part 1 / decision 1: one Path line, local identity once, no ".TX".
func TestCliHdrReconstructSinglePath(t *testing.T) {
	host := cliHdrHost
	for _, path := range []string{"news.test.invalid!poster!not-for-mail", "poster!not-for-mail"} {
		a := cliHdrArticle("Newsgroups: a.b", path)
		headers, err := ReconstructHeaders(a, true, &host, "")
		if err != nil {
			t.Fatalf("path %q: ReconstructHeaders: %v", path, err)
		}
		got := cliHdrWithPrefix(headers, "Path:")
		want := []string{"Path: news.test.invalid!poster!not-for-mail"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("path %q: Path lines = %q, want %q (all: %q)", path, got, want, headers)
		}
		for _, h := range headers {
			if strings.Contains(h, ".TX") {
				t.Errorf("path %q: element %q contains .TX", path, h)
			}
		}
	}
	// POST (withPath false): one X-Path line by the same rule, no Path line.
	a := cliHdrArticle("Newsgroups: a.b", "poster!not-for-mail")
	headers, err := ReconstructHeaders(a, false, &host, "")
	if err != nil {
		t.Fatalf("withPath=false: %v", err)
	}
	if got := cliHdrWithPrefix(headers, "Path:"); len(got) != 0 {
		t.Errorf("withPath=false: Path lines %q", got)
	}
	if got, want := cliHdrWithPrefix(headers, "X-Path:"), []string{"X-Path: news.test.invalid!poster!not-for-mail"}; !reflect.DeepEqual(got, want) {
		t.Errorf("withPath=false: X-Path lines = %q, want %q", got, want)
	}
}

// CLI-1 part 2: the folded Newsgroups continuation is emitted once.
func TestCliHdrReconstructFoldedNewsgroups(t *testing.T) {
	host := cliHdrHost
	a := cliHdrArticle(cliHdrLines("Newsgroups: a.b,", " c.d", "X-Custom: keep"), "poster!not-for-mail")
	headers, err := ReconstructHeaders(a, true, &host, "")
	if err != nil {
		t.Fatalf("ReconstructHeaders: %v", err)
	}
	joined := strings.Join(headers, "\n")
	if n := strings.Count(joined, " c.d"); n != 1 {
		t.Errorf("continuation \" c.d\" appears %d times, want 1: %q", n, headers)
	}
	if got := cliHdrWithPrefix(headers, "X-Custom:"); len(got) != 1 {
		t.Errorf("X-Custom lines = %q, want one", got)
	}
}

// NC-1: repeated Subject/From joined with LF only send their first line.
func TestCliHdrReconstructNoLF(t *testing.T) {
	host := cliHdrHost
	a := cliHdrArticle("Newsgroups: a.b", "poster!not-for-mail")
	a.Subject = "first\n."
	a.FromHeader = "a <a@b>\nb <b@c>"
	headers, err := ReconstructHeaders(a, true, &host, "")
	if err != nil {
		t.Fatalf("ReconstructHeaders: %v", err)
	}
	if got, want := cliHdrWithPrefix(headers, "Subject:"), []string{"Subject: first"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Subject lines = %q, want %q", got, want)
	}
	if got, want := cliHdrWithPrefix(headers, "From:"), []string{"From: a <a@b>"}; !reflect.DeepEqual(got, want) {
		t.Errorf("From lines = %q, want %q", got, want)
	}
	for _, h := range headers {
		if strings.ContainsAny(h, "\r\n") {
			t.Errorf("element %q contains CR or LF", h)
		}
	}
}

// A-intake-6: the stored block is relayed in order and byte-exact; only Path
// (replaced in place) and Xref (dropped with its continuation) change.
func TestCliHdrRelayVerbatim(t *testing.T) {
	stored := []string{
		"From: A <a@b.invalid>",
		"X-Custom:  keep  me ",
		"Newsgroups: a.b,",
		"\tc.d",
		"Path: up.invalid!poster!not-for-mail",
		"Subject: hello",
		"  world",
		"Xref: up.invalid a.b:1",
		" c.d:2",
		"Date: " + cliHdrDate,
		"Message-ID: " + cliHdrMsgID,
		"Organization: x",
	}
	a := cliHdrArticle(cliHdrLines(stored...), "up.invalid!poster!not-for-mail")
	got, err := relayHeaders(a, cliHdrHost, false, false)
	if err != nil {
		t.Fatalf("relayHeaders: %v", err)
	}
	want := []string{
		"From: A <a@b.invalid>",
		"X-Custom:  keep  me ",
		"Newsgroups: a.b,",
		"\tc.d",
		"Path: news.test.invalid!up.invalid!poster!not-for-mail",
		"Subject: hello",
		"  world",
		"Date: " + cliHdrDate,
		"Message-ID: " + cliHdrMsgID,
		"Organization: x",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("relayed block:\n got %q\nwant %q", got, want)
	}

	// No Path header and no path column: one Path line inserted first.
	a = cliHdrArticle(cliHdrLines("From: A <a@b.invalid>", "Newsgroups: a.b", "Subject: s",
		"Date: "+cliHdrDate, "Message-ID: "+cliHdrMsgID), "")
	got, err = relayHeaders(a, cliHdrHost, false, false)
	if err != nil {
		t.Fatalf("relayHeaders without Path: %v", err)
	}
	if len(got) == 0 || got[0] != "Path: news.test.invalid!not-for-mail" || len(cliHdrWithPrefix(got, "Path:")) != 1 {
		t.Errorf("block without Path: %q", got)
	}

	// No local host, no Path header, no path column: "not-for-mail", never an empty Path.
	a = cliHdrArticle(cliHdrLines("From: A <a@b.invalid>", "Newsgroups: a.b", "Subject: s",
		"Date: "+cliHdrDate, "Message-ID: "+cliHdrMsgID), "")
	got, err = relayHeaders(a, "", false, false)
	if err != nil {
		t.Fatalf("relayHeaders without host and path: %v", err)
	}
	if len(got) == 0 || got[0] != "Path: not-for-mail" {
		t.Errorf("block without host and path: %q", got)
	}

	// A stored path that already starts with the local identity is sent unchanged.
	a = cliHdrArticle(cliHdrLines("Path: news.test.invalid!.POSTED!poster!not-for-mail", "From: A <a@b.invalid>",
		"Newsgroups: a.b", "Subject: s", "Date: "+cliHdrDate, "Message-ID: "+cliHdrMsgID),
		"news.test.invalid!.POSTED!poster!not-for-mail")
	got, err = relayHeaders(a, cliHdrHost, false, false)
	if err != nil {
		t.Fatalf("relayHeaders with local path: %v", err)
	}
	if got[0] != "Path: news.test.invalid!.POSTED!poster!not-for-mail" {
		t.Errorf("local path changed: %q", got[0])
	}
}

// X-Goo* dropping follows the argument; a non-RFC Date is repaired by
// outboundDate, an RFC Date is kept verbatim.
func TestCliHdrRelayGoogleAndDate(t *testing.T) {
	block := func(date string) string {
		return cliHdrLines("From: A <a@b.invalid>", "Newsgroups: a.b", "Subject: s", "X-Google-Foo: bar",
			"Date: "+date, "Message-ID: "+cliHdrMsgID)
	}
	a := cliHdrArticle(block(cliHdrDate), "p!not-for-mail")
	got, err := relayHeaders(a, cliHdrHost, true, false)
	if err != nil {
		t.Fatalf("relayHeaders(ignoreGoogle=true): %v", err)
	}
	if g := cliHdrWithPrefix(got, "X-Google-Foo:"); len(g) != 0 {
		t.Errorf("ignoreGoogle=true kept %q", g)
	}
	got, err = relayHeaders(a, cliHdrHost, false, false)
	if err != nil {
		t.Fatalf("relayHeaders(ignoreGoogle=false): %v", err)
	}
	if g := cliHdrWithPrefix(got, "X-Google-Foo:"); len(g) != 1 {
		t.Errorf("ignoreGoogle=false: X-Google-Foo lines %q, want one", g)
	}

	// Non-RFC stored Date with a valid DateSent: replaced by outboundDate's value.
	sent := time.Date(2020, 3, 4, 5, 6, 7, 0, time.UTC)
	a = cliHdrArticle(block("Tuesday 7pm"), "p!not-for-mail")
	a.DateString = "Tuesday 7pm"
	a.DateSent = sent
	ref := cliHdrArticle(block("Tuesday 7pm"), "p!not-for-mail")
	ref.DateString = "Tuesday 7pm"
	ref.DateSent = sent
	wantDate, err := outboundDate(ref)
	if err != nil {
		t.Fatalf("outboundDate: %v", err)
	}
	got, err = relayHeaders(a, cliHdrHost, false, false)
	if err != nil {
		t.Fatalf("relayHeaders(non-RFC date): %v", err)
	}
	if g, w := cliHdrWithPrefix(got, "Date:"), []string{"Date: " + wantDate}; !reflect.DeepEqual(g, w) {
		t.Errorf("non-RFC Date: got %q, want %q", g, w)
	}

	// RFC stored Date: kept verbatim even when the column differs.
	a = cliHdrArticle(block(cliHdrDate), "p!not-for-mail")
	a.DateString = "Mon, 01 Jan 2024 00:00:00 +0000"
	got, err = relayHeaders(a, cliHdrHost, false, false)
	if err != nil {
		t.Fatalf("relayHeaders(RFC date): %v", err)
	}
	if g, w := cliHdrWithPrefix(got, "Date:"), []string{"Date: " + cliHdrDate}; !reflect.DeepEqual(g, w) {
		t.Errorf("RFC Date: got %q, want %q", g, w)
	}

	// RFC 5322 dates outside isRFCdate's layouts are relayed byte-exact, also
	// when the columns could not repair them (zero DateSent, no Date-Received).
	for _, date := range []string{
		"Thu, 01 Jan 2026 00:00:00 +0000 (UTC)",
		"01 Jan 2026 00:00:00 GMT",
		"1 Jan 2026 00:00:00 +0000",
		"Thu, 01 Jan 2026 00:00 +0000",
	} {
		for _, zeroSent := range []bool{false, true} {
			a = cliHdrArticle(block(date), "p!not-for-mail")
			a.DateString = date
			if !zeroSent {
				a.DateSent = sent
			}
			got, err = relayHeaders(a, cliHdrHost, false, false)
			if err != nil {
				t.Errorf("relayHeaders(%q, zeroSent=%v): %v", date, zeroSent, err)
				continue
			}
			if g, w := cliHdrWithPrefix(got, "Date:"), []string{"Date: " + date}; !reflect.DeepEqual(g, w) {
				t.Errorf("Date %q (zeroSent=%v): got %q, want %q", date, zeroSent, g, w)
			}
		}
	}
}

// TestCliHdrRelayBareCR: a stored header line with a bare CR inside it is relayed verbatim
// (plan e2e-gap-tests, D1: intake accepts it from a peer under the relay rules, as innd does,
// so the sender must not drop the article). Only LF and NUL make a block unrelayable.
func TestCliHdrRelayBareCR(t *testing.T) {
	const crSubject = "Subject: hello\rworld"
	stored := []string{
		"Path: up.invalid!poster!not-for-mail",
		"From: A <a@b.invalid>",
		"Newsgroups: a.b",
		crSubject,
		"X-Cr: a\rb",
		"Date: " + cliHdrDate,
		"Message-ID: " + cliHdrMsgID,
	}
	a := cliHdrArticle(cliHdrLines(stored...), "up.invalid!poster!not-for-mail")
	got, err := relayHeaders(a, cliHdrHost, false, false)
	if err != nil {
		t.Fatalf("relayHeaders with a bare CR: %v", err)
	}
	want := []string{
		"Path: news.test.invalid!up.invalid!poster!not-for-mail",
		"From: A <a@b.invalid>",
		"Newsgroups: a.b",
		crSubject,
		"X-Cr: a\rb",
		"Date: " + cliHdrDate,
		"Message-ID: " + cliHdrMsgID,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("relayed block:\n got %q\nwant %q", got, want)
	}
	// an LF inside a line is not relayable (defensive: the stored block is split on LF)
	bad := cliHdrArticle(strings.Join([]string{"Path: p!not-for-mail", "From: A <a@b.invalid>",
		"Newsgroups: a.b", "Subject: a\nb", "Date: " + cliHdrDate, "Message-ID: " + cliHdrMsgID}, "\x00"),
		"p!not-for-mail")
	if _, err := relayHeaders(bad, cliHdrHost, false, false); !errors.Is(err, ErrRelayHeadersInvalid) {
		t.Errorf("block with NUL separators: err = %v, want ErrRelayHeadersInvalid", err)
	}
}

// Unsafe blocks wrap ErrRelayHeadersInvalid, also when they are incomplete too.
func TestCliHdrRelayInvalid(t *testing.T) {
	base := []string{"Path: p!not-for-mail", "From: A <a@b.invalid>", "Newsgroups: a.b", "Subject: s",
		"Date: " + cliHdrDate, "Message-ID: " + cliHdrMsgID}
	with := func(extra ...string) string { return cliHdrLines(append(append([]string{}, base...), extra...)...) }
	cases := []struct {
		name, block, msgID string
	}{
		{"two Subject lines", with("Subject: again"), cliHdrMsgID},
		{"two Path lines", with("path: q!not-for-mail"), cliHdrMsgID},
		{"Message-ID differs", with(), "<other@test.invalid>"},
		{"invalid Message-ID", cliHdrLines("From: A <a@b.invalid>", "Newsgroups: a.b", "Subject: s",
			"Date: "+cliHdrDate, "Message-ID: <no-at-sign>"), "<no-at-sign>"},
		// a bare CR is relayed verbatim (TestCliHdrRelayBareCR); LF cannot occur inside a
		// stored line (the block is split on LF), so NUL is the reachable unsafe octet
		{"NUL", with("X-Bad: a\x00b"), cliHdrMsgID},
		{"duplicate and incomplete", cliHdrLines("Subject: s", "Subject: t", "From: A <a@b.invalid>"), cliHdrMsgID},
	}
	for _, tc := range cases {
		a := cliHdrArticle(tc.block, "p!not-for-mail")
		a.MessageID = tc.msgID
		_, err := relayHeaders(a, cliHdrHost, false, false)
		if !errors.Is(err, ErrRelayHeadersInvalid) {
			t.Errorf("%s: err = %v, want ErrRelayHeadersInvalid", tc.name, err)
		}
		if errors.Is(err, ErrRelayHeadersIncomplete) {
			t.Errorf("%s: err %v also wraps ErrRelayHeadersIncomplete", tc.name, err)
		}
	}
}

// Incomplete or malformed blocks wrap ErrRelayHeadersIncomplete (the caller
// falls back to ReconstructHeaders).
func TestCliHdrRelayIncomplete(t *testing.T) {
	full := []string{"From: A <a@b.invalid>", "Newsgroups: a.b", "Subject: s", "Date: " + cliHdrDate,
		"Message-ID: " + cliHdrMsgID}
	cases := []struct {
		name  string
		block string
	}{
		{"web post", cliHdrLines("MIME-Version: 1.0", "Content-Type: text/plain; charset=UTF-8",
			"From: A <a@b.invalid>", "Newsgroups: a.b")},
		{"missing Date", cliHdrLines(full[0], full[1], full[2], full[4])},
		{"colon-less line", cliHdrLines(append([]string{"Bogus line"}, full...)...)},
		{"first line continuation", cliHdrLines(append([]string{" continued"}, full...)...)},
		{"space in field name", cliHdrLines(append([]string{"X Bad: v"}, full...)...)},
	}
	for _, tc := range cases {
		a := cliHdrArticle(tc.block, "p!not-for-mail")
		_, err := relayHeaders(a, cliHdrHost, false, false)
		if !errors.Is(err, ErrRelayHeadersIncomplete) {
			t.Errorf("%s: err = %v, want ErrRelayHeadersIncomplete", tc.name, err)
		}
	}
	// The complete block relays.
	if _, err := relayHeaders(cliHdrArticle(cliHdrLines(full...), "p!not-for-mail"), cliHdrHost, false, false); err != nil {
		t.Errorf("complete block: %v", err)
	}
}

func TestCliHdrEnsureLocalPathPrefix(t *testing.T) {
	cases := []struct{ path, host, want string }{
		{"a!b", "", "a!b"},
		{"", "h.example", "h.example!not-for-mail"},
		{"h.example", "h.example", "h.example"},
		{"h.example!x!not-for-mail", "h.example", "h.example!x!not-for-mail"},
		{"h.examplex!y", "h.example", "h.example!h.examplex!y"},
		// a stored "<cluster>!<identity>!" Path (PathCluster setting) already has our prefix
		{"x!h.example!y", "h.example", "x!h.example!y"},
		{"cl.example!h.example", "h.example", "cl.example!h.example"},
		{"x!h.examplex!y", "h.example", "h.example!x!h.examplex!y"},
		{"example.org!.POSTED!poster!not-for-mail", "example.org", "example.org!.POSTED!poster!not-for-mail"},
	}
	for _, tc := range cases {
		if got := EnsureLocalPathPrefix(tc.path, tc.host); got != tc.want {
			t.Errorf("EnsureLocalPathPrefix(%q, %q) = %q, want %q", tc.path, tc.host, got, tc.want)
		}
	}
}

func TestCliHdrDateRepair(t *testing.T) {
	for _, original := range []string{"", "invalid"} {
		a := cliHdrArticle("Date-Received: Sat, 26-Sep-87 10:35:30 -0400", "up.invalid")
		a.DateString = original
		a.DateSent = time.Unix(-1, 0)
		if _, err := ReconstructHeaders(a, false, nil, "test.one"); err != nil {
			t.Fatal(err)
		}
		if a.DateString != original || !a.DateSent.Equal(time.Unix(-1, 0)) {
			t.Fatal("normal reconstruction modified article")
		}
		if _, err := ReconstructHeadersForRepair(a, false, nil, "test.one"); err != nil {
			t.Fatal(err)
		}
		if a.DateString != "Sat, 26 Sep 1987 14:35:30 +0000" || !a.DateSent.Equal(time.Date(1987, 9, 26, 14, 35, 30, 0, time.UTC)) {
			t.Fatalf("repair command cannot persist the corrected date: %q, %v", a.DateString, a.DateSent)
		}
	}
}

// Copy/xref mode (docs/copy-xref-mode.md): with keepXref the stored Xref, continuation
// included, is relayed unchanged by both the verbatim path and the ReconstructHeaders
// fallback; without it both drop it. The POST rebuild (withPath false) always drops it.
func TestCopyXrefRelayKeepsXref(t *testing.T) {
	xref := []string{"Xref: srchost a.b:12", " c.d:34"}
	stored := append([]string{
		"From: A <a@b.invalid>",
		"Newsgroups: a.b,c.d",
		"Path: up.invalid!poster!not-for-mail",
		"Subject: hello",
	}, xref...)
	stored = append(stored, "Date: "+cliHdrDate, "Message-ID: "+cliHdrMsgID)
	host := cliHdrHost
	for _, keep := range []bool{false, true} {
		a := cliHdrArticle(cliHdrLines(stored...), "up.invalid!poster!not-for-mail")
		relayed, err := relayHeaders(a, cliHdrHost, false, keep)
		if err != nil {
			t.Fatalf("keepXref=%v: relayHeaders: %v", keep, err)
		}
		rebuilt, err := reconstructHeaders(a, true, &host, "", false, keep)
		if err != nil {
			t.Fatalf("keepXref=%v: reconstructHeaders: %v", keep, err)
		}
		for name, got := range map[string][]string{"relayHeaders": relayed, "reconstructHeaders": rebuilt} {
			i := -1
			for j, h := range got {
				if strings.HasPrefix(strings.ToLower(h), "xref:") {
					i = j
					break
				}
			}
			switch {
			case keep && (i < 0 || i+1 >= len(got) || !reflect.DeepEqual(got[i:i+2], xref)):
				t.Errorf("keepXref=true: %s lost or changed the Xref: %q", name, got)
			case !keep && (i >= 0 || strings.Contains(strings.Join(got, "\n"), "c.d:34")):
				t.Errorf("keepXref=false: %s kept the Xref: %q", name, got)
			}
		}
		posted, err := reconstructHeaders(a, false, &host, "", false, keep)
		if err != nil {
			t.Fatalf("keepXref=%v: reconstructHeaders(withPath=false): %v", keep, err)
		}
		if strings.Contains(strings.ToLower(strings.Join(posted, "\n")), "xref:") {
			t.Errorf("keepXref=%v: the POST rebuild kept the Xref: %q", keep, posted)
		}
	}
}

// Copy/xref mode, reconstruct fallback (review r1 finding 3): a stored Xref with a tab after
// the colon, a lower-case name or a tab continuation goes out byte for byte with keepXref
// (the colon-space check and the name rewrite would drop or change it); without keepXref it
// is dropped.
func TestCopyXrefReconstructKeepsXrefVerbatim(t *testing.T) {
	host := cliHdrHost
	for _, xref := range [][]string{
		{"Xref:\tsrchost a.b:12", "\tc.d:34"},
		{"xref: srchost a.b:12 c.d:34"},
		{"XREF:srchost a.b:12"},
	} {
		stored := append([]string{"From: A <a@b.invalid>", "Newsgroups: a.b,c.d", "Subject: hello"}, xref...)
		stored = append(stored, "Organization: x")
		a := cliHdrArticle(cliHdrLines(stored...), "up.invalid!poster!not-for-mail")
		for _, keep := range []bool{false, true} {
			got, err := reconstructHeaders(a, true, &host, "", false, keep)
			if err != nil {
				t.Fatalf("%q keepXref=%v: reconstructHeaders: %v", xref, keep, err)
			}
			joined := strings.Join(got, "\n")
			if keep && !strings.Contains(joined, strings.Join(xref, "\n")+"\nOrganization: x") {
				t.Errorf("keepXref=true: Xref %q not kept byte for byte: %q", xref, got)
			}
			if !keep && strings.Contains(strings.ToLower(joined), "srchost") {
				t.Errorf("keepXref=false: Xref %q kept: %q", xref, got)
			}
		}
	}
}
