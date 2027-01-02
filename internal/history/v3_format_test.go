package history

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

var v3TestSalt = []byte("0123456789abcdef")

func TestV3Key(t *testing.T) {
	// md5("") = d41d8cd98f00b204..., first 64 bits as int64 (empty salt)
	if k := V3Key(nil, ""); uint64(k) != 0xd41d8cd98f00b204 {
		t.Fatalf("V3Key(nil, \"\") = %#x", k)
	}
	if f := V3File(V3Key(nil, "")); f != 13 {
		t.Fatalf("file = %d, want 13", f)
	}
	// salt first: md5("salt") = ceb20772e0c9d240...
	if k := V3Key([]byte("salt"), ""); uint64(k) != 0xceb20772e0c9d240 || V3File(k) != 12 {
		t.Fatalf("salted key %#x file %d", uint64(k), V3File(k))
	}
	if V3Key(v3TestSalt, "<a@b>") == V3Key(v3TestSalt, "<a@B>") {
		t.Fatal("message-ids must be hashed exactly")
	}
	if V3Key(v3TestSalt, "<x@y>") == V3Key(nil, "<x@y>") {
		t.Fatal("the salt must change the key")
	}
	for i := 0; i < 1000; i++ {
		k := V3Key(v3TestSalt, "<k"+strings.Repeat("y", i%13)+"@x>"+time.Duration(i).String())
		if f := V3File(k); f < 0 || f >= V3NumFiles {
			t.Fatalf("file %d out of range", f)
		}
	}
	if V3FileName(10) != "hist3_a.sqlite3" {
		t.Fatalf("file name %q", V3FileName(10))
	}
}

func TestV3LocsRoundTrip(t *testing.T) {
	cases := [][]Location{
		{},
		{{GroupID: 1, ArticleNum: 0}},
		{{GroupID: 212345, ArticleNum: 7_240_000}, {GroupID: 3, ArticleNum: 1}},
		{{GroupID: 1 << 40, ArticleNum: 1<<63 - 1}},
	}
	for _, c := range cases {
		got, err := V3DecodeLocs(V3EncodeLocs(c))
		if err != nil || !reflect.DeepEqual(got, c) {
			t.Fatalf("round trip %+v -> %+v %v", c, got, err)
		}
	}
	// one typical location is small: group id < 2^21 and article < 2^28 fit in 7 bytes
	if n := len(V3EncodeLocs([]Location{{GroupID: 212345, ArticleNum: 7_240_000}})); n > 7 {
		t.Fatalf("one location takes %d bytes", n)
	}
}

func TestV3DecodeLocsRefusals(t *testing.T) {
	bad := [][]byte{
		{0x80},                   // truncated varint
		{0x05},                   // group without article number
		{0x00, 0x01},             // group id 0
		{0x05, 0x01, 0x05, 0x02}, // group 5 twice
		{0x05, 0x01, 0x80},       // trailing truncated pair
		{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01, 0x01}, // group id over int64
		{0x85, 0x00, 0x01}, // overlong varint for group 5
		{0x05, 0x81, 0x00}, // overlong varint for article 1
	}
	for _, b := range bad {
		if _, err := V3DecodeLocs(b); !errors.Is(err, ErrV3Locs) {
			t.Fatalf("decoded bad blob %x: %v", b, err)
		}
	}
}

func TestV3ApplyAddRules(t *testing.T) {
	base := []Location{{GroupID: 1, ArticleNum: 10}, {GroupID: 2, ArticleNum: 0}}
	cases := []struct {
		name    string
		gid     int64
		num     int64
		want    []Location
		changed bool
	}{
		{"new group appended", 3, 5, []Location{{1, 10}, {2, 0}, {3, 5}}, true},
		{"new group without number", 3, 0, []Location{{1, 10}, {2, 0}, {3, 0}}, true},
		{"same number is a no-op", 1, 10, base, false},
		{"add without number never changes", 1, 0, base, false},
		{"numbered add rewrites a different number", 1, 11, []Location{{1, 11}, {2, 0}}, true},
		{"numbered add fills an unknown number", 2, 7, []Location{{1, 10}, {2, 7}}, true},
		{"negative number counts as unknown", 2, -1, base, false},
	}
	for _, c := range cases {
		got, changed := V3ApplyAdd(base, c.gid, c.num)
		if changed != c.changed || !reflect.DeepEqual(got, c.want) {
			t.Fatalf("%s: got %+v changed=%v, want %+v changed=%v", c.name, got, changed, c.want, c.changed)
		}
	}
	if !reflect.DeepEqual(base, []Location{{1, 10}, {2, 0}}) {
		t.Fatal("V3ApplyAdd modified its input")
	}
	if got, changed := V3ApplyAdd(nil, 9, 0); !changed || !reflect.DeepEqual(got, []Location{{9, 0}}) {
		t.Fatalf("add to empty: %+v %v", got, changed)
	}
}

func TestV3ApplyRemoveRules(t *testing.T) {
	base := []Location{{GroupID: 1, ArticleNum: 10}, {GroupID: 2, ArticleNum: 0}, {GroupID: 3, ArticleNum: 4}}
	got, changed := V3ApplyRemove(base, 2)
	if !changed || !reflect.DeepEqual(got, []Location{{1, 10}, {3, 4}}) {
		t.Fatalf("remove middle: %+v %v", got, changed)
	}
	if got, changed := V3ApplyRemove(base, 9); changed || !reflect.DeepEqual(got, base) {
		t.Fatalf("remove absent: %+v %v", got, changed)
	}
	if got, changed := V3ApplyRemove([]Location{{5, 1}}, 5); !changed || len(got) != 0 {
		t.Fatalf("remove last: %+v %v", got, changed)
	}
	if !reflect.DeepEqual(base, []Location{{1, 10}, {2, 0}, {3, 4}}) {
		t.Fatal("V3ApplyRemove modified its input")
	}
}

func TestV3VersionFile(t *testing.T) {
	v := V3Version{Format: V3FormatVersion, Files: V3NumFiles, Created: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)}
	copy(v.Salt[:], v3TestSalt)
	text := V3FormatVersionFile(v)
	got, err := V3ParseVersionFile(text)
	if err != nil || got != v {
		t.Fatalf("round trip: %+v %v\n%s", got, err, text)
	}
	bad := []string{
		"",
		"pugleaf-history v4\nformat 1\nfiles 16\ncreated 2026-12-03T12:00:00Z\n",
		strings.Replace(text, "salt 3031", "salt 31", 1),
		strings.Replace(text, "salt 3031", "salt zz31", 1),
		text[:strings.Index(text, "salt")] + text[strings.Index(text, "created"):],
		strings.Replace(text, "format 1", "format 2", 1),
		strings.Replace(text, "files 16", "files 8", 1),
		text[:strings.Index(text, "created")],
		text + "colour blue\n",
		text + "files 16\n",
	}
	for _, b := range bad {
		if _, err := V3ParseVersionFile(b); !errors.Is(err, ErrV3Version) {
			t.Fatalf("accepted bad VERSION %q: %v", b, err)
		}
	}
}

func TestV3NamesAndManifest(t *testing.T) {
	if V2FileName(15) != "hashdb_f.sqlite3" || V3NewFileName(2) != "hist3_2.sqlite3.new" || V3DoneFileName(11) != "hist3_b.done" {
		t.Fatal("file names")
	}
	m := V3Manifest{Kind: V3ManifestMigrate, RunID: "20261203T120000Z-1", SourcesHash: strings.Repeat("ab", 32),
		Created: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)}
	copy(m.Salt[:], v3TestSalt)
	text := V3FormatManifest(m)
	got, err := V3ParseManifest(text)
	if err != nil || got != m {
		t.Fatalf("round trip: %+v %v\n%s", got, err, text)
	}
	m.Kind, m.SourcesHash = V3ManifestInit, ""
	if got, err := V3ParseManifest(V3FormatManifest(m)); err != nil || got != m {
		t.Fatalf("init manifest with empty sources: %+v %v", got, err)
	}
	bad := []string{
		"",
		strings.Replace(text, "kind migrate", "kind upgrade", 1),
		strings.Replace(text, "run-id 20261203T120000Z-1", "run-id a/b", 1),
		strings.Replace(text, "sources abab", "sources zzab", 1),
		strings.Replace(text, "salt 3031", "salt 31", 1),
		text[:strings.Index(text, "created")],
		text + "kind init\n",
		text + "colour blue\n",
	}
	for _, b := range bad {
		if _, err := V3ParseManifest(b); !errors.Is(err, ErrV3Version) {
			t.Fatalf("accepted bad manifest %q: %v", b, err)
		}
	}
}

func TestV3ParseErrorsHideSalt(t *testing.T) {
	v := V3Version{Format: V3FormatVersion, Files: V3NumFiles, Created: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)}
	copy(v.Salt[:], v3TestSalt)
	text := V3FormatVersionFile(v)
	saltLine := text[strings.Index(text, "salt "):]
	saltLine = saltLine[:strings.Index(saltLine, "\n")+1]
	m := V3Manifest{Kind: V3ManifestInit, RunID: "r1", Created: v.Created}
	copy(m.Salt[:], v3TestSalt)
	mtext := V3FormatManifest(m)
	for _, bad := range []string{
		text + saltLine, // duplicate salt line
		strings.Replace(text, "salt 3031", "salt 3031zz", 1), // malformed salt
	} {
		_, err := V3ParseVersionFile(bad)
		if err == nil || strings.Contains(err.Error(), "30313233") {
			t.Fatalf("VERSION error leaks the salt: %v", err)
		}
	}
	for _, bad := range []string{mtext + saltLine, strings.Replace(mtext, "salt 3031", "salt 3031zz", 1)} {
		_, err := V3ParseManifest(bad)
		if err == nil || strings.Contains(err.Error(), "30313233") {
			t.Fatalf("MANIFEST error leaks the salt: %v", err)
		}
	}
}
