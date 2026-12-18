package main

// A message with a line over mbox.MaxLineLength is parser-skipped and the rest of the file
// is read (resyncMbox); before, the input stopped there ("parser stuck").

import (
	"os"
	"sort"
	"strings"
	"testing"

	mbox "github.com/go-while/go-lib-mbox2nntp"
)

// longLineMbox holds three messages with a line over the limit between normal ones: a last
// body line one byte over it (the next separator right after it), a header line and a body
// line in the middle of a body, both twice the limit.
func longLineMbox() string {
	return syArticle("<ll1@example.invalid>", nil, "before") +
		syArticle("<ll2@example.invalid>", nil, "body\n"+strings.Repeat("x", mbox.MaxLineLength)) +
		syArticle("<ll3@example.invalid>", []string{"X-Long: " + strings.Repeat("y", 2*mbox.MaxLineLength)}, "head") +
		syArticle("<ll4@example.invalid>", nil, "head\n"+strings.Repeat("z", 2*mbox.MaxLineLength)+"\ntail") +
		syArticle("<ll5@example.invalid>", nil, "after") +
		syArticle("<ll6@example.invalid>", nil, "last")
}

// longLineWant checks the counters and the stored ids of a read of longLineMbox.
func longLineWant(t *testing.T, c *counters, ids []string) {
	t.Helper()
	sort.Strings(ids)
	if got, want := strings.Join(ids, " "), "<ll1@example.invalid> <ll5@example.invalid> <ll6@example.invalid>"; got != want {
		t.Errorf("stored %q, want %q", got, want)
	}
	if c.ParserSkipped != 3 || c.Errors != 0 || c.StoppedEarly {
		t.Errorf("parser-skipped=%d errors=%d stopped-early=%t, want 3 0 false", c.ParserSkipped, c.Errors, c.StoppedEarly)
	}
}

func TestMboxLongLineGoesOn(t *testing.T) {
	src, err := openSource(writeFile(t, "it.test.longline.mbox", longLineMbox()), "")
	if err != nil {
		t.Fatalf("openSource: %v", err)
	}
	sink := newCaptureSink()
	c, err := readMbox(src, &runOptions{}, sink, nil)
	if err != nil {
		t.Fatalf("readMbox: %v", err)
	}
	if src.Unread() {
		t.Errorf("input left unread")
	}
	if err := src.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	var ids []string
	for id := range sink.arts {
		ids = append(ids, id)
	}
	longLineWant(t, c, ids)
}

func TestMboxSpoolLongLineGoesOn(t *testing.T) {
	root := t.TempDir()
	spoolWrite(t, root, "SPOOL/LONG.MBX", longLineMbox())
	sink := newSpoolSink()
	c, err := readSpool(os.DirFS(root), root, &runOptions{}, sink, nil)
	if err != nil {
		t.Fatalf("readSpool: %v", err)
	}
	if c.FileErrors != 0 {
		t.Errorf("file-errors=%d, want 0", c.FileErrors)
	}
	longLineWant(t, c, sink.ids)
}
