package main

import "testing"

// TestRv1215ParseActiveAlias (issues.md #15): an alias status "=group" is kept as is, like
// the active-file import keeps it; an alias without a valid group name is still refused.
func TestRv1215ParseActiveAlias(t *testing.T) {
	e, err := parseActiveLine("rv1215.old 10 1 =rv1215.new", 1, "active")
	if err != nil {
		t.Fatalf("parseActiveLine(alias): %v", err)
	}
	if e.Status != "=rv1215.new" {
		t.Fatalf("Status = %q, want =rv1215.new", e.Status)
	}
	for _, status := range []string{"=", "=bad..name", "yy", "q"} {
		if _, err := parseActiveLine("rv1215.old 10 1 "+status, 1, "active"); err == nil {
			t.Errorf("parseActiveLine(status %q) accepted, want an error", status)
		}
	}
}
