package nntp

import (
	"math"
	"testing"
	"time"
)

// ArticleDeadline: ArticleTimeout when set, else the larger of ArticleTimeoutReadFactor read
// timeouts and the article budget at ArticleMinRate; none without both; no overflow.
func TestArticleDeadline(t *testing.T) {
	budgetTime := func(b int64) time.Duration { return time.Duration(b/ArticleMinRate+1) * time.Second }
	for _, c := range []struct {
		name string
		b    *BackendConfig
		want time.Duration
	}{
		{"defaults: the 64 MiB budget at the minimum rate", &BackendConfig{}, budgetTime(DefaultClientMaxArticleBytes)},
		{"long read timeout", &BackendConfig{ReadTimeout: 10 * time.Minute}, 40 * time.Minute},
		{"small budget: the read timeouts", &BackendConfig{MaxArticleResponseBytes: 1 << 20}, ArticleTimeoutReadFactor * DefaultClientReadTimeout},
		{"no read timeout: the budget", &BackendConfig{ReadTimeout: -1, MaxArticleResponseBytes: 1 << 20}, budgetTime(1 << 20)},
		{"no budget: the read timeouts", &BackendConfig{MaxArticleResponseBytes: -1}, ArticleTimeoutReadFactor * DefaultClientReadTimeout},
		{"neither", &BackendConfig{ReadTimeout: -1, MaxArticleResponseBytes: -1}, 0},
		{"explicit", &BackendConfig{ArticleTimeout: 7 * time.Second}, 7 * time.Second},
		{"explicit none", &BackendConfig{ArticleTimeout: -1}, 0},
		{"huge read timeout saturates", &BackendConfig{ReadTimeout: time.Duration(math.MaxInt64 / 2)}, time.Duration(math.MaxInt64)},
		{"huge budget saturates", &BackendConfig{MaxArticleResponseBytes: math.MaxInt64}, time.Duration(math.MaxInt64)},
	} {
		if got := c.b.ArticleDeadline(); got != c.want {
			t.Errorf("%s: ArticleDeadline = %v, want %v", c.name, got, c.want)
		}
	}
}
