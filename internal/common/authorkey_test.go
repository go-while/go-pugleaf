package common

import "testing"

// TestAuthorKey: the address of the two From forms of Usenet, lower-cased (ASCII only, like
// SQLite's lower()); internal/database checks that AuthorKeySQL gives the same keys.
func TestAuthorKey(t *testing.T) {
	for _, tc := range []struct{ from, want string }{
		{"Stelios Stagakis <Stel@Example.COM>", "stel@example.com"},
		{"stel@example.com (Stelios Stagakis)", "stel@example.com"},
		{"  STEL@EXAMPLE.COM  ", "stel@example.com"},
		{"stel...@example.com", "stel...@example.com"},
		{"=?UTF-8?Q?St=C3=A9lios?= <stel@example.com>", "stel@example.com"},
		{"Jörg <JÖRG@Example.de>", "jÖrg@example.de"},
		{"Name < spaced@example.net >", "spaced@example.net"},
		{"Name <broken@example.org", "name"},
		{"<>", ""},
		{"", ""},
		{"   ", ""},
	} {
		if got := AuthorKey(tc.from); got != tc.want {
			t.Errorf("AuthorKey(%q) = %q, want %q", tc.from, got, tc.want)
		}
	}
}
