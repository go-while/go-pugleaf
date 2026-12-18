package nntp

import (
	"bufio"
	"bytes"
	"strings"
	"testing"
)

// issues.md #25: the parser stores a body of one blank line as "" with Lines 1, like a body of
// none (Lines 0). Reader output (articleBodyLines, ARTICLE and BODY) and transfer output
// (writeArticleLines, IHAVE, TAKETHIS and POST) use the stored count: zero, one and two blank
// lines come back as they were read.
func TestBodyBlankLinesRoundTrip(t *testing.T) {
	head := []string{"From: Tester <tester@test.invalid>", "Subject: blank body"}
	for n := 0; n <= 2; n++ {
		lines := append(append([]string{}, head...), "")
		lines = append(lines, make([]string, n)...) // n blank body lines
		a, err := ParseLegacyArticleLines("<blank@test.invalid>", lines, true)
		if err != nil {
			t.Fatalf("%d blank lines: ParseLegacyArticleLines: %v", n, err)
		}
		if got := articleBodyLines(a); len(got) != n || strings.Join(got, "") != "" {
			t.Errorf("%d blank lines: reader body %q", n, got)
		}
		var buf bytes.Buffer
		w := bufio.NewWriter(&buf)
		if _, err := writeArticleLines(w, head, a.BodyText, a.Lines); err != nil {
			t.Fatalf("%d blank lines: writeArticleLines: %v", n, err)
		}
		if err := w.Flush(); err != nil {
			t.Fatalf("flush: %v", err)
		}
		want := strings.Join(head, "\r\n") + "\r\n\r\n" + strings.Repeat("\r\n", n) + ".\r\n"
		if buf.String() != want {
			t.Errorf("%d blank lines: transfer output %q, want %q", n, buf.String(), want)
		}
	}
}
