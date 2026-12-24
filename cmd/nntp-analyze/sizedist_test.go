package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-while/go-pugleaf/internal/processor"
)

// issues.md #29: the summary's size distribution shows each range's share of the
// articles, not count times a constant (one 1 MiB article was reported as 768 KB).
func TestWriteSizeDistributionOneMiBArticle(t *testing.T) {
	stats := &processor.ArticleSizeStats{}
	stats.AddArticleSize(1 << 20)
	path := filepath.Join(t.TempDir(), "summary.txt")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	writeSizeDistributionToFile(f, stats)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := string(data)
	for _, want := range []string{
		"< 4KB:              0 articles (  0.0%)\n",
		"> 512KB:            1 articles (100.0%)\n",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("size distribution lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "KB)") {
		t.Fatalf("size distribution still shows estimated byte totals:\n%s", out)
	}
}
