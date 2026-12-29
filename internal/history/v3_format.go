package history

// History index v3 format (plan .claude/plans/wip/history-v3.md).
//
// 16 SQLite files hist3_X.sqlite3 in the history directory (X = top 4 key bits). Each holds
//
//	loc(k INTEGER PRIMARY KEY, v BLOB NOT NULL)  one row per message-id with locations
//	rej(k INTEGER PRIMARY KEY, day INTEGER NOT NULL)  remembered rejects
//
// k is the first 64 bits of MD5(salt || message-id) as a signed integer, with a secret random 16-byte salt per
// installation (kept in VERSION, mode 0600), so a peer cannot forge message-ids that collide with ones the server
// has not ingested yet; v is the list of (group id, article number) pairs as unsigned varints (article number
// 0 = unknown), one pair per group. A VERSION file marks the directory as v3. This file holds the format and the v2
// rules as pure functions; it does no I/O.

import (
	"crypto/md5"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	V3FormatVersion = 1
	V3NumFiles      = 16
	V3VersionFile   = "VERSION"
	V3VersionLine   = "pugleaf-history v3"
	V3PageSize      = 16384 // fastest for history-like rows in the 2026-11-29 matrix test
	V3SaltSize      = 16

	// V3SchemaLoc and V3SchemaRej create the tables of one file; V3SchemaRejDay indexes the reject days for
	// PruneRejects.
	V3SchemaLoc    = `CREATE TABLE IF NOT EXISTS loc (k INTEGER PRIMARY KEY, v BLOB NOT NULL)`
	V3SchemaRej    = `CREATE TABLE IF NOT EXISTS rej (k INTEGER PRIMARY KEY, day INTEGER NOT NULL)`
	V3SchemaRejDay = `CREATE INDEX IF NOT EXISTS rej_day ON rej(day)`
)

var (
	ErrV3Locs    = errors.New("history v3: invalid location blob")
	ErrV3Version = errors.New("history v3: invalid VERSION file")
)

// V3Key is the first 64 bits of MD5(salt || exact message-id bytes) (no case folding) as a signed int64 (SQLite
// INTEGER PRIMARY KEY takes the full range). Two different message-ids share a key with a chance of about n^2/2^65
// for the whole index.
func V3Key(salt []byte, messageID string) int64 {
	h := md5.New()
	h.Write(salt)
	h.Write([]byte(messageID))
	var sum [md5.Size]byte
	h.Sum(sum[:0])
	return int64(binary.BigEndian.Uint64(sum[0:8]))
}

// V3File is the file (0..15) holding key k: its top 4 bits.
func V3File(k int64) int { return int(uint64(k) >> 60) }

// V3FileName is the name of file i in the history directory.
func V3FileName(i int) string { return fmt.Sprintf("hist3_%x.sqlite3", i) }

// V3EncodeLocs encodes locations as (group id, article number) unsigned varint pairs. The caller keeps one location
// per group with group id > 0 and article number >= 0 (V3ApplyAdd/V3ApplyRemove do).
func V3EncodeLocs(locs []Location) []byte {
	buf := make([]byte, 0, len(locs)*(binary.MaxVarintLen32+binary.MaxVarintLen32))
	for _, l := range locs {
		buf = binary.AppendUvarint(buf, uint64(l.GroupID))
		buf = binary.AppendUvarint(buf, uint64(l.ArticleNum))
	}
	return buf
}

// V3DecodeLocs decodes a location blob strictly: complete, minimal varint pairs, group ids > 0 and unique, values
// within int64.
func V3DecodeLocs(v []byte) ([]Location, error) {
	locs := make([]Location, 0, 2)
	for len(v) > 0 {
		gid, n := binary.Uvarint(v)
		if n <= 0 || n != v3UvarintLen(gid) {
			return nil, fmt.Errorf("%w: bad group id varint", ErrV3Locs)
		}
		v = v[n:]
		num, n := binary.Uvarint(v)
		if n <= 0 || n != v3UvarintLen(num) {
			return nil, fmt.Errorf("%w: bad article number varint", ErrV3Locs)
		}
		v = v[n:]
		if gid == 0 || gid > 1<<63-1 || num > 1<<63-1 {
			return nil, fmt.Errorf("%w: group id %d article %d", ErrV3Locs, gid, num)
		}
		for _, l := range locs {
			if l.GroupID == int64(gid) {
				return nil, fmt.Errorf("%w: group %d twice", ErrV3Locs, gid)
			}
		}
		locs = append(locs, Location{GroupID: int64(gid), ArticleNum: int64(num)})
	}
	return locs, nil
}

// v3UvarintLen is the length of the minimal unsigned varint encoding of x.
func v3UvarintLen(x uint64) int {
	n := 1
	for x >= 0x80 {
		x >>= 7
		n++
	}
	return n
}

// V3ApplyAdd applies "the message-id is stored in groupID as articleNum (0 = unknown)" with the v2 rules: a group is
// never stored twice; an add with a number is authoritative (fills an unknown number, rewrites a different one); an
// add without a number never changes an existing location. New groups are appended. The input is not modified.
func V3ApplyAdd(locs []Location, groupID, articleNum int64) (out []Location, changed bool) {
	if articleNum < 0 {
		articleNum = 0
	}
	for i, l := range locs {
		if l.GroupID != groupID {
			continue
		}
		if articleNum == 0 || l.ArticleNum == articleNum {
			return locs, false
		}
		out = append([]Location(nil), locs...)
		out[i].ArticleNum = articleNum
		return out, true
	}
	out = append(append(make([]Location, 0, len(locs)+1), locs...), Location{GroupID: groupID, ArticleNum: articleNum})
	return out, true
}

// V3ApplyRemove applies "the message-id is no longer stored in groupID". v2 removes the exact "id:num" or plain
// "id" token and otherwise every token of the group (a stale number); a group is stored at most once, so in every
// case the group's location goes, whatever number the caller passed. The input is not modified; an empty result
// means the loc row is deleted.
func V3ApplyRemove(locs []Location, groupID int64) (out []Location, changed bool) {
	for i, l := range locs {
		if l.GroupID == groupID {
			out = make([]Location, 0, len(locs)-1)
			out = append(append(out, locs[:i]...), locs[i+1:]...)
			return out, true
		}
	}
	return locs, false
}

// V3Version is the content of the VERSION file of a v3 or v4 history directory (written with mode 0600: the salt is
// secret).
type V3Version struct {
	Format     int
	Files      int
	Salt       [V3SaltSize]byte
	Created    time.Time
	BucketSize int // v4 only; 0 = a v3 index
}

// IsV4 reports whether the directory holds a v4 index.
func (v *V3Version) IsV4() bool { return v.BucketSize != 0 }

// V3FormatVersionFile renders a VERSION file.
func V3FormatVersionFile(v V3Version) string {
	if v.IsV4() {
		return fmt.Sprintf("%s\nformat %d\nfiles %d\nbucket-size %d\nsalt %x\ncreated %s\n", V4VersionLine, v.Format, v.Files,
			v.BucketSize, v.Salt[:], v.Created.UTC().Format(time.RFC3339))
	}
	return fmt.Sprintf("%s\nformat %d\nfiles %d\nsalt %x\ncreated %s\n", V3VersionLine, v.Format, v.Files, v.Salt[:],
		v.Created.UTC().Format(time.RFC3339))
}

// V3ParseVersionFile parses the VERSION file of a v3 index; the one of a v4 index is an error.
func V3ParseVersionFile(text string) (V3Version, error) {
	v, err := ParseVersionFile(text)
	if err == nil && v.IsV4() {
		return V3Version{}, fmt.Errorf("%w: a v4 index, not v3", ErrV3Version)
	}
	return v, err
}

// ParseVersionFile parses a VERSION file strictly: the first line must be V3VersionLine or V4VersionLine, every key
// known, once, and present.
func ParseVersionFile(text string) (V3Version, error) {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	keys, format := []string{"format", "files", "salt", "created"}, V3FormatVersion
	switch strings.TrimSpace(lines[0]) {
	case V3VersionLine:
	case V4VersionLine:
		keys, format = append(keys, "bucket-size"), V4FormatVersion
	default:
		return V3Version{}, fmt.Errorf("%w: first line is not %q", ErrV3Version, V3VersionLine)
	}
	var v V3Version
	seen := map[string]bool{}
	for _, line := range lines[1:] {
		key, value, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok || seen[key] {
			return V3Version{}, fmt.Errorf("%w: line %q", ErrV3Version, v3SafeLine(line))
		}
		seen[key] = true
		var err error
		switch key {
		case "bucket-size":
			v.BucketSize, err = strconv.Atoi(value)
			if err == nil && !V4ValidBucketSize(v.BucketSize) {
				err = errors.New("not a bucket size")
			}
		case "format":
			v.Format, err = strconv.Atoi(value)
		case "files":
			v.Files, err = strconv.Atoi(value)
		case "salt":
			var b []byte
			b, err = hex.DecodeString(value)
			if err == nil && len(b) != V3SaltSize {
				err = fmt.Errorf("salt of %d bytes", len(b))
			}
			copy(v.Salt[:], b)
		case "created":
			v.Created, err = time.Parse(time.RFC3339, value)
		default:
			err = errors.New("unknown key")
		}
		if err != nil {
			return V3Version{}, fmt.Errorf("%w: line %q: %v", ErrV3Version, v3SafeLine(line), err)
		}
	}
	for _, key := range keys {
		if !seen[key] {
			return V3Version{}, fmt.Errorf("%w: missing %s", ErrV3Version, key)
		}
	}
	switch {
	case len(seen) != len(keys): // bucket-size in a v3 file
		return V3Version{}, fmt.Errorf("%w: unknown key", ErrV3Version)
	case v.Format != format:
		return V3Version{}, fmt.Errorf("%w: format %d (this build reads %d)", ErrV3Version, v.Format, format)
	case v.Files != V3NumFiles:
		return V3Version{}, fmt.Errorf("%w: %d files", ErrV3Version, v.Files)
	}
	return v, nil
}

// File and directory names shared by the v3 backend and the migration tool (plan section 7-8).
const (
	V3ManifestFile = "MANIFEST"          // init/migrate/rebuild in progress (mode 0600, holds the salt)
	V3SourcesFile  = "MANIFEST.sources"  // the migration's source fingerprint list (diagnostics; its hash is in MANIFEST)
	V3InitLockFile = "history.init.lock" // exclusive flock while a process without VERSION classifies the directory
	V3V2ArchiveDir = "v2-pre-migration"  // where the migration moves the v2 files
)

// V2FileName is the name of v2 history file i (the migration moves it and leaves a placeholder directory).
func V2FileName(i int) string { return fmt.Sprintf("hashdb_%x.sqlite3", i) }

// V3NewFileName is the staging name of v3 file i during an init, migration or rebuild.
func V3NewFileName(i int) string { return V3FileName(i) + ".new" }

// V3DoneFileName is the done marker of v3 file i (independent of the .new suffix, so it survives the rename).
func V3DoneFileName(i int) string { return fmt.Sprintf("hist3_%x.done", i) }

// Manifest kinds.
const (
	V3ManifestInit    = "init"
	V3ManifestMigrate = "migrate"
	V3ManifestRebuild = "rebuild"
)

// V3Manifest is the content of MANIFEST: written (temp file, fsync, rename, directory fsync; mode 0600) before an
// init, migration or rebuild creates anything, removed after VERSION. SourcesHash is the hex SHA-256 of the source
// fingerprint list (empty for init); a re-run reuses finished work only while it still matches.
type V3Manifest struct {
	Kind        string
	RunID       string // [A-Za-z0-9._-]{1,64}
	Salt        [V3SaltSize]byte
	SourcesHash string // "" or 64 hex digits
	Created     time.Time
}

// V3FormatManifest renders a MANIFEST file.
func V3FormatManifest(m V3Manifest) string {
	return fmt.Sprintf("pugleaf-history v3 manifest\nkind %s\nrun-id %s\nsalt %x\nsources %s\ncreated %s\n",
		m.Kind, m.RunID, m.Salt[:], m.SourcesHash, m.Created.UTC().Format(time.RFC3339))
}

// V3ParseManifest parses a MANIFEST file strictly (every key once, all present; "sources" may be empty).
func V3ParseManifest(text string) (V3Manifest, error) {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if strings.TrimSpace(lines[0]) != "pugleaf-history v3 manifest" {
		return V3Manifest{}, fmt.Errorf("%w: not a v3 manifest", ErrV3Version)
	}
	var m V3Manifest
	seen := map[string]bool{}
	for _, line := range lines[1:] {
		key, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		if key == "" || seen[key] {
			return V3Manifest{}, fmt.Errorf("%w: manifest line %q", ErrV3Version, v3SafeLine(line))
		}
		seen[key] = true
		var err error
		switch key {
		case "kind":
			m.Kind = value
			if value != V3ManifestInit && value != V3ManifestMigrate && value != V3ManifestRebuild {
				err = errors.New("unknown kind")
			}
		case "run-id":
			m.RunID = value
			if !v3ValidRunID(value) {
				err = errors.New("bad run id")
			}
		case "salt":
			var b []byte
			b, err = hex.DecodeString(value)
			if err == nil && len(b) != V3SaltSize {
				err = fmt.Errorf("salt of %d bytes", len(b))
			}
			copy(m.Salt[:], b)
		case "sources":
			m.SourcesHash = value
			if value != "" {
				if b, herr := hex.DecodeString(value); herr != nil || len(b) != 32 {
					err = errors.New("sources must be empty or a hex SHA-256")
				}
			}
		case "created":
			m.Created, err = time.Parse(time.RFC3339, value)
		default:
			err = errors.New("unknown key")
		}
		if err != nil {
			return V3Manifest{}, fmt.Errorf("%w: manifest line %q: %v", ErrV3Version, v3SafeLine(line), err)
		}
	}
	for _, key := range []string{"kind", "run-id", "salt", "sources", "created"} {
		if !seen[key] {
			return V3Manifest{}, fmt.Errorf("%w: manifest missing %s", ErrV3Version, key)
		}
	}
	return m, nil
}

// v3SafeLine is a VERSION/MANIFEST line for an error message, with the value of a salt line removed (the salt is
// secret; a malformed or duplicate salt line must not end up in logs).
func v3SafeLine(line string) string {
	if key, _, _ := strings.Cut(strings.TrimSpace(line), " "); key == "salt" {
		return "salt <redacted>"
	}
	return line
}

func v3ValidRunID(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}
