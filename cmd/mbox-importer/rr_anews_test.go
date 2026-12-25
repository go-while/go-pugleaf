package main

import (
	"bufio"
	"os"
	"slices"
	"strings"
	"testing"
)

// TestRRANewsBehindRnewsLine: a spool file of A-news articles gives the same articles with
// and without the "#! rnews" lines of a batch; behind such a line an RFC article is still
// read as an mbox.
func TestRRANewsBehindRnewsLine(t *testing.T) {
	mtQuiet(t)
	want := []string{"<anews.Awatmath.1472>", "<anews.Aalice.154>", "<anews.Aalice.184>"}
	for name, text := range map[string]string{
		"plain":  anewsWatmath + anewsBatch,
		"framed": "#! rnews 274\n" + anewsWatmath + "#! rnews 198\n" + anewsBatch,
		"crlf":   strings.ReplaceAll("#! rnews 274\n"+anewsWatmath+anewsBatch, "\n", "\r\n"),
	} {
		root := t.TempDir()
		spoolWrite(t, root, "news001f1/a13", text)
		sink := newSpoolSink()
		c, err := readSpool(os.DirFS(root), root, &runOptions{}, sink, nil)
		if err != nil {
			t.Fatalf("%s: readSpool: %v", name, err)
		}
		if !slices.Equal(sink.ids, want) || c.ANewsBatches != 1 || c.ParserSkipped != 0 {
			t.Errorf("%s: ids=%v anews-batches=%d parser-skipped=%d, want %v 1 0",
				name, sink.ids, c.ANewsBatches, c.ParserSkipped, want)
		}
	}
	rfc := "#! rnews 123\n" + spoolArticleText("<a@b.example>", "net.games", "s")
	if got := classifySpoolFile([]byte(rfc), false); got != spoolMboxFile {
		t.Errorf("RFC article behind an rnews line: class %d, want %d", got, spoolMboxFile)
	}
}

// TestRRANewsLongLine: of a line without an end only a bounded start is kept, its article is
// left out (in the body as in the title), and the article after it is still read whole.
func TestRRANewsLongLine(t *testing.T) {
	mtQuiet(t)
	old := maxANewsArticle
	maxANewsArticle = 64
	defer func() { maxANewsArticle = old }()

	head := "Aalice.1\nnet.general\nutzoo!alice!ark\nTue Jan 12 20:03:13 1982\n"
	long := strings.Repeat("\x00", 1<<20) + "\n"
	for name, text := range map[string]string{
		"body":  head + "title\n" + long + anewsWatmath,
		"title": head + long + "body\n" + anewsWatmath,
	} {
		a := &anewsReader{br: bufio.NewReader(strings.NewReader(text))}
		kept := 0
		for line, ok := a.peek(0); ok; line, ok = a.peek(0) {
			kept = max(kept, len(line))
			a.advance(1)
		}
		if limit := maxANewsArticle + 4096; kept > limit { // one read buffer over the limit
			t.Errorf("%s: %d bytes of one line kept, want at most %d", name, kept, limit)
		}
		got, err := collectANews(t, text)
		if err != nil {
			t.Fatalf("%s: parseANews: %v", name, err)
		}
		if len(got) != 1 || !slices.Contains(got[0].head, "Message-ID: <anews.Awatmath.1472>") ||
			got[0].body != "Pipeline jokes.....\n" {
			t.Errorf("%s: %d articles, want only the whole <anews.Awatmath.1472>", name, len(got))
		}
	}
}

// TestRRANewsMixedBatch: an RFC article between A-news articles of an rnews batch does not
// become the text of the one before it, and the batch is reported.
func TestRRANewsMixedBatch(t *testing.T) {
	mtQuiet(t)
	for name, cut := range map[string]string{
		"rfc article": "",
		"behind an A-news header without a title": "#! rnews 70\nAalice.1\nnet.general\nutzoo!alice!ark\nTue Jan 12 20:03:13 1982\n",
	} {
		got, err := collectANews(t, "#! rnews 90\n"+anewsWatmath+cut+"#! rnews 300\n"+
			spoolArticleText("<a@b.example>", "net.games", "s")+"#! rnews 198\n"+anewsBatch)
		if err == nil || !strings.Contains(err.Error(), "not A-news") {
			t.Errorf("%s: err = %v, want one that says the batch holds other articles", name, err)
		}
		if len(got) != 3 || got[0].body != "Pipeline jokes.....\n" {
			t.Errorf("%s: %d articles, want 3, the first with only its own text: %+v", name, len(got), got)
		}
	}
}
