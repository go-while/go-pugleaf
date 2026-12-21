package main

import (
	"reflect"
	"strings"
	"testing"

	"github.com/go-while/go-pugleaf/internal/common"
)

// TestCopyXrefImportKeepsXref (docs/copy-xref-mode.md): with runOptions.keepXref (copy/xref
// mode) the header rewrite of an imported article keeps the Xref field and its continuation;
// without it the Xref is dropped as before.
func TestCopyXrefImportKeepsXref(t *testing.T) {
	msgid := "<cx-import@example.invalid>"
	raw := []string{
		"From: A <a@example.invalid>",
		"Newsgroups: a.b,c.d",
		"Subject: s",
		"Date: Tue, 24 Jun 2003 19:30:12 +0200",
		"Message-ID: " + msgid,
		"Xref: srchost a.b:12",
		" c.d:34",
		"Lines: 1",
	}
	xref := []string{"Xref: srchost a.b:12", " c.d:34"}
	for _, keep := range []bool{false, true} {
		r := parseArticle(raw, []string{"body"}, false, &runOptions{keepXref: keep})
		if r.skip != skipNone || !r.routed {
			t.Fatalf("keep=%v: parseArticle skip %v routed %v", keep, r.skip, r.routed)
		}
		i := -1
		for j, l := range r.head {
			if strings.HasPrefix(strings.ToLower(l), "xref:") {
				i = j
			}
		}
		switch {
		case keep && (i < 0 || i+1 >= len(r.head) || !reflect.DeepEqual(r.head[i:i+2], xref)):
			t.Errorf("keep=true: rewritten head lost or changed the Xref: %q", r.head)
		case !keep && (i >= 0 || strings.Contains(strings.Join(r.head, "\n"), "c.d:34")):
			t.Errorf("keep=false: rewritten head kept the Xref: %q", r.head)
		}
		if !strings.Contains(strings.Join(r.head, "\n"), "Lines: 1") {
			t.Errorf("keep=%v: the field after the Xref was lost: %q", keep, r.head)
		}
	}
}

// TestCopyXrefImportRepairsXref (review r2 finding 3): in copy/xref mode an Xref with a
// broken field name or a tab after the colon goes through the importer's normal repair, so
// the stored block keeps a parsable "Xref: " field with its continuation.
func TestCopyXrefImportRepairsXref(t *testing.T) {
	msgid := "<cx-repair@example.invalid>"
	for _, xref := range [][]string{
		{"Xref : srchost a.b:12", " c.d:34"},
		{"Xref:\tsrchost a.b:12", "\tc.d:34"},
	} {
		raw := append([]string{"From: A <a@example.invalid>", "Newsgroups: a.b,c.d", "Subject: s",
			"Date: Tue, 24 Jun 2003 19:30:12 +0200", "Message-ID: " + msgid}, xref...)
		head, reason := rewriteHeadXref(msgid, raw, true)
		if reason != skipNone {
			t.Fatalf("%q: rewriteHeadXref reason %v", xref, reason)
		}
		joined := strings.Join(head, "\n")
		if !strings.Contains(joined, "Xref: srchost a.b:12\n c.d:34") {
			t.Errorf("%q: rewritten head has no repaired Xref with its continuation: %q", xref, head)
		}
		normalized, err := common.CheckHeaderBlock(head, common.HeaderBlockFetch)
		if err != nil || !strings.Contains(strings.Join(normalized, "\n"), "Xref: srchost a.b:12\n c.d:34") {
			t.Errorf("%q: the fetch-mode header check drops the Xref: %q, %v", xref, normalized, err)
		}
	}
}
