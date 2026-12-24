package processor

// Regression tests for the 2026-12-15 review findings on analyze.go (issues.md #27, #28).

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/nntp"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// analyzeGroupPool returns a pool to a fake provider that answers GROUP with
// "211 count low high <group>".
func analyzeGroupPool(t *testing.T, count, low, high int64) *nntp.Pool {
	t.Helper()
	srv := fakeserver.New(t, fakeserver.Options{Deadline: testWait, Handler: func(c *fakeserver.Conn) {
		for {
			line, err := c.ReadLine()
			if err != nil {
				return
			}
			f := strings.Fields(line)
			if len(f) == 0 {
				_ = c.WriteLines("500 empty command")
				continue
			}
			switch strings.ToUpper(f[0]) {
			case "QUIT":
				_ = c.WriteLines("205 closing connection")
				return
			case "MODE":
				_ = c.WriteLines("200 reader mode")
			case "CAPABILITIES":
				_ = c.WriteLines("101 capability list follows", "VERSION 2", "READER", ".")
			case "DATE":
				_ = c.WriteLines("111 " + time.Now().UTC().Format("20060102150405"))
			case "GROUP":
				if len(f) != 2 {
					_ = c.WriteLines("501 syntax error")
					continue
				}
				_ = c.WriteLines(fmt.Sprintf("211 %d %d %d %s", count, low, high, f[1]))
			default:
				_ = c.WriteLines("500 unknown command")
			}
		}
	}})
	pool := nntp.NewPool(&nntp.BackendConfig{
		Host:               srv.Host(),
		Port:               srv.Port(),
		MaxConns:           1,
		ConnectTimeout:     30 * time.Second,
		AuthFailureBackoff: -1,
	})
	t.Cleanup(func() { _ = pool.ClosePool() })
	return pool
}

// analyzeWriteCache writes an overview cache for group with one article per number.
func analyzeWriteCache(t *testing.T, proc *Processor, group string, nums ...int64) {
	t.Helper()
	_, cacheFile, err := proc.analyzeCacheFile(group)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(cacheFile), 0o750); err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, n := range nums {
		lines = append(lines, adfOptCacheLine(n, fmt.Sprintf("<%d@x>", n), "", 100))
	}
	if err := os.WriteFile(cacheFile, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// analyzeCaptureStdout returns what fn prints to os.Stdout.
func analyzeCaptureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(r)
		_ = r.Close()
		done <- string(b)
	}()
	saved := os.Stdout
	os.Stdout = w
	func() {
		defer func() {
			os.Stdout = saved
			_ = w.Close()
		}()
		fn()
	}()
	return <-done
}

// analyzeCheckExport checks total_articles, first_article and last_article of the
// JSON or CSV export of group in outDir.
func analyzeCheckExport(t *testing.T, format, outDir, group string, total, first, last int64) {
	t.Helper()
	want := []string{fmt.Sprint(total), fmt.Sprint(first), fmt.Sprint(last)}
	var got []string
	switch format {
	case "json":
		data, err := os.ReadFile(filepath.Join(outDir, group+".json"))
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatal(err)
		}
		got = []string{fmt.Sprint(m["total_articles"]), fmt.Sprint(m["first_article"]), fmt.Sprint(m["last_article"])}
	case "csv":
		f, err := os.Open(filepath.Join(outDir, strings.Split(group, ".")[0]+".csv"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		rows, err := csv.NewReader(f).ReadAll()
		if err != nil || len(rows) != 2 {
			t.Fatalf("csv rows = %q, %v", rows, err)
		}
		got = []string{rows[1][2], rows[1][4], rows[1][5]}
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("%s export total/first/last = %v, want %v", format, got, want)
	}
}

// #27: a complete sparse group (count 2, numbers 1 and 100) reports the server's count,
// not Last-First+1, and no missing articles.
func TestAnalyzeSparseGroupUsesServerCount(t *testing.T) {
	const group = "alt.test.sparse"
	pool := analyzeGroupPool(t, 2, 1, 100)
	for _, format := range []string{"json", "csv"} {
		proc := &Processor{Pool: pool, AnalyzeDataDir: t.TempDir()}
		analyzeWriteCache(t, proc, group, 1, 100)
		outDir := t.TempDir()
		var a *GroupAnalysis
		text := analyzeCaptureStdout(t, func() {
			var err error
			a, err = proc.AnalyzeMode(group, false, 0, "", "", format, false, false, false, outDir)
			if err != nil {
				t.Fatalf("AnalyzeMode: %v", err)
			}
		})
		if a.TotalArticles != 2 || a.CachedArticles != 2 || a.FirstArticle != 1 || a.LastArticle != 100 {
			t.Fatalf("analysis total=%d cached=%d range %d-%d, want 2, 2, 1-100",
				a.TotalArticles, a.CachedArticles, a.FirstArticle, a.LastArticle)
		}
		if !strings.Contains(text, "Group Size (server estimate): 2 articles (range 1 - 100)\n") || strings.Contains(text, "missing") {
			t.Fatalf("text output:\n%s", text)
		}
		analyzeCheckExport(t, format, outDir, group, 2, 1, 100)
	}
}

// #27: -cache-stats (no GROUP reply) reports the cached count and number range, labelled
// as cached, instead of zeros.
func TestAnalyzeCacheStatsLabelsCachedCount(t *testing.T) {
	const group = "alt.test.sparse"
	for _, format := range []string{"json", "csv"} {
		proc, _ := adfOptProc(t, "h.example")
		analyzeWriteCache(t, proc, group, 1, 100)
		outDir := t.TempDir()
		var a *GroupAnalysis
		text := analyzeCaptureStdout(t, func() {
			var err error
			a, err = proc.AnalyzeMode(group, false, 0, "", "", format, false, false, true, outDir)
			if err != nil {
				t.Fatalf("AnalyzeMode -cache-stats: %v", err)
			}
		})
		if a.TotalArticles != 2 || a.CachedArticles != 2 || a.FirstArticle != 1 || a.LastArticle != 100 {
			t.Fatalf("cache stats total=%d cached=%d range %d-%d, want 2, 2, 1-100",
				a.TotalArticles, a.CachedArticles, a.FirstArticle, a.LastArticle)
		}
		if !strings.Contains(text, "Group Size (cached): 2 articles (cached range 1 - 100)\n") || strings.Contains(text, "missing") {
			t.Fatalf("text output:\n%s", text)
		}
		analyzeCheckExport(t, format, outDir, group, 2, 1, 100)
	}
}

// #28: a valid row does not hide a malformed nonblank row; blank lines stay allowed.
func TestAnalyzeValidateCacheRejectsMalformedRows(t *testing.T) {
	const group = "alt.test.validate"
	valid := adfOptCacheLine(1, "<1@x>", "", 100)
	cases := []struct {
		name    string
		rows    []string
		wantErr bool
	}{
		{"valid and blank", []string{valid, "", adfOptCacheLine(2, "<2@x>", "", 100)}, false},
		{"three fields", []string{valid, "2\tsubj\tfrom"}, true},
		{"empty article number", []string{valid, adfOptCacheLine(2, "<2@x>", "", 100)[1:]}, true},
		{"non-numeric article number", []string{valid, "x" + adfOptCacheLine(2, "<2@x>", "", 100)}, true},
	}
	for _, c := range cases {
		proc, _ := adfOptProc(t, "h.example")
		_, cacheFile, err := proc.analyzeCacheFile(group)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(cacheFile), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cacheFile, []byte(strings.Join(c.rows, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		err = proc.ValidateCacheIntegrity(group)
		if (err != nil) != c.wantErr {
			t.Errorf("%s: ValidateCacheIntegrity = %v, want error %v", c.name, err, c.wantErr)
		}
	}
}
