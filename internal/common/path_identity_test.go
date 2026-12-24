package common

import (
	"strings"
	"testing"
)

// TestPrependPathIdentity: the cluster (INN pathcluster) is written left of our identity once:
// a leftmost cluster element is dropped first, an existing prefix is kept; without a cluster
// the result is "<identity>!" in front unless the path already starts with it.
func TestPrependPathIdentity(t *testing.T) {
	for _, c := range []struct{ path, cluster, identity, want string }{
		{"peer!not-for-mail", "", "ours", "ours!peer!not-for-mail"},
		{"ours!peer!not-for-mail", "", "ours", "ours!peer!not-for-mail"},
		{"oursx!peer", "", "ours", "ours!oursx!peer"},
		{"peer!not-for-mail", "", "", "!peer!not-for-mail"}, // as threading.go did without a hostname
		{"peer!not-for-mail", "cl", "ours", "cl!ours!peer!not-for-mail"},
		{"cl!member2!not-for-mail", "cl", "ours", "cl!ours!member2!not-for-mail"},
		{"CL!member2!not-for-mail", "cl", "ours", "cl!ours!member2!not-for-mail"},
		{"cl!ours!peer!not-for-mail", "cl", "ours", "cl!ours!peer!not-for-mail"},
		{"Cl!ours!peer", "cl", "ours", "Cl!ours!peer"},
		{"ours!.POSTED!not-for-mail", "cl", "ours", "cl!ours!.POSTED!not-for-mail"},
		{"clx!peer", "cl", "ours", "cl!ours!clx!peer"},
		{"peer!cl!x", "cl", "ours", "cl!ours!peer!cl!x"},
	} {
		got := PrependPathIdentity(c.path, c.cluster, c.identity)
		if got != c.want {
			t.Errorf("PrependPathIdentity(%q, %q, %q) = %q, want %q", c.path, c.cluster, c.identity, got, c.want)
		}
		if again := PrependPathIdentity(got, c.cluster, c.identity); c.identity != "" && again != got {
			t.Errorf("PrependPathIdentity not idempotent on %q: %q", got, again)
		}
	}
}

func TestValidPathIdentityAndExcludes(t *testing.T) {
	for _, s := range []string{"news.example.org", "cl", "a-b_c:1"} {
		if !ValidPathIdentity(s) {
			t.Errorf("ValidPathIdentity(%q) = false", s)
		}
	}
	for _, s := range []string{"", "a!b", "a b", "a,b", "a\tb", "a\x7f"} {
		if ValidPathIdentity(s) {
			t.Errorf("ValidPathIdentity(%q) = true", s)
		}
	}
	if got := strings.Join(ParsePathExcludes(" a.example , ,b.example,"), "|"); got != "a.example|b.example" {
		t.Errorf("ParsePathExcludes = %q", got)
	}
	if got := ParsePathExcludes(""); len(got) != 0 {
		t.Errorf("ParsePathExcludes(\"\") = %q", got)
	}
}
