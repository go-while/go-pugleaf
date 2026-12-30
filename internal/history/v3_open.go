package history

// History index v3: directory classification, fresh init and opening the 16 files (plan
// history-v3 section 7). The format is in v3_format.go.
//
// An open of an existing index uses a file: URI with mode=rw (v3DSN), so it never creates a
// file. Settings of every v3 connection (a tool that writes v3 files uses the same): page_size
// V3PageSize, set before the first write of a new file; journal_mode=WAL; synchronous=NORMAL;
// busy_timeout 30000 ms; plus performanceHook (temp_store, mmap_size, wal_autocheckpoint) and
// the page cache of HistoryConfig. Schema: V3SchemaLoc, V3SchemaRej, V3SchemaRejDay.

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// ErrHistoryNotV3 is returned by the key-level operations when the index is not in v3 mode
var ErrHistoryNotV3 = errors.New("history index is not in v3 or v4 mode")

// v3DSNQuery is the URI query of every v3 connection except the page cache. mode=rw opens an
// existing file only: a file removed after the checks of openV3 is never recreated.
const v3DSNQuery = "mode=rw&_journal_mode=WAL&_synchronous=NORMAL&_busy_timeout=30000&_txlock=immediate"

// RequireV3ForFreshInit decides what NewHistory does with an empty history directory when
// HistoryConfig.Format is HistoryFormatAuto, AllowInit is false and no GroupDBs checker is set
// (so the unmounted-dataset check can not run). true, the default since every production opener
// passes GroupDBs and AllowInit (plan history-v3 wave 2): refuse like HistoryFormatV3 ("start
// once with -history-init"). false: create a v2 index as before and log a WARN (only for
// callers that still need the old behaviour). Set it before NewHistory; every open reads it.
var RequireV3ForFreshInit = true

// v3DSN is the DSN of the SQLite file at path: a file: URI of the absolute path (special
// characters escaped, as internal/database/pagesize.go does) with query.
func v3DSN(path, query string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	p := filepath.ToSlash(abs)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p // Windows "C:/x": file:///C:/x, not file://C:/x (C: read as the authority)
	}
	u := url.URL{Scheme: "file", Path: p, RawQuery: query}
	return u.String(), nil
}

const (
	// one snapshot: a loc or a rej row makes the message-id known
	sqlV3Exists = `SELECT 1 FROM loc WHERE k=?1 UNION ALL SELECT 1 FROM rej WHERE k=?1 LIMIT 1`
	// kind 1 = loc row with its blob, kind 0 = reject only
	sqlV3Lookup = `SELECT 1, v FROM loc WHERE k=?1 UNION ALL SELECT 0, NULL FROM rej WHERE k=?1 LIMIT 1`
)

// v3Index is the state of an index in v3 mode: the salt of the key and the read statements of
// every file (prepared on the file's pool, closed by Close).
type v3Index struct {
	salt   [V3SaltSize]byte
	exists [V3NumFiles]*sql.Stmt
	lookup [V3NumFiles]*sql.Stmt
	// keyFn replaces V3Key in tests that force two message-ids onto one key (no real MD5
	// collision is at hand). nil in production; set only by tests right after NewHistory,
	// before any operation is submitted.
	keyFn func(messageID string) int64
}

// key is the v3 key of messageID: V3Key with the salt of the index
func (v *v3Index) key(messageID string) int64 {
	if v.keyFn != nil {
		return v.keyFn(messageID)
	}
	return V3Key(v.salt[:], messageID)
}

// IsV3 reports whether the index runs in v3 mode
func (h *History) IsV3() bool {
	return h != nil && h.enabled && h.v3 != nil
}

// KeyOf returns the v3 key of messageID (salted, see V3Key), which v4 uses, too; ok is false in v2 mode.
func (h *History) KeyOf(messageID string) (k int64, ok bool) {
	if h.IsRemote() {
		i, err := h.remote.identify(h.remote.ctx, !h.remote.cfg.Fast)
		if err != nil {
			return 0, false
		}
		return V3Key(i.Salt, messageID), true
	}
	if h != nil && h.enabled && h.v4 != nil {
		return V3Key(h.v4.salt[:], messageID), true
	}
	if !h.IsV3() {
		return 0, false
	}
	return h.v3.key(messageID), true
}

// errV3JobRunning: an open of an existing index found history.init.lock held exclusively for
// longer than v3JobLockGrace
var errV3JobRunning = errors.New("a history job is running (history-rebuild -v3-rebuild holds this lock for its whole run): start again when it is done")

// v3JobLockGrace is how long an open of an index with VERSION present retries the init lock
// before it refuses (a process finishing an init holds it exclusively for a moment). Tests
// lower it.
var v3JobLockGrace = 10 * time.Second

// v3TestHook (tests only, nil in production) is called by openV3Locked at "before-lock" (VERSION
// was read once, the shared lock is not taken yet) and at "locked" (under the shared lock, right
// before the files are opened)
var v3TestHook func(point string)

// openIndex opens the index in v2 or v3 mode. With VERSION present it is v3: VERSION and
// MANIFEST are read again and the 16 files opened under a shared hold of the init lock
// (openV3Locked), so a rebuild, which holds the lock exclusively for its whole run, can not
// publish in between; a lock held exclusively refuses. Otherwise the directory is classified
// under the exclusive init lock (waiting for it).
func (h *History) openIndex() error {
	dir := h.config.HistoryDir
	ver, err := readV3Version(dir)
	if err != nil {
		return err
	}
	if ver != nil {
		if h.config.Format == HistoryFormatV2 {
			return fmt.Errorf("history directory %s holds a v3 or v4 index (VERSION): v2 mode refused", dir)
		}
		if ver.IsV4() {
			return h.openV4(dir)
		}
		if done, err := h.openV3Locked(dir); done || err != nil {
			return err
		}
		// VERSION disappeared meanwhile: classify the directory as below
	}
	unlock, err := lockV3Init(filepath.Join(dir, V3InitLockFile))
	if err != nil {
		return fmt.Errorf("history init lock: %w", err)
	}
	defer unlock()
	if ver, err = readV3Version(dir); err != nil {
		return err
	}
	if ver == nil {
		return h.classifyAndOpen(dir)
	}
	if ver.IsV4() {
		return errV4JustBuilt
	}
	if h.config.Format == HistoryFormatV2 {
		return fmt.Errorf("history directory %s holds a v3 index (VERSION): v2 mode refused", dir)
	}
	if ver, err = v3CheckManifest(dir, ver); err != nil {
		return err
	}
	return h.openV3(ver.Salt)
}

// openV3Locked opens an index with VERSION present under a shared hold of the init lock: VERSION
// is read again and MANIFEST checked under it, and all 16 files are opened before it is released
// (a rebuild that takes the lock afterwards finds this process by its open files). A leftover
// init MANIFEST is removed under the exclusive lock instead (taken the same way). done is false
// with a nil error when VERSION disappeared meanwhile: the caller classifies the directory.
func (h *History) openV3Locked(dir string) (done bool, err error) {
	path := filepath.Join(dir, V3InitLockFile)
	if v3TestHook != nil {
		v3TestHook("before-lock")
	}
	unlock, err := lockV3InitNoWait(path, false)
	if err != nil {
		return false, fmt.Errorf("history init lock: %w", err)
	}
	ver, err := readV3Version(dir)
	if err != nil || ver == nil {
		unlock()
		return err != nil, err
	}
	if ver.IsV4() { // built while this process waited for the lock
		unlock()
		return true, h.openV4(dir)
	}
	if m, merr := readV3Manifest(dir); merr != nil || m == nil || m.Kind != V3ManifestInit {
		defer unlock()
		if ver, err = v3CheckManifest(dir, ver); err != nil {
			return true, err
		}
		if v3TestHook != nil {
			v3TestHook("locked")
		}
		return true, h.openV3(ver.Salt)
	}
	unlock()
	if unlock, err = lockV3InitNoWait(path, true); err != nil {
		return false, fmt.Errorf("history init lock: %w", err)
	}
	defer unlock()
	if ver, err = readV3Version(dir); err != nil || ver == nil {
		return err != nil, err
	}
	if ver.IsV4() {
		return true, errV4JustBuilt
	}
	if ver, err = v3CheckManifest(dir, ver); err != nil {
		return true, err
	}
	return true, h.openV3(ver.Salt)
}

// v3CheckManifest checks MANIFEST in a directory with VERSION present (the caller holds the
// init lock, exclusively when MANIFEST may be kind=init). A rebuild keeps VERSION and replaces
// the files by rename, and a migration may have written VERSION but not finished its cleanup:
// with MANIFEST kind=migrate or rebuild the open is refused (a process started meanwhile would
// write into files about to be replaced). kind=init is an init that wrote VERSION and crashed
// before removing MANIFEST: it is removed. An unreadable or invalid MANIFEST refuses. Returns
// the VERSION to open.
func v3CheckManifest(dir string, ver *V3Version) (*V3Version, error) {
	m, err := readV3Manifest(dir)
	if err != nil {
		return nil, fmt.Errorf("history directory %s holds VERSION and an unreadable or invalid MANIFEST, refusing: %w", dir, err)
	}
	if m == nil {
		return ver, nil
	}
	switch m.Kind {
	case V3ManifestMigrate:
		return nil, fmt.Errorf("history directory %s: VERSION present but the migration is not finished (MANIFEST kind=migrate): run history-rebuild -v3-migrate", dir)
	case V3ManifestRebuild:
		return nil, fmt.Errorf("history directory %s: rebuild in progress or interrupted (MANIFEST kind=rebuild): run history-rebuild again", dir)
	case V3ManifestInit:
	default:
		return nil, fmt.Errorf("history directory %s: MANIFEST of unknown kind %q, refusing", dir, m.Kind)
	}
	if m.Salt != ver.Salt {
		return nil, fmt.Errorf("history directory %s: MANIFEST kind=init and VERSION hold different salts, refusing: check both files and remove the wrong one by hand", dir)
	}
	log.Printf("[HISTORY] removing the MANIFEST of a finished v3 init in %s (the init stopped before removing it)", dir)
	if err := os.Remove(filepath.Join(dir, V3ManifestFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("history directory %s: remove leftover MANIFEST: %w", dir, err)
	}
	if err := syncDir(dir); err != nil {
		return nil, fmt.Errorf("history directory %s: sync: %w", dir, err)
	}
	return ver, nil
}

// classifyAndOpen handles a directory without VERSION (caller holds the init lock)
func (h *History) classifyAndOpen(dir string) error {
	m, err := readV3Manifest(dir)
	if err != nil {
		return err
	}
	if m != nil {
		switch m.Kind {
		case V3ManifestMigrate:
			return fmt.Errorf("history directory %s: migration in progress or interrupted: run history-rebuild -v3-migrate", dir)
		case V3ManifestRebuild:
			return fmt.Errorf("history directory %s: rebuild in progress or interrupted: run history-rebuild again", dir)
		}
		if h.config.Format == HistoryFormatV2 {
			return fmt.Errorf("history directory %s: v3 init in progress (MANIFEST): v2 mode refused", dir)
		}
		// an init starts only in an empty directory: v2 files beside its MANIFEST mean that
		// something else happened (a v2 index restored or moved back into the directory)
		if v2, err := v3V2Names(dir); err != nil {
			return err
		} else if len(v2) > 0 {
			return fmt.Errorf("history directory %s holds the MANIFEST of an unfinished v3 init (kind=init) and v2 history files, refusing: %s; "+
				"if the v2 index is the one to keep, remove MANIFEST and the hist3_* files by hand", dir, v3ListNames(v2))
		}
		log.Printf("[HISTORY] finishing an interrupted v3 init in %s", dir)
		if err := v3FinishInit(dir, m); err != nil {
			return err
		}
		return h.openV3(m.Salt)
	}

	scan, err := scanHistoryDir(dir)
	if err != nil {
		return err
	}
	switch {
	case len(scan.v2) > 0:
		if len(scan.v3) > 0 {
			return fmt.Errorf("history directory %s holds v2 and v3 files without VERSION or MANIFEST, refusing: %s",
				dir, v3ListNames(append(scan.v2, scan.v3...)))
		}
		if h.config.Format == HistoryFormatV3 {
			return fmt.Errorf("history directory %s holds a v2 index: run history-rebuild -v3-migrate", dir)
		}
		return h.initDatabase()
	case len(scan.v3) == 0 && len(scan.other) == 0:
		return h.freshDirectory(dir)
	default:
		return fmt.Errorf("history directory %s holds no v2 index and no VERSION, refusing: %s",
			dir, v3ListNames(append(scan.v3, scan.other...)))
	}
}

// freshDirectory handles an empty directory: a new v3 index, the v2 files, or a refusal
func (h *History) freshDirectory(dir string) error {
	cfg := h.config
	if cfg.Format == HistoryFormatV2 {
		return h.initDatabase()
	}
	if !cfg.AllowInit {
		if cfg.GroupDBs == nil {
			if cfg.Format == HistoryFormatAuto && !RequireV3ForFreshInit {
				log.Printf("[HISTORY] WARN: empty history directory %s: creating a v2 index, not v3, because this opener passes no group database check (GroupDBs) and no -history-init (AllowInit); a v2 index needs history-rebuild -v3-migrate later", dir)
				return h.initDatabase()
			}
			return fmt.Errorf("history directory %s is empty and the group databases were not checked: start once with -history-init", dir)
		}
		has, err := cfg.GroupDBs.GroupDBsHaveArticles()
		if err != nil {
			return fmt.Errorf("history directory %s is empty and the group database check failed: %w", dir, err)
		}
		if has {
			return fmt.Errorf("history directory %s empty but group databases exist: mount the history dataset, or run history-rebuild -v3-migrate / start once with -history-init", dir)
		}
	}
	m := V3Manifest{Kind: V3ManifestInit, Created: time.Now().UTC()}
	if _, err := rand.Read(m.Salt[:]); err != nil {
		return fmt.Errorf("history v3 salt: %w", err)
	}
	var id [8]byte
	if _, err := rand.Read(id[:]); err != nil {
		return fmt.Errorf("history v3 run id: %w", err)
	}
	m.RunID = "init-" + hex.EncodeToString(id[:])
	log.Printf("[HISTORY] creating a new v3 index in %s", dir)
	if err := v3WriteFileAtomic(dir, V3ManifestFile, V3FormatManifest(m)); err != nil {
		return err
	}
	if err := v3FinishInit(dir, &m); err != nil {
		return err
	}
	return h.openV3(m.Salt)
}

// v3FinishInit creates the missing files of an init (as .new, then renamed), writes VERSION and
// removes MANIFEST. Files renamed by an earlier, interrupted run are kept.
func v3FinishInit(dir string, m *V3Manifest) error {
	for i := 0; i < V3NumFiles; i++ {
		final := filepath.Join(dir, V3FileName(i))
		staged := filepath.Join(dir, V3NewFileName(i))
		info, err := os.Stat(final)
		switch {
		case err == nil:
			if !info.Mode().IsRegular() {
				return fmt.Errorf("history v3 init: %s is not a regular file", final)
			}
			if err := v3RemoveDBFiles(staged); err != nil {
				return err
			}
			continue
		case !errors.Is(err, os.ErrNotExist):
			return fmt.Errorf("history v3 init: %w", err)
		}
		if err := v3CreateFile(staged); err != nil {
			return fmt.Errorf("history v3 init: create %s: %w", staged, err)
		}
		if err := os.Rename(staged, final); err != nil {
			return fmt.Errorf("history v3 init: %w", err)
		}
	}
	if err := syncDir(dir); err != nil {
		return fmt.Errorf("history v3 init: sync %s: %w", dir, err)
	}
	v := V3Version{Format: V3FormatVersion, Files: V3NumFiles, Salt: m.Salt, Created: time.Now().UTC()}
	if err := v3WriteFileAtomic(dir, V3VersionFile, V3FormatVersionFile(v)); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(dir, V3ManifestFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("history v3 init: %w", err)
	}
	if err := syncDir(dir); err != nil {
		return fmt.Errorf("history v3 init: sync %s: %w", dir, err)
	}
	log.Printf("[HISTORY] v3 index created in %s", dir)
	return nil
}

// v3CreateFile creates an empty v3 file at path (leftovers removed first): page size, WAL,
// schema, closed without a WAL file and fsynced.
func v3CreateFile(path string) error {
	if err := v3RemoveDBFiles(path); err != nil {
		return err
	}
	dsn, err := v3DSN(path, "mode=rwc")
	if err != nil {
		return err
	}
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1) // page_size must be set on the connection that writes page 1
	defer db.Close()
	if _, err := db.Exec(fmt.Sprintf("PRAGMA page_size = %d", V3PageSize)); err != nil {
		return fmt.Errorf("page_size: %w", err)
	}
	var mode string
	if err := db.QueryRow("PRAGMA journal_mode = WAL").Scan(&mode); err != nil {
		return fmt.Errorf("journal_mode WAL: %w", err)
	}
	if !strings.EqualFold(mode, "wal") {
		return fmt.Errorf("journal_mode is %q, want wal", mode)
	}
	for _, stmt := range []string{V3SchemaLoc, V3SchemaRej, V3SchemaRejDay} {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("schema: %w", err)
		}
	}
	if err := db.Close(); err != nil {
		return err
	}
	if _, err := os.Stat(path + "-wal"); err == nil {
		return fmt.Errorf("%s-wal left after close", path)
	}
	return fsyncFile(path)
}

// v3RemoveDBFiles removes a database file and its sidecars; missing files are fine
func v3RemoveDBFiles(path string) error {
	for _, p := range []string{path, path + "-wal", path + "-shm", path + "-journal"} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// fsyncFile flushes a closed file to disk
func fsyncFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	err = f.Sync()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// v3WriteFileAtomic writes dir/name with mode 0600: temp file, fsync, rename, directory fsync
func v3WriteFileAtomic(dir, name, content string) error {
	tmp := filepath.Join(dir, name+".tmp")
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	err = f.Chmod(0600) // an old temp file keeps its mode through O_TRUNC
	if err == nil {
		_, err = f.WriteString(content)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	if err := syncDir(dir); err != nil {
		return fmt.Errorf("write %s: sync %s: %w", name, dir, err)
	}
	return nil
}

// v3HexRun matches a run of hex digits as long as a salt or hash could be
var v3HexRun = regexp.MustCompile(`[0-9A-Fa-f]{16,}`)

// v3Quoted matches a Go-quoted string (%q) in an error message
var v3Quoted = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)

// v3LineKeys are the keys of VERSION and MANIFEST lines (v3_format.go)
var v3LineKeys = []string{"format", "files", "bucket-size", "salt", "created", "kind", "run-id", "sources"}

// v3SafeErr keeps the salt out of an error of the VERSION/MANIFEST parsers, which quote the
// line (and the parse errors may quote the value again). v3SafeLine (v3_format.go) redacts a
// well-formed "salt" key only; this is the net for the rest:
//   - any error that mentions a salt in any case ("SALT ...", "salt\t...") becomes
//     "invalid salt line";
//   - no value of a line is ever quoted: a quoted string keeps only a known key ("format
//     <value redacted>"), anything else becomes "<redacted>" (a corrupted salt under a
//     misspelled key, split into short hex runs, never shows);
//   - remaining long hex runs are cut out.
//
// A file without any salt line keeps its own message ("missing salt" / "manifest missing
// salt"): there is nothing secret in it.
func v3SafeErr(path string, err error) error {
	msg := err.Error()
	switch {
	case strings.HasSuffix(msg, "missing salt"):
		return fmt.Errorf("%s: %w", path, err)
	case strings.Contains(strings.ToLower(msg), "salt"):
		return fmt.Errorf("%s: %w: invalid salt line", path, ErrV3Version)
	}
	detail := strings.TrimPrefix(msg, ErrV3Version.Error()+": ")
	safe := v3Quoted.ReplaceAllStringFunc(detail, v3QuotedKeyOnly)
	safe = v3HexRun.ReplaceAllString(safe, "<hex redacted>")
	if safe == detail {
		return fmt.Errorf("%s: %w", path, err)
	}
	return fmt.Errorf("%s: %w: %s", path, ErrV3Version, safe)
}

// V3SafeErr is v3SafeErr for tools that parse VERSION or MANIFEST themselves
// (cmd/history-rebuild): path is prefixed, the salt never appears in the result.
func V3SafeErr(path string, err error) error { return v3SafeErr(path, err) }

// v3QuotedKeyOnly replaces a quoted VERSION/MANIFEST line or value by its key alone (known
// keys only) or "<redacted>"; the fixed first lines of both files stay as they are.
func v3QuotedKeyOnly(q string) string {
	s, err := strconv.Unquote(q)
	if err != nil {
		return `"<redacted>"`
	}
	s = strings.TrimSpace(s)
	if s == V3VersionLine || s == V4VersionLine || s == "pugleaf-history v3 manifest" {
		return q
	}
	key, rest := s, ""
	if i := strings.IndexFunc(s, unicode.IsSpace); i >= 0 {
		key, rest = s[:i], s[i:]
	}
	switch {
	case !slices.Contains(v3LineKeys, key):
		return `"<redacted>"`
	case rest == "":
		return strconv.Quote(key)
	}
	return strconv.Quote(key + " <value redacted>")
}

// readV3Version reads VERSION (of a v3 or v4 index); nil, nil when it does not exist. Every other error is fatal.
func readV3Version(dir string) (*V3Version, error) {
	path := filepath.Join(dir, V3VersionFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	v, err := ParseVersionFile(string(data))
	if err != nil {
		return nil, v3SafeErr(path, err)
	}
	if info, err := os.Stat(path); err == nil && info.Mode().Perm()&0077 != 0 {
		log.Printf("[HISTORY] WARN: %s is readable by others (mode %o); it holds the secret salt: chmod 600", path, info.Mode().Perm())
	}
	return &v, nil
}

// readV3Manifest reads MANIFEST; nil, nil when it does not exist
func readV3Manifest(dir string) (*V3Manifest, error) {
	path := filepath.Join(dir, V3ManifestFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	m, err := V3ParseManifest(string(data))
	if err != nil {
		return nil, v3SafeErr(path, err)
	}
	return &m, nil
}

// v3DirScan sorts the entries of a history directory without VERSION and MANIFEST
type v3DirScan struct {
	v2    []string // v2 database files
	v3    []string // hist3_* names
	other []string // anything else that is not ignored
}

// scanHistoryDir classifies the entries of dir. Ignored: the lock files (history.init.lock,
// reject-prune.lock), the temp files of VERSION/MANIFEST and the directories
// v2-pre-migration/, lost+found/ (ext4 mountpoint) and .zfs/ (ZFS dataset mountpoint with
// snapdir=visible); v2 sidecars count only beside a v2 file. This is the only place the
// directory is classified (with VERSION present it is not scanned at all).
func scanHistoryDir(dir string) (v3DirScan, error) {
	var s v3DirScan
	entries, err := os.ReadDir(dir)
	if err != nil {
		return s, fmt.Errorf("read history directory: %w", err)
	}
	var sidecars []string
	for _, e := range entries {
		name := e.Name()
		switch {
		case name == V3InitLockFile, name == pruneLockFileName,
			name == V3VersionFile+".tmp", name == V3ManifestFile+".tmp":
		case (name == V3V2ArchiveDir || name == "lost+found" || name == ".zfs") && e.IsDir():
		case isV2FileName(name):
			info, err := os.Stat(filepath.Join(dir, name))
			if err == nil && info.Mode().IsRegular() {
				s.v2 = append(s.v2, name)
			} else {
				s.other = append(s.other, name)
			}
		case isV2SidecarName(name):
			sidecars = append(sidecars, name)
		case strings.HasPrefix(name, "hist3_"):
			s.v3 = append(s.v3, name)
		default:
			s.other = append(s.other, name)
		}
	}
	if len(s.v2) == 0 {
		s.other = append(s.other, sidecars...)
	}
	return s, nil
}

// v3V2Names lists the entries of dir with a v2 file or sidecar name (hashdb_X.sqlite3 and its
// -wal/-shm/-journal), whatever their type
func v3V2Names(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read history directory: %w", err)
	}
	var out []string
	for _, e := range entries {
		if isV2FileName(e.Name()) || isV2SidecarName(e.Name()) {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

func isV2FileName(name string) bool {
	for i := 0; i < historyNumDBs; i++ {
		if name == V2FileName(i) {
			return true
		}
	}
	return false
}

func isV2SidecarName(name string) bool {
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if base, ok := strings.CutSuffix(name, suffix); ok && isV2FileName(base) {
			return true
		}
	}
	return false
}

// v3ListNames lists up to 20 names for an error message
func v3ListNames(names []string) string {
	const limit = 20
	if len(names) > limit {
		return strings.Join(names[:limit], ", ") + fmt.Sprintf(" (and %d more)", len(names)-limit)
	}
	return strings.Join(names, ", ")
}

// openV3 opens the 16 v3 files (all must exist: never recreated with VERSION present) and
// prepares the read statements.
func (h *History) openV3(salt [V3SaltSize]byte) error {
	cfg := h.config
	dir := cfg.HistoryDir
	const timeout = 300 // idle connection timeout in seconds, as the v2 pools
	pools := &SQLite3ShardedDB{
		DBPools:     make([]*SQLite3DB, V3NumFiles),
		shardMode:   cfg.ShardMode,
		numDBs:      V3NumFiles,
		tablesPerDB: 1,
		baseDir:     dir,
		maxOpen:     cfg.MaxConnections,
		timeout:     timeout,
	}
	v := &v3Index{salt: salt}
	fail := func(err error) error {
		closeV3Stmts(v)
		pools.Close()
		return err
	}
	query := v3DSNQuery + "&_cache_size=-" + strconv.Itoa(cfg.pageCacheKiB())
	for i := 0; i < V3NumFiles; i++ {
		path := filepath.Join(dir, V3FileName(i))
		info, err := os.Stat(path)
		if err != nil {
			return fail(fmt.Errorf("history v3 file missing (VERSION present, never recreated): %w", err))
		}
		if !info.Mode().IsRegular() {
			return fail(fmt.Errorf("history v3 file %s is not a regular file", path))
		}
		// SQLite takes a 0-byte file for an empty database and the journal_mode pragma of
		// the DSN would turn it into one: refuse it before opening (a v3 file always has
		// its schema)
		if info.Size() == 0 {
			return fail(fmt.Errorf("history v3 file %s is empty (0 bytes), refusing to open it (VERSION present, never recreated)", path))
		}
		dsn, err := v3DSN(path, query) // mode=rw: never created by this open
		if err != nil {
			return fail(fmt.Errorf("history v3 file %s: %w", path, err))
		}
		db, err := NewSQLite3DB(&SQLite3Opts{
			dbPath:    path,
			dsn:       dsn,
			maxOpen:   cfg.MaxConnections,
			initOpen:  cfg.MaxConnections,
			timeout:   timeout,
			mmapBytes: cfg.mmapBytes(),
		})
		if err != nil {
			return fail(err)
		}
		pools.DBPools[i] = db
		if err := v3CheckSchema(db.DB); err != nil {
			return fail(fmt.Errorf("%s: %w", path, err))
		}
		if v.exists[i], err = db.DB.Prepare(sqlV3Exists); err != nil {
			return fail(fmt.Errorf("%s: prepare: %w", path, err))
		}
		if v.lookup[i], err = db.DB.Prepare(sqlV3Lookup); err != nil {
			return fail(fmt.Errorf("%s: prepare: %w", path, err))
		}
	}
	h.db = pools
	h.v3 = v
	log.Printf("[HISTORY] v3 index opened: %s (%d files, page cache %d KiB per connection, max %d connections per file, mmap %d MiB)",
		dir, V3NumFiles, cfg.pageCacheKiB(), cfg.MaxConnections, cfg.mmapBytes()>>20)
	return nil
}

// v3CheckSchema checks that a file has the v3 tables and creates the reject day index if a
// tool left it out.
func v3CheckSchema(db *sql.DB) error {
	var tables, index int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('loc','rej')`).Scan(&tables); err != nil {
		return fmt.Errorf("read schema: %w", err)
	}
	if tables != 2 {
		return errors.New("not a v3 history file (tables loc and rej missing)")
	}
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='index' AND name='rej_day'`).Scan(&index); err != nil {
		return fmt.Errorf("read schema: %w", err)
	}
	if index == 0 {
		if _, err := db.Exec(V3SchemaRejDay); err != nil {
			return fmt.Errorf("create reject day index: %w", err)
		}
	}
	return nil
}

// closeV3Stmts closes the read statements (Close, before the pools). The fields stay set: a
// reader racing with Close gets an error from the closed statement, never a nil one.
func closeV3Stmts(v *v3Index) {
	if v == nil {
		return
	}
	for i := range v.exists {
		if v.exists[i] != nil {
			_ = v.exists[i].Close()
		}
		if v.lookup[i] != nil {
			_ = v.lookup[i].Close()
		}
	}
}
