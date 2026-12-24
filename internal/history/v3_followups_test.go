package history

// History index v3, wave 2 slice v3-backend-followups (plan history-v3): MANIFEST with VERSION
// present, mode=rw opens, salt redaction, the documented shared-key behaviour (forced through
// the keyFn test hook), RequireV3ForFreshInit and the ignored directory entries.

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// v3TestClosedIndex creates a v3 index, closes it and returns its directory and salt
func v3TestClosedIndex(t *testing.T) (string, [V3SaltSize]byte) {
	t.Helper()
	h, dir := v3TestNew(t)
	h.AddArticleAt("<kept@v3.test>", 1, 1)
	histTestWaitIdle(t, h)
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	return dir, v3TestReadVersion(t, dir).Salt
}

func v3TestWriteManifest(t *testing.T, dir, kind string, salt [V3SaltSize]byte) {
	t.Helper()
	m := V3Manifest{Kind: kind, RunID: "run-1", Salt: salt, Created: time.Now()}
	if err := os.WriteFile(filepath.Join(dir, V3ManifestFile), []byte(V3FormatManifest(m)), 0600); err != nil {
		t.Fatal(err)
	}
}

// TestV3ManifestWithVersion: with VERSION present a MANIFEST of a migration or rebuild refuses
// the open, an init MANIFEST with the same salt is removed, anything unreadable refuses
func TestV3ManifestWithVersion(t *testing.T) {
	manifestExists := func(t *testing.T, dir string) bool {
		t.Helper()
		_, err := os.Lstat(filepath.Join(dir, V3ManifestFile))
		return err == nil
	}
	for _, tc := range []struct {
		kind, want string
	}{
		{V3ManifestMigrate, "migration is not finished (MANIFEST kind=migrate): run history-rebuild -v3-migrate"},
		{V3ManifestRebuild, "rebuild in progress or interrupted"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			dir, salt := v3TestClosedIndex(t)
			v3TestWriteManifest(t, dir, tc.kind, salt)
			v3TestOpenErr(t, v3TestConfig(dir), tc.want)
			cfg := histTestConfig(dir) // Auto, no opt-in: refused all the same
			v3TestOpenErr(t, cfg, tc.want)
			if !manifestExists(t, dir) {
				t.Error("MANIFEST removed by a refused open")
			}
		})
	}
	t.Run("init left after VERSION", func(t *testing.T) {
		dir, salt := v3TestClosedIndex(t)
		v3TestWriteManifest(t, dir, V3ManifestInit, salt)
		cfg := histTestConfig(dir)
		check := &v3TestChecker{has: true}
		cfg.GroupDBs = check
		h := v3TestOpen(t, cfg)
		if !h.IsV3() {
			t.Fatal("not v3")
		}
		if manifestExists(t, dir) {
			t.Error("leftover init MANIFEST not removed")
		}
		if n := check.calls.Load(); n != 0 {
			t.Errorf("group database check called %d times", n)
		}
		if got := v3TestLocs(t, h, "<kept@v3.test>"); !reflect.DeepEqual(got, []Location{{1, 1}}) {
			t.Errorf("locations = %v, want the existing row", got)
		}
	})
	t.Run("init with another salt", func(t *testing.T) {
		dir, salt := v3TestClosedIndex(t)
		salt[0] ^= 0xff
		v3TestWriteManifest(t, dir, V3ManifestInit, salt)
		v3TestOpenErr(t, v3TestConfig(dir), "different salts")
		if !manifestExists(t, dir) {
			t.Error("MANIFEST with another salt was removed")
		}
	})
	t.Run("unreadable (directory)", func(t *testing.T) {
		dir, _ := v3TestClosedIndex(t)
		if err := os.Mkdir(filepath.Join(dir, V3ManifestFile), 0755); err != nil {
			t.Fatal(err)
		}
		v3TestOpenErr(t, v3TestConfig(dir), "unreadable or invalid MANIFEST")
	})
	t.Run("invalid content", func(t *testing.T) {
		dir, _ := v3TestClosedIndex(t)
		if err := os.WriteFile(filepath.Join(dir, V3ManifestFile), []byte("garbage\n"), 0600); err != nil {
			t.Fatal(err)
		}
		v3TestOpenErr(t, v3TestConfig(dir), "unreadable or invalid MANIFEST")
	})
	t.Run("unreadable (permissions)", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads every file")
		}
		dir, salt := v3TestClosedIndex(t)
		v3TestWriteManifest(t, dir, V3ManifestInit, salt)
		path := filepath.Join(dir, V3ManifestFile)
		if err := os.Chmod(path, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(path, 0600) })
		v3TestOpenErr(t, v3TestConfig(dir), "permission denied")
		if !manifestExists(t, dir) {
			t.Error("unreadable MANIFEST was removed")
		}
	})
	t.Run("init MANIFEST under the lock", func(t *testing.T) {
		// the caller already holds the init lock (VERSION appeared while it waited)
		dir, salt := v3TestClosedIndex(t)
		v3TestWriteManifest(t, dir, V3ManifestInit, salt)
		ver := v3TestReadVersion(t, dir)
		got, err := v3CheckManifest(dir, &ver)
		if err != nil || got == nil || got.Salt != salt {
			t.Fatalf("v3CheckManifest = %v, %v", got, err)
		}
		if manifestExists(t, dir) {
			t.Error("MANIFEST not removed")
		}
		if got, err := v3CheckManifest(dir, &ver); err != nil || got != &ver {
			t.Errorf("without MANIFEST: %v, %v; want the given VERSION", got, err)
		}
	})
}

// TestV3OpenModeRW: v3 files are opened through a file: URI with mode=rw (never created), a
// 0-byte file is refused before any pragma touches it, and special characters in the path work
func TestV3OpenModeRW(t *testing.T) {
	t.Run("dsn", func(t *testing.T) {
		dsn, err := v3DSN("/x/a b?c#d%e/hist3_0.sqlite3", v3DSNQuery)
		if err != nil {
			t.Fatal(err)
		}
		const want = "file:///x/a%20b%3Fc%23d%25e/hist3_0.sqlite3?mode=rw&"
		if !strings.HasPrefix(dsn, want) {
			t.Errorf("dsn = %q, want prefix %q", dsn, want)
		}
		if !strings.Contains(dsn, "_synchronous=NORMAL") {
			t.Errorf("dsn = %q, lost the connection settings", dsn)
		}
	})
	t.Run("missing file not created", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), V3FileName(0))
		dsn, err := v3DSN(path, v3DSNQuery)
		if err != nil {
			t.Fatal(err)
		}
		db, err := NewSQLite3DB(&SQLite3Opts{dbPath: path, dsn: dsn, maxOpen: 1, initOpen: 1, timeout: 30})
		if err == nil {
			db.Close()
			t.Fatal("opened a missing file")
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the open created the file: %v", err)
		}
	})
	t.Run("empty file refused", func(t *testing.T) {
		dir, _ := v3TestClosedIndex(t)
		path := filepath.Join(dir, V3FileName(5))
		if err := os.Truncate(path, 0); err != nil {
			t.Fatal(err)
		}
		v3TestOpenErr(t, v3TestConfig(dir), "is empty (0 bytes)")
		if info, err := os.Stat(path); err != nil || info.Size() != 0 {
			t.Errorf("empty file changed: %v, %v", info, err)
		}
		if _, err := os.Stat(path + "-wal"); err == nil {
			t.Error("a WAL file was created for the empty file")
		}
	})
	t.Run("special characters in the directory", func(t *testing.T) {
		histTestEnable(t, true)
		dir := filepath.Join(t.TempDir(), "hist ?#%&=x")
		cfg := v3TestConfig(dir)
		h := v3TestOpen(t, cfg)
		if !h.IsV3() {
			t.Fatal("not v3")
		}
		const id = "<special@v3.test>"
		h.AddArticleAt(id, 7, 70)
		histTestWaitIdle(t, h)
		if err := h.Close(); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < V3NumFiles; i++ {
			if _, err := os.Stat(filepath.Join(dir, V3FileName(i))); err != nil {
				t.Fatalf("file %d not in the directory: %v", i, err)
			}
		}
		// nothing was created beside it under a truncated or unescaped name
		if names := v3TestEntries(t, filepath.Dir(dir)); !reflect.DeepEqual(names, []string{filepath.Base(dir)}) {
			t.Errorf("parent holds %v", names)
		}
		h2 := v3TestOpen(t, histTestConfig(dir))
		if got := v3TestLocs(t, h2, id); !reflect.DeepEqual(got, []Location{{7, 70}}) {
			t.Errorf("locations after reopen = %v", got)
		}
	})
}

// TestV3SafeErr: no salt value ever reaches an error, whatever the case or separator of the
// line; a file without a salt line says so
func TestV3SafeErr(t *testing.T) {
	const salt = "00112233445566778899aabbccddeeff"
	const created = "created 2026-12-03T00:00:00Z\n"
	versionWith := func(saltLine string) string {
		return V3VersionLine + "\nformat 1\nfiles 16\n" + saltLine + created
	}
	manifestWith := func(saltLine string) string {
		return "pugleaf-history v3 manifest\nkind init\nrun-id r1\n" + saltLine + "sources \n" + created
	}
	cases := []struct {
		name, file, text, want, notWant string
	}{
		{"version missing salt", V3VersionFile, versionWith(""), "missing salt", "invalid salt line"},
		{"manifest missing salt", V3ManifestFile, manifestWith(""), "manifest missing salt", "invalid salt line"},
		{"version upper case key", V3VersionFile, versionWith("SALT " + salt + "\n"), "invalid salt line", ""},
		{"version mixed case key", V3VersionFile, versionWith("Salt " + salt + "\n"), "invalid salt line", ""},
		{"version tab separator", V3VersionFile, versionWith("salt\t" + salt + "\n"), "invalid salt line", ""},
		{"version duplicate salt", V3VersionFile, versionWith("salt " + salt + "\nsalt " + salt + "\n"), "invalid salt line", ""},
		{"version short salt", V3VersionFile, versionWith("salt " + salt[:30] + "\n"), "invalid salt line", ""},
		{"version misspelled key", V3VersionFile, versionWith("slat " + salt + "\n"), `line "<redacted>": unknown key`, ""},
		{"version split hex under another key", V3VersionFile, versionWith("slat 0011 2233 4455 6677 8899 aabb ccdd eeff\n"), `"<redacted>"`, "2233"},
		{"version bad format value", V3VersionFile, V3VersionLine + "\nformat 9a8b7c6d\nfiles 16\nsalt " + salt + "\n" + created,
			`line "format <value redacted>"`, "9a8b7c6d"},
		{"version first line", V3VersionFile, "garbage 0011 2233\n", `first line is not "` + V3VersionLine + `"`, "2233"},
		{"manifest upper case key", V3ManifestFile, manifestWith("SALT " + salt + "\n"), "invalid salt line", ""},
		{"manifest misspelled key", V3ManifestFile, manifestWith("sault " + salt + "\nsalt " + salt + "\n"), `line "<redacted>": unknown key`, ""},
		{"manifest split sources", V3ManifestFile,
			"pugleaf-history v3 manifest\nkind init\nrun-id r1\nsalt " + salt + "\nsources 0011 2233\n" + created,
			`line "sources <value redacted>"`, "2233"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, tc.file), []byte(tc.text), 0600); err != nil {
				t.Fatal(err)
			}
			var err error
			if tc.file == V3VersionFile {
				_, err = readV3Version(dir)
			} else {
				_, err = readV3Manifest(dir)
			}
			if err == nil {
				t.Fatal("parsed without an error")
			}
			msg := err.Error()
			if !errors.Is(err, ErrV3Version) {
				t.Errorf("error %v does not wrap ErrV3Version", err)
			}
			if strings.Contains(strings.ToLower(msg), salt[:16]) {
				t.Errorf("error shows the salt: %v", err)
			}
			if !strings.Contains(msg, tc.want) {
				t.Errorf("error = %v, want %q", err, tc.want)
			}
			if tc.notWant != "" && strings.Contains(msg, tc.notWant) {
				t.Errorf("error = %v, must not contain %q", err, tc.notWant)
			}
		})
	}
	// an error without a quoted line or hex keeps its detail
	err := v3SafeErr("/p/VERSION", errors.New("history v3: invalid VERSION file: format 2 (this build reads 1)"))
	if !strings.Contains(err.Error(), "format 2") {
		t.Errorf("v3SafeErr dropped the detail: %v", err)
	}
}

// TestV3DSNWindowsPath: a slash-converted absolute path without a leading '/' (Windows
// "C:/x") gets one, so the drive is not read as the URI authority
func TestV3DSNWindowsPath(t *testing.T) {
	dsn, err := v3DSN("/x/hist3_0.sqlite3", "mode=rw")
	if err != nil || dsn != "file:///x/hist3_0.sqlite3?mode=rw" {
		t.Errorf("v3DSN = %q, %v", dsn, err)
	}
	if !filepath.IsAbs(`C:\x`) {
		return // the drive form only exists on Windows; the rest of the rule is the line above
	}
	dsn, err = v3DSN(`C:\x\hist3_0.sqlite3`, "mode=rw")
	if err != nil || dsn != "file:///C:/x/hist3_0.sqlite3?mode=rw" {
		t.Errorf("v3DSN on Windows = %q, %v", dsn, err)
	}
}

// TestV3SharedKey forces two message-ids onto one key (keyFn hook) and checks the documented
// behaviour (plan history-v3 design 1): one merged location list, the second id taken as known,
// a numbered add of one rewrites the other's number in that group, a remove of one removes the
// group for both, key-level ops act on both, an add replaces a reject for both
func TestV3SharedKey(t *testing.T) {
	h, _ := v3TestNew(t)
	const a, b = "<shared-a@v3.test>", "<shared-b@v3.test>"
	salt := h.v3.salt
	h.v3.keyFn = func(id string) int64 {
		if id == b {
			id = a
		}
		return V3Key(salt[:], id)
	}
	ka, _ := h.KeyOf(a)
	kb, _ := h.KeyOf(b)
	if ka != kb {
		t.Fatal("hook did not force one key")
	}
	both := func(t *testing.T, step string, want []Location) {
		t.Helper()
		for _, id := range []string{a, b} {
			if got := v3TestLocs(t, h, id); !reflect.DeepEqual(got, want) {
				t.Errorf("%s: LookupLocations(%s) = %v, want %v", step, id, got, want)
			}
			ok, err := h.Exists(id)
			if err != nil || ok != (want != nil) {
				t.Errorf("%s: Exists(%s) = %v, %v; want %v", step, id, ok, err, want != nil)
			}
		}
		batch, err := h.LookupLocationsBatch([]string{a, b})
		if err != nil {
			t.Fatalf("%s: LookupLocationsBatch: %v", step, err)
		}
		if want == nil {
			if len(batch) != 0 {
				t.Errorf("%s: batch = %v, want empty", step, batch)
			}
		} else if !reflect.DeepEqual(batch[a], want) || !reflect.DeepEqual(batch[b], want) {
			t.Errorf("%s: batch = %v, want %v for both", step, batch, want)
		}
		if loc, rej := v3TestRawCounts(t, h, a); rej != 0 || loc != min(len(want), 1) {
			t.Errorf("%s: rows loc=%d rej=%d", step, loc, rej)
		}
	}

	h.AddArticleAt(a, 1, 10)
	histTestWaitIdle(t, h)
	both(t, "add a", []Location{{1, 10}}) // b is refused as known

	h.AddArticleAt(b, 2, 20)
	histTestWaitIdle(t, h)
	both(t, "add b in another group", []Location{{1, 10}, {2, 20}})

	h.AddArticleAt(b, 1, 99)
	histTestWaitIdle(t, h)
	both(t, "numbered add of b in a's group", []Location{{1, 99}, {2, 20}})

	h.AddArticleAt(b, 1, 0)
	histTestWaitIdle(t, h)
	both(t, "add without a number", []Location{{1, 99}, {2, 20}})

	h.RemoveArticleAt(b, 1, 10) // a stale number: the group goes whatever it carries
	histTestWaitIdle(t, h)
	both(t, "remove b from group 1", []Location{{2, 20}})

	if err := h.AddLocationByKey(ka, 3, 30); err != nil {
		t.Fatal(err)
	}
	if err := h.RemoveLocationByKey(kb, 2, 0); err != nil {
		t.Fatal(err)
	}
	histTestWaitIdle(t, h)
	both(t, "key-level add and remove", []Location{{3, 30}})

	// three ops queued back to back, applied in op order (they may or may not share a flush
	// here; TestV3SharedKeyOneBatch forces one)
	h.AddArticleAt(a, 5, 1)
	h.AddArticleAt(b, 5, 2)
	h.RemoveArticleAt(a, 3, 30)
	histTestWaitIdle(t, h)
	both(t, "ops in sequence", []Location{{5, 2}})

	h.RemoveArticleAt(a, 5, 0)
	histTestWaitIdle(t, h)
	both(t, "remove the last location", nil)

	h.AddReject(b)
	histTestWaitIdle(t, h)
	for _, id := range []string{a, b} {
		if got := v3TestLocs(t, h, id); got == nil || len(got) != 0 {
			t.Errorf("after reject of b: LookupLocations(%s) = %v, want non-nil empty", id, got)
		}
		if ok, err := h.Exists(id); err != nil || !ok {
			t.Errorf("after reject of b: Exists(%s) = %v, %v", id, ok, err)
		}
	}
	h.AddArticleAt(a, 6, 60)
	histTestWaitIdle(t, h)
	both(t, "add of a replaces b's reject", []Location{{6, 60}})
	h.AddReject(b) // a reject for a key with locations is a no-op
	histTestWaitIdle(t, h)
	both(t, "reject of b with locations", []Location{{6, 60}})
}

// TestV3SharedKeyOneBatch: ops of two message-ids sharing one key inside a single flush
// (BatchSize 3 and a timeout that never fires, so the writer flushes exactly when the third op
// arrives; the Flushes counter proves it) carry one in-memory state in op order: add/add/remove,
// then remove/remove/reject
func TestV3SharedKeyOneBatch(t *testing.T) {
	dir := v3TestDir(t)
	cfg := v3TestConfig(dir)
	cfg.BatchSize = 3
	cfg.BatchTimeout = 600000
	h := v3TestOpen(t, cfg)
	const a, b = "<batch-a@v3.test>", "<batch-b@v3.test>"
	salt := h.v3.salt
	h.v3.keyFn = func(id string) int64 {
		if id == b {
			id = a
		}
		return V3Key(salt[:], id)
	}
	flush := func(t *testing.T, step string, ops func()) {
		t.Helper()
		before := h.GetStats()
		ops()
		histTestWaitIdle(t, h)
		after := h.GetStats()
		if d := after.Flushes - before.Flushes; d != 1 {
			t.Fatalf("%s: %d flushes, want exactly 1", step, d)
		}
		if d := after.TotalCommitted - before.TotalCommitted; d != 3 {
			t.Errorf("%s: TotalCommitted grew by %d, want 3", step, d)
		}
	}
	both := func(t *testing.T, step string, want []Location) {
		t.Helper()
		for _, id := range []string{a, b} {
			if got := v3TestLocs(t, h, id); !reflect.DeepEqual(got, want) {
				t.Errorf("%s: LookupLocations(%s) = %v, want %v", step, id, got, want)
			}
		}
	}

	flush(t, "setup", func() {
		h.AddArticleAt(a, 3, 30)
		h.AddArticleAt(b, 4, 40)
		h.AddArticleAt(a, 4, 0) // no number: b's location stays
	})
	both(t, "setup", []Location{{3, 30}, {4, 40}})

	flush(t, "add, numbered add, remove", func() {
		h.AddArticleAt(a, 5, 1)
		h.AddArticleAt(b, 5, 2) // rewrites a's number from the same batch
		h.RemoveArticleAt(b, 3, 0)
	})
	both(t, "add, numbered add, remove", []Location{{4, 40}, {5, 2}})

	flush(t, "remove, remove, reject", func() {
		h.RemoveArticleAt(a, 4, 0)
		h.RemoveArticleAt(b, 5, 0) // the last location: the loc row goes
		h.AddReject(a)             // no locations left in the batch state: the reject is stored
	})
	for _, id := range []string{a, b} {
		if got := v3TestLocs(t, h, id); got == nil || len(got) != 0 {
			t.Errorf("after the batch: LookupLocations(%s) = %v, want non-nil empty (reject)", id, got)
		}
	}
	if loc, rej := v3TestRawCounts(t, h, b); loc != 0 || rej != 1 {
		t.Errorf("rows loc=%d rej=%d, want 0 1", loc, rej)
	}
}

// TestV3RequireV3ForFreshInit: the switch turns the Auto->v2 fallback for an empty directory
// without a checker into a refusal and changes nothing else
func TestV3RequireV3ForFreshInit(t *testing.T) {
	old := RequireV3ForFreshInit
	t.Cleanup(func() { RequireV3ForFreshInit = old })

	RequireV3ForFreshInit = false
	dir := v3TestDir(t)
	if h := v3TestOpen(t, histTestConfig(dir)); h.IsV3() {
		t.Fatal("switch off: Auto without a checker is v3, want the v2 fallback")
	}

	RequireV3ForFreshInit = true
	dir = v3TestDir(t)
	v3TestOpenErr(t, histTestConfig(dir), "-history-init")
	if names := v3TestEntries(t, dir); !reflect.DeepEqual(names, []string{V3InitLockFile}) {
		t.Errorf("refused open left %v", names)
	}

	cfg := histTestConfig(v3TestDir(t))
	cfg.GroupDBs = &v3TestChecker{}
	if h := v3TestOpen(t, cfg); !h.IsV3() {
		t.Error("switch on, checker false: not v3")
	}
	if h := v3TestOpen(t, v3TestConfig(v3TestDir(t))); !h.IsV3() {
		t.Error("switch on, AllowInit: not v3")
	}
	cfg = histTestConfig(v3TestDir(t))
	cfg.Format = HistoryFormatV2
	if h := v3TestOpen(t, cfg); h.IsV3() {
		t.Error("switch on, Format v2: v3")
	}
	// an existing v2 index opens as before
	if h := v3TestOpen(t, histTestConfig(dir0V2(t))); h.IsV3() {
		t.Error("switch on: an existing v2 index opened as v3")
	}
}

// dir0V2 creates a closed v2 index and returns its directory
func dir0V2(t *testing.T) string {
	t.Helper()
	dir := v3TestDir(t)
	cfg := histTestConfig(dir)
	cfg.Format = HistoryFormatV2
	h := v3TestOpen(t, cfg)
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestV3ScanIgnored: the lock files, .zfs/, lost+found/ and v2-pre-migration/ are ignored in
// every classification (empty, v2, v3 leftovers, unknown files)
func TestV3ScanIgnored(t *testing.T) {
	setup := func(t *testing.T, files ...string) string {
		t.Helper()
		dir := t.TempDir()
		for _, d := range []string{".zfs", "lost+found", V3V2ArchiveDir} {
			if err := os.Mkdir(filepath.Join(dir, d), 0755); err != nil {
				t.Fatal(err)
			}
		}
		for _, f := range append([]string{V3InitLockFile, pruneLockFileName}, files...) {
			if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	scan := func(t *testing.T, dir string) v3DirScan {
		t.Helper()
		s, err := scanHistoryDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if s := scan(t, setup(t)); len(s.v2)+len(s.v3)+len(s.other) != 0 {
		t.Errorf("empty: %+v", s)
	}
	if s := scan(t, setup(t, V2FileName(0), V2FileName(0)+"-wal")); !slices.Equal(s.v2, []string{V2FileName(0)}) || len(s.v3)+len(s.other) != 0 {
		t.Errorf("v2: %+v", s)
	}
	if s := scan(t, setup(t, V3FileName(1))); !slices.Equal(s.v3, []string{V3FileName(1)}) || len(s.v2)+len(s.other) != 0 {
		t.Errorf("v3 leftovers: %+v", s)
	}
	if s := scan(t, setup(t, "notes.txt")); !slices.Equal(s.other, []string{"notes.txt"}) || len(s.v2)+len(s.v3) != 0 {
		t.Errorf("unknown file: %+v", s)
	}
	// .zfs as a regular file is not the snapshot directory
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".zfs"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if s := scan(t, dir); !slices.Equal(s.other, []string{".zfs"}) {
		t.Errorf(".zfs file: %+v", s)
	}

	// through NewHistory: a fresh v3 index beside .zfs/ and the lock files, a v2 index with them
	dir = setup(t)
	cfg := histTestConfig(dir)
	cfg.GroupDBs = &v3TestChecker{}
	if h := v3TestOpen(t, cfg); !h.IsV3() {
		t.Error("fresh directory with ignored entries: not v3")
	}
	dir = dir0V2(t)
	for _, f := range []string{V3InitLockFile, pruneLockFileName} {
		if err := os.WriteFile(filepath.Join(dir, f), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, ".zfs"), 0755); err != nil {
		t.Fatal(err)
	}
	if h := v3TestOpen(t, v3TestConfig(dir)); h.IsV3() {
		t.Error("v2 directory with ignored entries: v3")
	}
}

// TestV3InitManifestBesideV2Refused: a MANIFEST kind=init without VERSION beside v2 files is not
// finished into a v3 index (round-0 review note N3): refused, nothing created or removed
func TestV3InitManifestBesideV2Refused(t *testing.T) {
	dir := dir0V2(t)
	v3TestWriteManifest(t, dir, V3ManifestInit, [V3SaltSize]byte{1, 2, 3})
	before := v3TestEntries(t, dir)
	v3TestOpenErr(t, v3TestConfig(dir), "v2 history files")
	if after := v3TestEntries(t, dir); !reflect.DeepEqual(after, before) {
		t.Fatalf("refused open changed the directory: %v -> %v", before, after)
	}
}
