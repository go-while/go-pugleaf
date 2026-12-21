package common

import "strings"

// PrependPathIdentity returns path with this server's Path identity in front, and the
// cluster name left of it when cluster is set (INN inn.conf pathhost and pathcluster):
// "<cluster>!<identity>!<path>". A path that already starts with "<cluster>!<identity>!"
// is returned unchanged, one that starts with "<identity>!" only gets "<cluster>!" in front,
// and a leftmost element equal to the cluster (without case) is dropped first, so the
// cluster name appears once (innd Hassamecluster: an article from another member of the
// cluster). An empty cluster writes "<identity>!" unless the path already starts with it,
// as before the setting existed. The callers decide what an empty identity means.
func PrependPathIdentity(path, cluster, identity string) string {
	own := identity + "!"
	if cluster != "" {
		if first, rest, ok := strings.Cut(path, "!"); ok && strings.EqualFold(strings.TrimSpace(first), cluster) {
			if strings.HasPrefix(rest, own) {
				return path
			}
			path = rest
		}
	}
	if !strings.HasPrefix(path, own) {
		path = own + path
	}
	if cluster == "" {
		return path
	}
	return cluster + "!" + path
}

// ValidPathIdentity reports whether s can be one Path element (the PathCluster setting, one
// entry of peers.out_excludes): not empty, no '!', ',', white space or control character.
func ValidPathIdentity(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if b := s[i]; b <= ' ' || b == 0x7f || b == '!' || b == ',' {
			return false
		}
	}
	return true
}

// ParsePathExcludes splits peers.out_excludes (a comma list of Path identities, INN newsfeeds
// "sitename/exclude,exclude") into its entries, trimmed, empty ones dropped.
func ParsePathExcludes(list string) []string {
	var out []string
	for _, e := range strings.Split(list, ",") {
		if e = strings.TrimSpace(e); e != "" {
			out = append(out, e)
		}
	}
	return out
}
