package processor

// The fetcher skips articles over the provider's max_art_size before it downloads them:
// one XOVER of the range gives the :bytes of each article, an article above the limit is
// not requested with ARTICLE and the progress moves past it like a stored one. A missing
// bytes field is fetched as before.

import (
	"strings"
	"testing"

	"github.com/go-while/go-pugleaf/internal/nntp"
)

func TestDLArtMaxArtSizeSkipsOversized(t *testing.T) {
	const high = 3
	group := dlFakeNewGroup()
	f := &dlFake{
		high: high,
		xoverBytes: func(n int64) string {
			switch n {
			case 1:
				return "300" // small: fetched
			case 2:
				return "5000" // over the limit: skipped
			}
			return "" // no bytes field: fetched
		},
	}
	e := dlFakeSetup(t, group, f, func(cfg *nntp.BackendConfig) { cfg.Provider.MaxArtSize = 1000 })
	logs := postCommitCaptureLog(t)

	if err := e.run(1, high); err != nil {
		t.Fatalf("DownloadArticles: %v", err)
	}
	e.wantProgress(high) // past the skipped article and the fetched ones

	got := e.stored()
	if len(got) != 2 || got[dlFakeMsgID(group, 1)] != 1 || got[dlFakeMsgID(group, 3)] != 1 {
		t.Errorf("stored %v, want articles 1 and 3", got)
	}
	big := dlFakeMsgID(group, 2)
	var articles int
	for _, l := range e.srv.Lines() {
		if strings.HasPrefix(strings.ToUpper(l), "ARTICLE ") {
			articles++
			if strings.Contains(l, big) {
				t.Errorf("oversized article requested: %q", l)
			}
		}
	}
	if articles != 2 {
		t.Errorf("ARTICLE commands = %d, want 2", articles)
	}
	if n := e.srv.Count("XOVER"); n != 1 {
		t.Errorf("XOVER commands = %d, want 1", n)
	}
	if n := strings.Count(logs.String(), "skipped 1 articles over max_art_size 1000"); n != 1 {
		t.Errorf("%d max_art_size log lines, want 1\n%s", n, logs.String())
	}
}

// A provider that answers XOVER with 500 is asked once: the next range sends no XOVER, and
// every article is fetched as without a limit.
func TestDLArtMaxArtSizeNoXover(t *testing.T) {
	const high = 4
	group := dlFakeNewGroup()
	e := dlFakeSetup(t, group, &dlFake{high: high}, func(cfg *nntp.BackendConfig) { cfg.Provider.MaxArtSize = 1000 })
	logs := postCommitCaptureLog(t)

	for _, r := range [][2]int64{{1, 2}, {3, 4}} {
		if err := e.run(r[0], r[1]); err != nil {
			t.Fatalf("DownloadArticles %d-%d: %v", r[0], r[1], err)
		}
	}
	e.wantStoredRange(1, high)
	e.wantProgress(high)
	if n := e.srv.Count("XOVER"); n != 1 {
		t.Errorf("XOVER commands = %d, want 1", n)
	}
	if n := e.srv.Count("ARTICLE"); n != high {
		t.Errorf("ARTICLE commands = %d, want %d", n, high)
	}
	if n := strings.Count(logs.String(), "XOVER not supported (500)"); n != 1 {
		t.Errorf("%d 'XOVER not supported' log lines, want 1\n%s", n, logs.String())
	}
}
