package common

import "strings"

// AuthorKeySQL is the SQLite expression of the author_key column of a group database (plan
// archive-author-and-text-search): the mail address of a From header, lower-cased. It must
// give the same result as AuthorKey for every From header; a test in internal/database runs
// both on a list of real From headers. SQLite's lower() and trim() without ICU change only
// ASCII letters and spaces, so AuthorKey does the same. NULL or an empty result gives NULL.
//
//	"Name <addr>"  -> the text between the first '<' and the next '>'
//	"addr (Name)"  -> the text up to the first space
//	"addr"         -> the whole header
const AuthorKeySQL = `NULLIF(lower(trim(CASE
	WHEN instr(from_header, '<') > 0 AND instr(substr(from_header, instr(from_header, '<') + 1), '>') > 0
		THEN substr(from_header, instr(from_header, '<') + 1, instr(substr(from_header, instr(from_header, '<') + 1), '>') - 1)
	WHEN instr(trim(from_header), ' ') > 0
		THEN substr(trim(from_header), 1, instr(trim(from_header), ' ') - 1)
	ELSE trim(from_header)
END)), '')`

// AuthorKey returns the mail address of a From header the way AuthorKeySQL computes it ("" for
// no address). Munged addresses ("stel...@") stay as they are; encoded names don't matter
// because only the address is used. It also turns a typed search address into its key.
func AuthorKey(from string) string {
	if i := strings.IndexByte(from, '<'); i >= 0 {
		rest := from[i+1:]
		if j := strings.IndexByte(rest, '>'); j >= 0 {
			return lowerASCII(strings.Trim(rest[:j], " "))
		}
	}
	f := strings.Trim(from, " ")
	if i := strings.IndexByte(f, ' '); i >= 0 {
		f = f[:i]
	}
	return lowerASCII(strings.Trim(f, " "))
}

// lowerASCII lower-cases the ASCII letters of s only, like SQLite's lower() without ICU.
func lowerASCII(s string) string {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c >= 'A' && c <= 'Z' {
			b := []byte(s)
			for j := i; j < len(b); j++ {
				if b[j] >= 'A' && b[j] <= 'Z' {
					b[j] += 'a' - 'A'
				}
			}
			return string(b)
		}
	}
	return s
}
