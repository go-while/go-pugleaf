package main

import (
	"strings"
	"testing"
)

func TestFixRefsSparseLimit(t *testing.T) {
	const group = "test.refs.sparse"
	dir := fixRefsSetup(t, map[string]int64{group: 5}, map[string][]string{group: {
		`INSERT INTO articles (article_num, message_id, "references", headers_json) VALUES
			(3, '<3@test>', '', 'References: <a@test>'),
			(4, '<4@test>', '', NULL),
			(5, '<5@test>', '', ''),
			(80, '<80@test>', '', 'References: <b@test>'),
			(120, '<120@test>', '', 'References: <c@test>')`,
		`CREATE TRIGGER beyond_limit BEFORE UPDATE ON articles WHEN NEW.article_num NOT IN (3,80)
			BEGIN SELECT RAISE(ABORT, 'unexpected update'); END`,
	}})
	out, code := fixRefsRun(dir, "-limit=2", "-batch-size=1", "-dry-run=false", "-v=false")
	if code != 0 || strings.Contains(out, "processing: ng:") || !strings.Contains(out, "processed: 2\nTotal references fixed: 2\n") {
		t.Errorf("expected two eligible rows across a gap, exit %d\n%s", code, out)
	}
	out, code = fixRefsRun(dir)
	if code != 0 || !strings.Contains(out, "processed: 3\nTotal references fixed: 1\n") {
		t.Errorf("expected only the last row to remain, exit %d\n%s", code, out)
	}
}

func TestFixRefsInvalidBounds(t *testing.T) {
	for _, arg := range []string{"-limit=-1", "-batch-size=0", "-batch-size=-1"} {
		if out, code := fixRefsRun(t.TempDir(), arg); code != 1 || !strings.Contains(out, strings.Split(arg, "=")[0]) {
			t.Errorf("%s: expected usage error, exit %d\n%s", arg, code, out)
		}
	}
}
