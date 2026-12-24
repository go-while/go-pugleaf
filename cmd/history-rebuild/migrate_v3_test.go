package main

// Tests of history-rebuild -v3-migrate (plan history-v3, section 8). Every fixture lives below
// t.TempDir(); ./data is never used.

import (
	"bytes"
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/go-while/go-pugleaf/internal/models"
)

// v3Want is the expected v3 answer for one message-id
type v3Want struct {
	locs []history.Location
	rej  bool
	day  int64
}

type v3Fixture struct {
	dataDir string
	hd      string
	tmp     string
	now     time.Time
	g       []int64 // ids of the 12 groups v3mig.g00..g11
	nofile  int64   // group without a group DB file
	gdb     map[int]map[int64]string
	want    map[string]v3Want
}

func (fx *v3Fixture) migDay() int64 { return history.UnixDay(fx.now) }

func (fx *v3Fixture) opts() *v3MigrateOptions {
	return &v3MigrateOptions{
		DataDir:    fx.dataDir,
		HistoryDir: fx.hd,
		TmpDir:     fx.tmp,
		MemBytes:   v3DefaultMemBytes,
		LoadGroups: func() ([]v3Group, error) { return v3LoadGroups(fx.dataDir) },
		now:        func() time.Time { return fx.now },
	}
}

func loc(g, n int64) history.Location { return history.Location{GroupID: g, ArticleNum: n} }

// newV3Fixture: 12 groups with group DBs, one group without a file, v2 history files (unless noV2)
func newV3Fixture(t *testing.T, noV2 bool) *v3Fixture {
	t.Helper()
	if !v3Supported {
		t.Skip("-v3-migrate is not supported on this system")
	}
	if runtime.GOOS != "windows" && os.Geteuid() < 1000 {
		t.Skip("OpenDatabase refuses to run with euid < 1000")
	}
	dir := t.TempDir()
	fx := &v3Fixture{
		dataDir: dir,
		hd:      filepath.Join(dir, "history"),
		tmp:     filepath.Join(t.TempDir(), "scratch"),
		now:     time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC),
		gdb:     map[int]map[int64]string{},
		want:    map[string]v3Want{},
	}
	if err := os.MkdirAll(fx.hd, 0755); err != nil {
		t.Fatal(err)
	}
	add := func(g int, num int64, mid string) {
		if fx.gdb[g] == nil {
			fx.gdb[g] = map[int64]string{}
		}
		fx.gdb[g][num] = mid
	}
	add(0, 5, "<plain@t>")
	add(0, 7, "<num@t>")
	add(1, 4, "<num@t>")
	add(0, 2, "<order@t>")
	add(1, 8, "<order@t>")
	add(2, 1, "<order@t>")
	add(3, 6, "<order@t>")
	add(3, 3, "<rejloc@t>")
	add(0, 999, "") // empty message-id: skipped
	for g := 0; g < 12; g++ {
		add(g, int64(100+g), "<many@t>")
	}
	for i := 0; i < 20; i++ {
		add(7, int64(200+i), fmt.Sprintf("<onlygdb%02d@t>", i))
	}
	add(8, 1, "<onlygdb-x@t>")
	add(9, 2, "<onlygdb-x@t>")
	for i := 0; i < 300; i++ {
		if i%7 == 0 {
			continue
		}
		num := int64(10000 + i)
		if i%3 == 0 {
			num = int64(20000 + i)
		}
		add(i%4, num, fmt.Sprintf("<gen%03d@t>", i))
	}

	database.NO_CACHE_BOOT = true
	cfg := database.DefaultDBConfig()
	cfg.DataDir = dir
	cfg.BackupDir = filepath.Join(dir, "backups")
	db, err := database.OpenDatabase(cfg)
	if err != nil {
		t.Fatalf("OpenDatabase: %v", err)
	}
	for g := 0; g < 12; g++ {
		fx.g = append(fx.g, xrefTestGroup(t, db, fmt.Sprintf("v3mig.g%02d", g), fx.gdb[g]))
	}
	if err := db.InsertNewsgroup(&models.Newsgroup{Name: "v3mig.nofile", Active: true}); err != nil {
		t.Fatal(err)
	}
	ng, err := db.MainDBGetNewsgroup("v3mig.nofile")
	if err != nil {
		t.Fatal(err)
	}
	fx.nofile = ng.ID
	if !shutdownDatabase(db) {
		t.Fatal("database shutdown failed")
	}
	if noV2 {
		fx.wantFromGroupDBs()
		return fx
	}

	G := func(i int) string { return strconv.FormatInt(fx.g[i], 10) }
	str := func(s string) *string { return &s }
	day := fx.migDay()
	v2 := map[string]*string{
		"<plain@t>":     str(G(0)),
		"<num@t>":       str(G(0) + ":7," + G(1) + ":3"),
		"<rej@t>":       str("r20000"),
		"<empty@t>":     str(""),
		"<null@t>":      nil,
		"<twice@t>":     str(G(1) + ":2," + G(0) + ":1," + G(1) + ":9"),
		"<expired@t>":   str(G(2) + ":11"),
		"<rejloc@t>":    str("r20001"),
		"<bad@t>":       str("x,0,r,-4"),
		"<order@t>":     str(G(2) + ":1," + G(0) + ":2"),
		"<spaces@t>":    str(" " + G(4) + ":3 , " + G(5) + " "),
		"<many@t>":      str(G(11) + ":1"),
		"<rejgrp@t>":    str("r20002," + G(6) + ":4"),
		"<nogroupdb@t>": str(strconv.FormatInt(fx.nofile, 10) + ":7"),
		"":              str(G(0) + ":1"), // empty message-id: skipped
	}
	g := fx.g
	fx.want["<plain@t>"] = v3Want{locs: []history.Location{loc(g[0], 5)}}
	fx.want["<num@t>"] = v3Want{locs: []history.Location{loc(g[0], 7), loc(g[1], 4)}}
	fx.want["<rej@t>"] = v3Want{rej: true, day: 20000}
	fx.want["<empty@t>"] = v3Want{rej: true, day: day}
	fx.want["<null@t>"] = v3Want{rej: true, day: day}
	fx.want["<twice@t>"] = v3Want{locs: []history.Location{loc(g[1], 2), loc(g[0], 1)}}
	fx.want["<expired@t>"] = v3Want{locs: []history.Location{loc(g[2], 11)}}
	fx.want["<rejloc@t>"] = v3Want{locs: []history.Location{loc(g[3], 3)}}
	fx.want["<bad@t>"] = v3Want{rej: true, day: day}
	fx.want["<order@t>"] = v3Want{locs: []history.Location{loc(g[2], 1), loc(g[0], 2), loc(g[1], 8), loc(g[3], 6)}}
	fx.want["<spaces@t>"] = v3Want{locs: []history.Location{loc(g[4], 3), loc(g[5], 0)}}
	many := []history.Location{loc(g[11], 111)}
	for i := 0; i < 11; i++ {
		many = append(many, loc(g[i], int64(100+i)))
	}
	fx.want["<many@t>"] = v3Want{locs: many}
	fx.want["<rejgrp@t>"] = v3Want{locs: []history.Location{loc(g[6], 4)}}
	fx.want["<nogroupdb@t>"] = v3Want{locs: []history.Location{loc(fx.nofile, 7)}}
	for i := 0; i < 20; i++ {
		fx.want[fmt.Sprintf("<onlygdb%02d@t>", i)] = v3Want{locs: []history.Location{loc(g[7], int64(200+i))}}
	}
	fx.want["<onlygdb-x@t>"] = v3Want{locs: []history.Location{loc(g[8], 1), loc(g[9], 2)}}
	for i := 0; i < 300; i++ {
		mid := fmt.Sprintf("<gen%03d@t>", i)
		gr := i % 4
		v2num := int64(10000 + i)
		tok := G(gr) + ":" + strconv.FormatInt(v2num, 10)
		if i%5 == 0 {
			v2num, tok = 0, G(gr)
		}
		v2[mid] = str(tok)
		want := v2num
		if i%7 != 0 {
			want = int64(10000 + i)
			if i%3 == 0 {
				want = int64(20000 + i)
			}
		}
		fx.want[mid] = v3Want{locs: []history.Location{loc(g[gr], want)}}
	}
	v3WriteV2(t, fx.hd, v2)
	return fx
}

// wantFromGroupDBs: without v2 every message-id gets its group DB locations sorted by group id
func (fx *v3Fixture) wantFromGroupDBs() {
	by := map[string][]history.Location{}
	for g, arts := range fx.gdb {
		for num, mid := range arts {
			if mid != "" {
				by[mid] = append(by[mid], loc(fx.g[g], num))
			}
		}
	}
	for mid, l := range by {
		sort.Slice(l, func(i, j int) bool { return l[i].GroupID < l[j].GroupID })
		fx.want[mid] = v3Want{locs: l}
	}
}

// v3WriteV2 writes 16 v2 history files (256 tables each) with the given rows (nil = NULL newsgroups)
func v3WriteV2(t *testing.T, hd string, rows map[string]*string) {
	t.Helper()
	for i := 0; i < 16; i++ {
		db, err := sql.Open("sqlite3", "file:"+historyFilePath(hd, i)+"?_busy_timeout=30000")
		if err != nil {
			t.Fatal(err)
		}
		var mode string
		if err := db.QueryRow("PRAGMA journal_mode=WAL").Scan(&mode); err != nil {
			t.Fatal(err)
		}
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		for tb := 0; tb < 256; tb++ {
			if _, err := tx.Exec(fmt.Sprintf("CREATE TABLE _%02x (message_id TEXT NOT NULL PRIMARY KEY, newsgroups TEXT) WITHOUT ROWID", tb)); err != nil {
				t.Fatal(err)
			}
		}
		for mid, ng := range rows {
			sum := md5.Sum([]byte(mid))
			h := hex.EncodeToString(sum[:])
			if h[0:1] != strconv.FormatInt(int64(i), 16) {
				continue
			}
			var v sql.NullString
			if ng != nil {
				v = sql.NullString{String: *ng, Valid: true}
			}
			if _, err := tx.Exec("INSERT INTO _"+h[1:3]+"(message_id, newsgroups) VALUES(?, ?)", mid, v); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func v3ReadSalt(t *testing.T, path string, manifest bool) [history.V3SaltSize]byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if manifest {
		m, err := history.V3ParseManifest(string(data))
		if err != nil {
			t.Fatal(err)
		}
		return m.Salt
	}
	v, err := history.V3ParseVersionFile(string(data))
	if err != nil {
		t.Fatal(err)
	}
	return v.Salt
}

// v3CheckAnswers reads the published v3 files directly and compares every expected message-id,
// the row totals, the key ranges per file and the file settings
func v3CheckAnswers(t *testing.T, fx *v3Fixture) {
	t.Helper()
	salt := v3ReadSalt(t, filepath.Join(fx.hd, history.V3VersionFile), false)
	dbs := make([]*sql.DB, 16)
	for f := range dbs {
		db, err := sql.Open("sqlite3", "file:"+filepath.Join(fx.hd, history.V3FileName(f)))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		dbs[f] = db
		var ps int
		var mode string
		if err := db.QueryRow("PRAGMA page_size").Scan(&ps); err != nil || ps != history.V3PageSize {
			t.Fatalf("file %x page_size %d (%v)", f, ps, err)
		}
		if err := db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
			t.Fatalf("file %x journal_mode %q (%v)", f, mode, err)
		}
		var idx int
		if err := db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='rej_day'").Scan(&idx); err != nil || idx != 1 {
			t.Fatalf("file %x: rej_day index %d (%v)", f, idx, err)
		}
		var wrong int
		if err := db.QueryRow("SELECT (SELECT COUNT(*) FROM loc WHERE ((k >> 60) & 15) != ?1) + (SELECT COUNT(*) FROM rej WHERE ((k >> 60) & 15) != ?1)", f).Scan(&wrong); err != nil || wrong != 0 {
			t.Fatalf("file %x: %d rows of other files (%v)", f, wrong, err)
		}
	}
	wantLoc, wantRej := 0, 0
	for mid, w := range fx.want {
		k := history.V3Key(salt[:], mid)
		db := dbs[history.V3File(k)]
		var v []byte
		err := db.QueryRow("SELECT v FROM loc WHERE k = ?", k).Scan(&v)
		var day int64
		rerr := db.QueryRow("SELECT day FROM rej WHERE k = ?", k).Scan(&day)
		if w.rej {
			wantRej++
			if !errors.Is(err, sql.ErrNoRows) || rerr != nil || day != w.day {
				t.Errorf("%s: want reject day %d, got loc err %v, rej day %d err %v", mid, w.day, err, day, rerr)
			}
			continue
		}
		wantLoc++
		if err != nil || !errors.Is(rerr, sql.ErrNoRows) {
			t.Errorf("%s: loc err %v, rej err %v", mid, err, rerr)
			continue
		}
		got, err := history.V3DecodeLocs(v)
		if err != nil {
			t.Errorf("%s: decode: %v", mid, err)
			continue
		}
		if !reflect.DeepEqual(got, w.locs) {
			t.Errorf("%s: locations %v, want %v", mid, got, w.locs)
		}
	}
	var nLoc, nRej int
	for _, db := range dbs {
		var a, b int
		if err := db.QueryRow("SELECT (SELECT COUNT(*) FROM loc), (SELECT COUNT(*) FROM rej)").Scan(&a, &b); err != nil {
			t.Fatal(err)
		}
		nLoc += a
		nRej += b
	}
	if nLoc != wantLoc || nRej != wantRej {
		t.Errorf("rows: loc %d rej %d, want %d and %d", nLoc, nRej, wantLoc, wantRej)
	}
}

// v3CheckLayout: VERSION 0600, no MANIFEST/markers/.new, v2 files archived, placeholders that an
// old binary cannot open, work directory removed
func v3CheckLayout(t *testing.T, fx *v3Fixture, withV2 bool) {
	t.Helper()
	fi, err := os.Stat(filepath.Join(fx.hd, history.V3VersionFile))
	if err != nil || fi.Mode().Perm() != 0600 {
		t.Fatalf("VERSION: %v mode %v", err, fi)
	}
	gone := []string{history.V3ManifestFile, history.V3SourcesFile, rebuildProgressFileName}
	for f := 0; f < 16; f++ {
		gone = append(gone, history.V3DoneFileName(f), history.V3NewFileName(f))
		if k, _ := v3PathKind(filepath.Join(fx.hd, history.V3FileName(f))); k != 1 {
			t.Errorf("%s missing", history.V3FileName(f))
		}
		if k, _ := v3PathKind(filepath.Join(fx.hd, history.V2FileName(f))); k != 2 {
			t.Errorf("placeholder %s missing", history.V2FileName(f))
		}
		k, _ := v3PathKind(filepath.Join(fx.hd, history.V3V2ArchiveDir, history.V2FileName(f)))
		if withV2 != (k == 1) {
			t.Errorf("%s/%s: kind %d", history.V3V2ArchiveDir, history.V2FileName(f), k)
		}
	}
	for _, name := range gone {
		if _, err := os.Lstat(filepath.Join(fx.hd, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s left behind (%v)", name, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(fx.tmp, v3WorkDirName)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("work directory left behind (%v)", err)
	}
	// an old binary opening a v2 file fails
	db, err := sql.Open("sqlite3", historyFilePath(fx.hd, 3))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE IF NOT EXISTS _00 (message_id TEXT PRIMARY KEY, newsgroups TEXT)"); err == nil {
		t.Error("opening a placeholder as a v2 file worked")
	}
}

func v3Run(t *testing.T, o *v3MigrateOptions) *v3MigrateStats {
	t.Helper()
	st, err := runV3Migrate(context.Background(), o)
	if err != nil {
		t.Fatalf("runV3Migrate: %v", err)
	}
	return st
}

func TestV3KeyHashMatchesFormat(t *testing.T) {
	salt := []byte("0123456789abcdef")
	hx := newV3Hasher(salt)
	for _, id := range []string{"<a@b>", "", "<x.y.z@example.invalid>", strings.Repeat("q", 500)} {
		k, h2 := hx.key([]byte(id))
		if int64(k) != history.V3Key(salt, id) {
			t.Errorf("%q: key %016x, V3Key %016x", id, k, uint64(history.V3Key(salt, id)))
		}
		sum := md5.Sum(append(append([]byte(nil), salt...), id...))
		if h2 != uint64(sum[8])<<56|uint64(sum[9])<<48|uint64(sum[10])<<40|uint64(sum[11])<<32|
			uint64(sum[12])<<24|uint64(sum[13])<<16|uint64(sum[14])<<8|uint64(sum[15]) {
			t.Errorf("%q: second hash %016x", id, h2)
		}
	}
}

type v3RecList []v3Rec

func (l *v3RecList) add(r v3Rec) error { *l = append(*l, r); return nil }

func TestV3V2RowParsing(t *testing.T) {
	st := &v3MigrateStats{}
	var out v3RecList
	salt := []byte("0123456789abcdef")
	p := &v3Pass1{st: st, out: &out, hx: newV3Hasher(salt), migDay: 20425}
	if err := p.v2Row([]byte("<a@t>"), []byte("5:10, 7 ,5:12,r19000,x,9:abc")); err != nil {
		t.Fatal(err)
	}
	k, h2 := newV3Hasher(salt).key([]byte("<a@t>"))
	want := v3RecList{
		{k: k, h2: h2, num: 10, gid: 5, order: 0},
		{k: k, h2: h2, num: 0, gid: 7, order: 1},
		{k: k, h2: h2, num: 19000, order: v3OrderReject},
		{k: k, h2: h2, num: 0, gid: 9, order: 2},
	}
	if !reflect.DeepEqual(out, want) {
		t.Fatalf("records %+v, want %+v", out, want)
	}
	if st.V2DupTokens != 1 || st.V2BadTokens != 1 || st.V2Tokens != 3 || st.V2Rejects != 1 {
		t.Fatalf("stats %+v", st)
	}
	out = nil
	if err := p.v2Row([]byte("<b@t>"), nil); err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0].gid != 0 || out[0].num != 20425 || st.V2EmptyRows != 1 {
		t.Fatalf("empty row: %+v %+v", out, st)
	}
	out = nil
	if err := p.v2Row(nil, []byte("5:1")); err != nil {
		t.Fatal(err)
	}
	if len(out) != 0 || st.V2EmptyIDs != 1 {
		t.Fatalf("empty message-id: %+v %+v", out, st)
	}
}

// v3MemSink records merged rows and checks the key order
type v3MemSink struct {
	t    *testing.T
	rows []string
	last uint64
	n    int
}

func (s *v3MemSink) check(k uint64) {
	if s.n > 0 && k <= s.last {
		s.t.Fatalf("key %016x after %016x", k, s.last)
	}
	s.last = k
	s.n++
}

func (s *v3MemSink) putLoc(k uint64, v []byte) error {
	s.check(k)
	locs, err := history.V3DecodeLocs(v)
	if err != nil {
		return err
	}
	s.rows = append(s.rows, fmt.Sprintf("%016x loc %v", k, locs))
	return nil
}

func (s *v3MemSink) putRej(k uint64, day int64) error {
	s.check(k)
	s.rows = append(s.rows, fmt.Sprintf("%016x rej %d", k, day))
	return nil
}

// TestV3MergerSubSplitAndStream: a bucket over a tiny -mem is split by further key bits, a single
// key over -mem is streamed; both give the rows of the in-RAM sort
func TestV3MergerSubSplitAndStream(t *testing.T) {
	base := uint64(0x5ab) << 52
	big := base | 7<<48 | 0x42
	keys := map[uint64][]v3Rec{}
	add := func(k uint64, r v3Rec) {
		r.k = k
		if r.h2 == 0 {
			r.h2 = 0xaaaa
		}
		keys[k] = append(keys[k], r)
	}
	for _, k := range []uint64{base | 1, base | 2, base | 1<<32, base | 3<<48 | 5, base | 3<<48 | 6} {
		add(k, v3Rec{gid: 1, num: 1, order: 0})
		add(k, v3Rec{gid: 2, num: 5, order: v3OrderGroupDB})
	}
	add(base|1, v3Rec{num: 3, order: v3OrderReject}) // dropped: the key has locations
	add(base|0xf<<48|9, v3Rec{num: 70, order: v3OrderReject})
	add(base|0xf<<48|9, v3Rec{num: 77, order: v3OrderReject}) // reject only: newest day
	add(big, v3Rec{gid: 9, num: 0, order: 0})
	add(big, v3Rec{gid: 3, num: 7, order: 1})
	add(big, v3Rec{gid: 3, num: 70, order: v3OrderGroupDB})
	add(big, v3Rec{gid: 5, num: 50, order: v3OrderGroupDB})
	add(big, v3Rec{gid: 5, num: 60, order: v3OrderGroupDB, h2: 0xbbbb}) // another message-id with this key
	for g := uint32(10); g < 50; g++ {
		add(big, v3Rec{gid: g, num: int64(g) * 2, order: v3OrderGroupDB})
	}
	// interleave the keys, keep the order within each key (as pass 1 writes)
	rng := rand.New(rand.NewSource(1))
	var order []uint64
	for k := range keys {
		order = append(order, k)
	}
	sort.Slice(order, func(i, j int) bool { return order[i] < order[j] })
	path := filepath.Join(t.TempDir(), "bucket.spill")
	var data []byte
	for len(order) > 0 {
		i := rng.Intn(len(order))
		k := order[i]
		var b [v3RecSize]byte
		keys[k][0].put(b[:])
		data = append(data, b[:]...)
		if keys[k] = keys[k][1:]; len(keys[k]) == 0 {
			order = append(order[:i], order[i+1:]...)
		}
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	run := func(memRecs int64) ([]string, *v3MigrateStats) {
		st := &v3MigrateStats{}
		sink := &v3MemSink{t: t}
		mg := &v3Merger{ctx: context.Background(), workDir: t.TempDir(), memRecs: memRecs, sink: sink, st: st}
		if err := mg.processSpill(path, 12); err != nil {
			t.Fatal(err)
		}
		return sink.rows, st
	}
	ref, refSt := run(1 << 20)
	got, st := run(4)
	if !reflect.DeepEqual(got, ref) {
		t.Fatalf("split/stream rows\n%v\nwant\n%v", strings.Join(got, "\n"), strings.Join(ref, "\n"))
	}
	if refSt.SubSplits != 0 || refSt.StreamedKeys != 0 {
		t.Fatalf("in-RAM run split: %+v", refSt)
	}
	if st.SubSplits == 0 || st.StreamedKeys != 1 {
		t.Fatalf("tiny -mem: sub-splits %d, streamed keys %d", st.SubSplits, st.StreamedKeys)
	}
	for _, s := range []*v3MigrateStats{refSt, st} {
		if s.SharedKeys != 1 || s.NumConflicts != 1 || s.RejectsDropped != 1 || s.LocRows != 6 || s.RejRows != 1 || s.NumsChanged != 1 {
			t.Fatalf("stats %+v", s)
		}
	}
	wantBig := []history.Location{loc(9, 0), loc(3, 70), loc(5, 60)}
	for g := int64(10); g < 50; g++ {
		wantBig = append(wantBig, loc(g, g*2))
	}
	if w := fmt.Sprintf("%016x loc %v", big, wantBig); !strings.Contains(strings.Join(got, "\n"), w) {
		t.Fatalf("big key: want %s in\n%s", w, strings.Join(got, "\n"))
	}
	if w := fmt.Sprintf("%016x rej 77", base|0xf<<48|9); !strings.Contains(strings.Join(got, "\n"), w) {
		t.Fatalf("reject-only key: want %s", w)
	}
}

func TestV3MigrateFixture(t *testing.T) {
	for _, tc := range []struct {
		name     string
		twoLevel bool
		mem      int64
		noV2     bool
	}{
		{name: "default"},
		{name: "two-level", twoLevel: true},
		{name: "tiny-mem", mem: 2 * v3RecSize},
		{name: "group-dbs-only", noV2: true, twoLevel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newV3Fixture(t, tc.noV2)
			o := fx.opts()
			o.forceTwoLevel = tc.twoLevel
			o.FromGroupDBs = tc.noV2
			if tc.mem > 0 {
				o.MemBytes = tc.mem
			}
			// an interrupted v2 rebuild's progress must not make the first v3 top-up skip groups
			if err := writeRebuildProgress(fx.hd, "v3mig.g05"); err != nil {
				t.Fatal(err)
			}
			st := v3Run(t, o)
			v3CheckAnswers(t, fx)
			v3CheckLayout(t, fx, !tc.noV2)
			wantLevels := 1
			if tc.twoLevel {
				wantLevels = 2
			}
			if !st.Done || st.Levels != wantLevels || st.FilesReused != 0 || st.GroupsMissing != 1 || st.GroupsScanned != 12 || st.GroupEmptyIDs != 1 {
				t.Fatalf("stats %+v", st)
			}
			if !tc.noV2 && (st.V2EmptyIDs != 1 || st.V2EmptyRows != 3 || st.V2DupTokens != 1 || st.V2BadTokens != 4 || st.RejectsDropped != 2) {
				t.Fatalf("v2 stats %+v", st)
			}
			if tc.mem > 0 && st.StreamedKeys == 0 {
				t.Fatalf("tiny -mem streamed no key: %+v", st)
			}
			if st.TotalLocRows+st.TotalRejRows != int64(len(fx.want)) {
				t.Fatalf("totals %d+%d, want %d", st.TotalLocRows, st.TotalRejRows, len(fx.want))
			}
			// a second run only reports done
			st = v3Run(t, fx.opts())
			if !st.AlreadyV3 {
				t.Fatalf("second run: %+v", st)
			}
		})
	}
}

// TestV3MigrateRerunAfterPass2Crash: done files and the spill are reused, the salt stays, the
// partial file is rebuilt
func TestV3MigrateRerunAfterPass2Crash(t *testing.T) {
	fx := newV3Fixture(t, false)
	o := fx.opts()
	o.crashAt, o.crashFile = "pass2", 3
	if _, err := runV3Migrate(context.Background(), o); !errors.Is(err, errV3SimulatedCrash) {
		t.Fatalf("crash run: %v", err)
	}
	salt := v3ReadSalt(t, filepath.Join(fx.hd, history.V3ManifestFile), true)
	for f := 0; f < 4; f++ {
		_, err := os.Stat(filepath.Join(fx.hd, history.V3DoneFileName(f)))
		if (f < 3) != (err == nil) {
			t.Fatalf("done marker %d: %v", f, err)
		}
	}
	if _, err := os.Stat(filepath.Join(fx.hd, history.V3NewFileName(3))); err != nil {
		t.Fatalf("partial file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(fx.hd, history.V3VersionFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("VERSION after a crash: %v", err)
	}
	before, err := os.Stat(filepath.Join(fx.hd, history.V3NewFileName(1)))
	if err != nil {
		t.Fatal(err)
	}
	st := v3Run(t, fx.opts())
	if st.FilesReused != 3 || !st.SpillReused || st.V2Rows == 0 {
		t.Fatalf("re-run stats %+v", st)
	}
	if got := v3ReadSalt(t, filepath.Join(fx.hd, history.V3VersionFile), false); got != salt {
		t.Fatal("salt changed")
	}
	after, err := os.Stat(filepath.Join(fx.hd, history.V3FileName(1)))
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("finished file was rebuilt (%v)", err)
	}
	v3CheckAnswers(t, fx)
	v3CheckLayout(t, fx, true)
}

// TestV3MigrateFingerprintChange: a group DB written after the crash discards the finished work
func TestV3MigrateFingerprintChange(t *testing.T) {
	fx := newV3Fixture(t, false)
	o := fx.opts()
	o.crashAt, o.crashFile = "pass2", 3
	if _, err := runV3Migrate(context.Background(), o); !errors.Is(err, errV3SimulatedCrash) {
		t.Fatalf("crash run: %v", err)
	}
	salt := v3ReadSalt(t, filepath.Join(fx.hd, history.V3ManifestFile), true)
	db, err := sql.Open("sqlite3", groupDBFilePath(fx.dataDir, "v3mig.g00"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO articles (article_num, message_id) VALUES (5000, '<late@t>')"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	fx.want["<late@t>"] = v3Want{locs: []history.Location{loc(fx.g[0], 5000)}}
	st := v3Run(t, fx.opts())
	if st.FilesReused != 0 || st.SpillReused {
		t.Fatalf("re-run reused stale work: %+v", st)
	}
	if got := v3ReadSalt(t, filepath.Join(fx.hd, history.V3VersionFile), false); got != salt {
		t.Fatal("salt changed")
	}
	v3CheckAnswers(t, fx)
	v3CheckLayout(t, fx, true)
}

func TestV3MigrateRerunAfterPass3Crash(t *testing.T) {
	for _, at := range []string{"pass3-moved", "pass3-renamed", "pass3-version"} {
		t.Run(at, func(t *testing.T) {
			fx := newV3Fixture(t, false)
			o := fx.opts()
			o.forceTwoLevel = true
			o.crashAt = at
			if _, err := runV3Migrate(context.Background(), o); !errors.Is(err, errV3SimulatedCrash) {
				t.Fatalf("crash run: %v", err)
			}
			salt := v3ReadSalt(t, filepath.Join(fx.hd, history.V3ManifestFile), true)
			for f := 0; f < 16; f++ {
				if k, _ := v3PathKind(filepath.Join(fx.hd, history.V3V2ArchiveDir, history.V2FileName(f))); k != 1 {
					t.Fatalf("v2 file %d not moved before publishing", f)
				}
			}
			_, verr := os.Stat(filepath.Join(fx.hd, history.V3VersionFile))
			if (at == "pass3-version") != (verr == nil) {
				t.Fatalf("VERSION: %v", verr)
			}
			st := v3Run(t, fx.opts())
			if at == "pass3-version" {
				if !st.AlreadyV3 {
					t.Fatalf("stats %+v", st)
				}
			} else if st.FilesReused != 16 {
				t.Fatalf("re-run did not reuse the finished files: %+v", st)
			}
			if got := v3ReadSalt(t, filepath.Join(fx.hd, history.V3VersionFile), false); got != salt {
				t.Fatal("salt changed")
			}
			v3CheckAnswers(t, fx)
			v3CheckLayout(t, fx, true)
		})
	}
}

// TestV3MigrateCompletesFence: with VERSION present a re-run moves a v2 file left in the old
// place, recreates its placeholder and removes leftovers
func TestV3MigrateCompletesFence(t *testing.T) {
	fx := newV3Fixture(t, false)
	o := fx.opts()
	o.forceTwoLevel = true
	v3Run(t, o)
	old := historyFilePath(fx.hd, 5)
	if err := os.Remove(old); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(fx.hd, history.V3V2ArchiveDir, history.V2FileName(5)), old); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{history.V3NewFileName(2), history.V3DoneFileName(4)} {
		if err := os.WriteFile(filepath.Join(fx.hd, name), []byte("stale"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// a MANIFEST of another job (kind=rebuild) next to VERSION: refused, nothing touched
	writeManifest := func(kind string) {
		man := history.V3Manifest{Kind: kind, RunID: "stale", Created: fx.now}
		if err := os.WriteFile(filepath.Join(fx.hd, history.V3ManifestFile), []byte(history.V3FormatManifest(man)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeManifest(history.V3ManifestRebuild)
	if _, err := runV3Migrate(context.Background(), fx.opts()); err == nil || !strings.Contains(err.Error(), "kind=rebuild") {
		t.Fatalf("MANIFEST kind=rebuild next to VERSION: %v", err)
	}
	for _, p := range []string{old, filepath.Join(fx.hd, history.V3NewFileName(2)), filepath.Join(fx.hd, history.V3ManifestFile)} {
		if k, _ := v3PathKind(p); k != 1 {
			t.Fatalf("%s touched by a refused run", p)
		}
	}
	writeManifest(history.V3ManifestMigrate) // a stale migration MANIFEST is cleaned up
	st := v3Run(t, fx.opts())
	if !st.AlreadyV3 {
		t.Fatalf("stats %+v", st)
	}
	v3CheckAnswers(t, fx)
	v3CheckLayout(t, fx, true)
}

func TestV3MigrateRefusals(t *testing.T) {
	fx := newV3Fixture(t, false)
	refuse := func(name string, o *v3MigrateOptions, want string) {
		t.Helper()
		_, err := runV3Migrate(context.Background(), o)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: err %v, want %q", name, err, want)
		}
		if _, err := os.Lstat(filepath.Join(fx.hd, history.V3VersionFile)); err == nil && name != "bad VERSION" {
			t.Fatalf("%s: VERSION written", name)
		}
	}
	noManifest := func(name string) {
		t.Helper()
		if _, err := os.Lstat(filepath.Join(fx.hd, history.V3ManifestFile)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s: MANIFEST written (%v)", name, err)
		}
	}

	o := fx.opts()
	o.TmpDir = ""
	refuse("no -tmp", o, "-tmp")
	noManifest("no -tmp")

	o = fx.opts()
	o.TmpDir = filepath.Join(fx.hd, "scratch")
	refuse("-tmp in history", o, "inside the history directory")
	noManifest("-tmp in history")
	if _, err := os.Lstat(o.TmpDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("-tmp created inside the history directory (%v)", err)
	}

	stray := filepath.Join(fx.hd, history.V3FileName(1))
	if err := os.WriteFile(stray, nil, 0600); err != nil {
		t.Fatal(err)
	}
	refuse("v3 file without MANIFEST", fx.opts(), "without MANIFEST")
	noManifest("v3 file without MANIFEST")
	if err := os.Remove(stray); err != nil {
		t.Fatal(err)
	}

	v2 := historyFilePath(fx.hd, 7)
	if err := os.Rename(v2, v2+".away"); err != nil {
		t.Fatal(err)
	}
	refuse("partial v2", fx.opts(), "15 of 16")
	noManifest("partial v2")
	if err := os.Rename(v2+".away", v2); err != nil {
		t.Fatal(err)
	}

	man := history.V3Manifest{Kind: history.V3ManifestInit, RunID: "x", Created: fx.now}
	if err := os.WriteFile(filepath.Join(fx.hd, history.V3ManifestFile), []byte(history.V3FormatManifest(man)), 0600); err != nil {
		t.Fatal(err)
	}
	refuse("MANIFEST kind=init", fx.opts(), "kind=init")
	if err := os.Remove(filepath.Join(fx.hd, history.V3ManifestFile)); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(fx.hd, history.V3VersionFile), []byte("garbage\n"), 0600); err != nil {
		t.Fatal(err)
	}
	refuse("bad VERSION", fx.opts(), "VERSION")
	if err := os.Remove(filepath.Join(fx.hd, history.V3VersionFile)); err != nil {
		t.Fatal(err)
	}

	// still migrates after all refusals; then a missing v3 file with VERSION is refused
	v3Run(t, fx.opts())
	v3CheckAnswers(t, fx)
	if err := os.Remove(filepath.Join(fx.hd, history.V3FileName(4))); err != nil {
		t.Fatal(err)
	}
	_, err := runV3Migrate(context.Background(), fx.opts())
	if err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("missing v3 file with VERSION: %v", err)
	}
}

// TestV3MigrateRefusesOtherHolder: a process holding a v2 file stops the migration before it
// writes anything
func TestV3MigrateRefusesOtherHolder(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs /proc")
	}
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("no sleep binary")
	}
	fx := newV3Fixture(t, false)
	f, err := os.Open(historyFilePath(fx.hd, 3))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(sleep, "300")
	cmd.ExtraFiles = []*os.File{f}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	_, err = runV3Migrate(context.Background(), fx.opts())
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("pid %d", cmd.Process.Pid)) {
		t.Fatalf("err %v, want a refusal naming pid %d", err, cmd.Process.Pid)
	}
	if _, err := os.Lstat(filepath.Join(fx.hd, history.V3ManifestFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("MANIFEST written: %v", err)
	}
}

func TestV3ParseBytes(t *testing.T) {
	for in, want := range map[string]int64{"1024": 1024, "512M": 512 << 20, "1G": 1 << 30, "1GiB": 1 << 30, "2k": 2048, "3MB": 3 << 20} {
		if got, err := v3ParseBytes(in); err != nil || got != want {
			t.Errorf("%q: %d %v, want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "G", "-1", "1X", "1.5G"} {
		if _, err := v3ParseBytes(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

// v3InsertArticle adds an article to the group DB of fixture group g (as a writer the migration
// did not see)
func v3InsertArticle(t *testing.T, fx *v3Fixture, g int, num int64, mid string) {
	t.Helper()
	db, err := sql.Open("sqlite3", groupDBFilePath(fx.dataDir, fmt.Sprintf("v3mig.g%02d", g)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO articles (article_num, message_id) VALUES (?, ?)", num, mid); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestV3MigrateRefusesEmptyHistoryBesideGroupDBs: no v2 files but group DBs with articles looks
// like an unmounted history dataset: refused without -v3-migrate-from-groupdbs
func TestV3MigrateRefusesEmptyHistoryBesideGroupDBs(t *testing.T) {
	fx := newV3Fixture(t, true)
	_, err := runV3Migrate(context.Background(), fx.opts())
	if err == nil || !strings.Contains(err.Error(), "-v3-migrate-from-groupdbs") {
		t.Fatalf("err %v, want a refusal naming -v3-migrate-from-groupdbs", err)
	}
	entries, err := os.ReadDir(fx.hd)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != history.V3InitLockFile {
			t.Errorf("refused run left %s", e.Name())
		}
	}
}

// TestV3MigrateRerunAfterPass1Crash: an interrupted pass 1 leaves no spill.done; the re-run
// spills again with the same salt
func TestV3MigrateRerunAfterPass1Crash(t *testing.T) {
	fx := newV3Fixture(t, false)
	o := fx.opts()
	o.forceTwoLevel = true
	o.crashAt = "pass1"
	if _, err := runV3Migrate(context.Background(), o); !errors.Is(err, errV3SimulatedCrash) {
		t.Fatalf("crash run: %v", err)
	}
	salt := v3ReadSalt(t, filepath.Join(fx.hd, history.V3ManifestFile), true)
	if _, err := os.Lstat(filepath.Join(fx.tmp, v3WorkDirName, v3SpillDoneFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("spill.done after a crash in pass 1 (%v)", err)
	}
	st := v3Run(t, fx.opts())
	if st.SpillReused || st.FilesReused != 0 || st.Levels != 1 {
		t.Fatalf("re-run stats %+v", st)
	}
	if got := v3ReadSalt(t, filepath.Join(fx.hd, history.V3VersionFile), false); got != salt {
		t.Fatal("salt changed")
	}
	v3CheckAnswers(t, fx)
	v3CheckLayout(t, fx, true)
}

// TestV3GroupFingerprintRowBelowMax: a row added below max(article_num) keeps size and max
// but changes the fingerprint (mtime)
func TestV3GroupFingerprintRowBelowMax(t *testing.T) {
	fx := newV3Fixture(t, true)
	path := groupDBFilePath(fx.dataDir, "v3mig.g00")
	before, err := v3GroupFingerprint(path)
	if err != nil {
		t.Fatal(err)
	}
	v3InsertArticle(t, fx, 0, 5000, "<below@t>")
	after, err := v3GroupFingerprint(path)
	if err != nil {
		t.Fatal(err)
	}
	if after.max != before.max || before.max <= 5000 {
		t.Fatalf("fixture: max %d -> %d, want an insert below max", before.max, after.max)
	}
	if after == before {
		t.Fatalf("fingerprint unchanged after an insert: %+v", after)
	}
}

// TestV3MigrateRefusesSourceChangeBeforePass3: a group DB written after pass 1 stops the
// publish; the re-run includes the new row
func TestV3MigrateRefusesSourceChangeBeforePass3(t *testing.T) {
	fx := newV3Fixture(t, false)
	o := fx.opts()
	o.forceTwoLevel = true
	o.beforePass3 = func() { v3InsertArticle(t, fx, 0, 5000, "<late@t>") }
	_, err := runV3Migrate(context.Background(), o)
	if err == nil || !strings.Contains(err.Error(), "changed during the migration") {
		t.Fatalf("err %v, want a refusal", err)
	}
	if _, err := os.Lstat(filepath.Join(fx.hd, history.V3VersionFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("VERSION written (%v)", err)
	}
	if k, _ := v3PathKind(historyFilePath(fx.hd, 0)); k != 1 {
		t.Fatal("v2 files moved by a refused publish")
	}
	fx.want["<late@t>"] = v3Want{locs: []history.Location{loc(fx.g[0], 5000)}}
	st := v3Run(t, fx.opts())
	if st.FilesReused != 0 {
		t.Fatalf("re-run reused stale work: %+v", st)
	}
	v3CheckAnswers(t, fx)
	v3CheckLayout(t, fx, true)
}

// TestV3MergerSharedKeyLogged: two message-ids with one key (different second hashes): their
// locations are merged, the shared key and the number conflict are counted and logged
func TestV3MergerSharedKeyLogged(t *testing.T) {
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)
	k := uint64(0x123)<<52 | 77
	recs := []v3Rec{
		{k: k, h2: 1, gid: 5, num: 10, order: 0},
		{k: k, h2: 2, gid: 7, num: 1, order: 0},
		{k: k, h2: 2, gid: 5, num: 99, order: 1},
		{k: k, h2: 1, gid: 5, num: 10, order: v3OrderGroupDB},
		{k: k, h2: 1, gid: 6, num: 3, order: v3OrderGroupDB},
		{k: k, h2: 2, gid: 5, num: 12, order: v3OrderGroupDB},
	}
	var data []byte
	for _, r := range recs {
		var b [v3RecSize]byte
		r.put(b[:])
		data = append(data, b[:]...)
	}
	path := filepath.Join(t.TempDir(), "bucket.spill")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	st := &v3MigrateStats{}
	sink := &v3MemSink{t: t}
	mg := &v3Merger{ctx: context.Background(), workDir: t.TempDir(), memRecs: 1 << 20, sink: sink, st: st}
	if err := mg.processSpill(path, 12); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("%016x loc %v", k, []history.Location{loc(5, 12), loc(7, 1), loc(6, 3)})
	if len(sink.rows) != 1 || sink.rows[0] != want {
		t.Fatalf("rows %v, want %s", sink.rows, want)
	}
	if st.SharedKeys != 1 || st.NumConflicts != 1 {
		t.Fatalf("stats %+v", st)
	}
	out := buf.String()
	for _, w := range []string{fmt.Sprintf("key %016x is shared by different message-ids", k), "group DB numbers 10 and 12, keeping 12"} {
		if !strings.Contains(out, w) {
			t.Errorf("log lacks %q:\n%s", w, out)
		}
	}
}

// TestV3MigrateOpensWithHistoryPackage: the migrated directory opens through internal/history
// in v3 mode and answers Exists and LookupLocations as the fixture expects
func TestV3MigrateOpensWithHistoryPackage(t *testing.T) {
	fx := newV3Fixture(t, false)
	v3Run(t, fx.opts())
	history.ENABLE_HISTORY = true
	cfg := history.DefaultConfig()
	cfg.HistoryDir = fx.hd
	cfg.Format = history.HistoryFormatV3
	h, err := history.NewHistory(cfg, nil)
	if err != nil {
		t.Fatalf("NewHistory: %v", err)
	}
	defer func() {
		if err := h.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	if !h.IsV3() {
		t.Fatal("migrated directory not opened in v3 mode")
	}
	for mid, w := range fx.want {
		ok, err := h.Exists(mid)
		if err != nil || !ok {
			t.Errorf("Exists(%s) = %v, %v", mid, ok, err)
		}
		locs, err := h.LookupLocations(mid)
		if err != nil {
			t.Errorf("LookupLocations(%s): %v", mid, err)
			continue
		}
		if w.rej {
			if locs == nil || len(locs) != 0 {
				t.Errorf("%s: reject gives %v, want a non-nil empty result", mid, locs)
			}
			continue
		}
		if !reflect.DeepEqual(locs, w.locs) {
			t.Errorf("%s: LookupLocations %v, want %v", mid, locs, w.locs)
		}
	}
	if ok, err := h.Exists("<unknown@t>"); err != nil || ok {
		t.Errorf("Exists(unknown) = %v, %v", ok, err)
	}
	if locs, err := h.LookupLocations("<unknown@t>"); err != nil || locs != nil {
		t.Errorf("LookupLocations(unknown) = %v, %v", locs, err)
	}
}
