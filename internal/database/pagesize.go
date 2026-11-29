package database

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/mattn/go-sqlite3"
)

// SQLite page sizes (plan sqlite-pagesize-64k). New main and group databases are created with
// DefaultSQLitePageSize (the one place to change that default; history files have their own,
// history.DefaultShardPageSize): a page size equal to the ZFS recordsize of the dataset writes
// far less than 4 KiB pages. Existing files keep their page size until they are converted
// with ConvertPageSize (VACUUM).
const (
	DefaultSQLitePageSize = 65536
	MinSQLitePageSize     = 4096
	MaxSQLitePageSize     = 65536

	// DefaultConvertPageSizeMinMB is the default of -convert-pagesize-min-mb: smaller group
	// databases are not converted, because every table and index takes at least one page (an
	// empty group database grows from about 151 KB to about 2.2 MB with 64 KiB pages) and most
	// groups are small.
	DefaultConvertPageSizeMinMB = 64
	// DefaultConvertPageSizeMaxMB is the default of -convert-pagesize-max-mb in the importer
	// and the fetcher: larger group databases are left alone, so the writer of a group never
	// waits for a very long conversion (recover-db converts them offline).
	DefaultConvertPageSizeMaxMB = 1024
	// DefaultMainDBPageSize is the page size of a new main database (cfg/pugleaf.sq3): it
	// takes many small writes (sessions, post queue, stats), so it keeps SQLite's 4 KiB.
	DefaultMainDBPageSize = 4096
)

// ValidSQLitePageSize reports whether n is a page size the tools accept: a power of two
// from MinSQLitePageSize to MaxSQLitePageSize.
func ValidSQLitePageSize(n int) bool {
	return n >= MinSQLitePageSize && n <= MaxSQLitePageSize && n&(n-1) == 0
}

// effectivePageSize is n, or DefaultSQLitePageSize when n is not a valid page size (0 = default).
func effectivePageSize(n int) int {
	if ValidSQLitePageSize(n) {
		return n
	}
	return DefaultSQLitePageSize
}

// GroupDBFile returns the path of a group database below dataDir (the layout of GetGroupDB),
// without creating anything.
func GroupDBFile(dataDir, groupName string) string {
	return filepath.Join(dataDir, "db", MD5Hash(groupName), SanitizeGroupName(groupName)+".db")
}

// ConvertStatus is the outcome of ConvertPageSize.
type ConvertStatus int

const (
	ConvertDone      ConvertStatus = iota // converted to the new page size
	ConvertUnchanged                      // the file already has the page size
	ConvertMissing                        // no file, an empty file or no SQLite header: nothing to convert
	ConvertBusy                           // another connection has the file open: try again later
	ConvertTooLarge                       // larger than ConvertOptions.MaxBytes: not converted
	ConvertTooSmall                       // smaller than ConvertOptions.MinBytes: not converted
	ConvertFailed                         // an error (returned); the database is left usable
)

func (s ConvertStatus) String() string {
	switch s {
	case ConvertDone:
		return "converted"
	case ConvertUnchanged:
		return "unchanged"
	case ConvertMissing:
		return "missing"
	case ConvertBusy:
		return "busy"
	case ConvertTooLarge:
		return "too large"
	case ConvertTooSmall:
		return "too small"
	case ConvertFailed:
		return "failed"
	}
	return fmt.Sprintf("ConvertStatus(%d)", int(s))
}

// ConvertOptions are the settings of ConvertPageSize.
type ConvertOptions struct {
	PageSize int   // target page size (invalid or 0 = DefaultSQLitePageSize)
	MaxBytes int64 // files larger than this are not converted (0 = no limit)
	MinBytes int64 // files smaller than this are not converted (0 = no minimum)
	// JournalMode is the journal mode the file gets afterwards, on every path once it was
	// switched to DELETE ("" = the mode it had before).
	JournalMode string
	// BusyTimeout is the busy timeout in milliseconds once the file is held in DELETE mode
	// (VACUUM, restoring the journal mode). The switch out of WAL mode never waits.
	BusyTimeout int
}

// ConvertResult describes one ConvertPageSize call.
type ConvertResult struct {
	Path        string
	Status      ConvertStatus
	OldPageSize int           // page size found (0 when unknown)
	NewPageSize int           // page size afterwards (0 when unknown)
	Target      int           // page size asked for
	SizeBefore  int64         // file size in bytes before
	SizeAfter   int64         // file size in bytes afterwards (0 when not converted)
	Duration    time.Duration // time spent in ConvertPageSize
	Reason      string        // why a file was busy or skipped (log text)
}

// sqliteTempDir is the directory SetSQLiteTempDir set: SQLite's temp directory is
// process-wide and is set once, at program start.
var (
	sqliteTempDirMu sync.Mutex
	sqliteTempDir   string
)

// SetSQLiteTempDir points SQLite's process-wide temp directory (PRAGMA temp_store_directory)
// at dir, where VACUUM in ConvertPageSize builds its copy (as large as the database): call it
// once at program start, before the process opens any other SQLite connection, with a
// directory on the filesystem of the databases (created when missing). It is never changed at
// runtime: a later call with another directory is logged and keeps the first one.
func SetSQLiteTempDir(dir string) error {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	sqliteTempDirMu.Lock()
	defer sqliteTempDirMu.Unlock()
	if sqliteTempDir != "" {
		if dir != sqliteTempDir {
			log.Printf("[DATABASE] SQLite temp directory stays %q (not changed to %q at runtime)", sqliteTempDir, dir)
		}
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	sdb, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		return err
	}
	defer sdb.Close()
	quoted := "'" + strings.ReplaceAll(dir, "'", "''") + "'"
	if _, err := sdb.Exec("PRAGMA temp_store_directory = " + quoted); err != nil {
		return fmt.Errorf("temp directory %q: %w", dir, err)
	}
	sqliteTempDir = dir
	return nil
}

// vacuumSQL is the statement ConvertPageSize runs (a test replaces it to make VACUUM fail).
var vacuumSQL = "VACUUM"

// convertMu lets one on-load conversion run at a time per process (convertGroupDBOnOpen).
var convertMu sync.Mutex

// ReadSQLitePageSize returns the page size stored in the header of the SQLite file at path,
// without opening it with SQLite. ok is false when the file is missing, empty or has no
// SQLite header.
func ReadSQLitePageSize(path string) (pageSize int, ok bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, false, nil
		}
		return 0, false, err
	}
	defer f.Close()
	var hdr [100]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return 0, false, nil
		}
		return 0, false, err
	}
	if string(hdr[:16]) != "SQLite format 3\x00" {
		return 0, false, nil
	}
	ps := int(binary.BigEndian.Uint16(hdr[16:18]))
	if ps == 1 {
		ps = 65536
	}
	return ps, true, nil
}

// isSQLiteBusy reports whether err is SQLITE_BUSY or SQLITE_LOCKED.
func isSQLiteBusy(err error) bool {
	var se sqlite3.Error
	if errors.As(err, &se) {
		return se.Code == sqlite3.ErrBusy || se.Code == sqlite3.ErrLocked
	}
	return false
}

// ConvertPageSize rewrites the SQLite database at path with the page size opt.PageSize
// (VACUUM), on a connection of its own. It converts only with exclusive access: when another
// connection, in this process or another, has the file open in WAL mode, the switch to DELETE
// mode fails and the file is left as it is (ConvertBusy). The VACUUM copy goes to a temp file
// (temp_store = FILE, in the directory of SetSQLiteTempDir), never to memory. VACUUM is
// atomic: a failure (disk full, I/O error, ctx cancelled) leaves the old database; the journal
// mode is restored on every path after the switch, right after VACUUM, and the result is
// verified (page size; PRAGMA quick_check on the file back in WAL mode, without the exclusive
// lock). ctx interrupts the VACUUM and the check; the journal mode is restored without it.
func ConvertPageSize(ctx context.Context, path string, opt ConvertOptions) (res *ConvertResult, err error) {
	start := time.Now()
	target := effectivePageSize(opt.PageSize)
	res = &ConvertResult{Path: path, Status: ConvertFailed, Target: target}
	defer func() { res.Duration = time.Since(start) }()

	st, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			res.Status = ConvertMissing
			return res, nil
		}
		return res, err
	}
	res.SizeBefore = st.Size()
	ps, ok, err := ReadSQLitePageSize(path)
	if err != nil {
		return res, err
	}
	if !ok {
		res.Status = ConvertMissing
		return res, nil
	}
	res.OldPageSize = ps
	if ps == target {
		res.Status = ConvertUnchanged
		res.NewPageSize = ps
		return res, nil
	}
	if opt.MinBytes > 0 && res.SizeBefore < opt.MinBytes {
		res.Status = ConvertTooSmall
		res.Reason = fmt.Sprintf("%d bytes < minimum %d", res.SizeBefore, opt.MinBytes)
		return res, nil
	}
	if opt.MaxBytes > 0 && res.SizeBefore > opt.MaxBytes {
		res.Status = ConvertTooLarge
		res.Reason = fmt.Sprintf("%d bytes > limit %d", res.SizeBefore, opt.MaxBytes)
		return res, nil
	}

	absPath, err := filepath.Abs(path)
	if err != nil {
		return res, err
	}
	// mode=rw: never create a file; a plain connection without the pool's ConnectHook (no
	// WAL pragma, no temp_store = MEMORY)
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(absPath), RawQuery: "mode=rw&_busy_timeout=0"}
	sdb, err := sql.Open("sqlite3", uri.String())
	if err != nil {
		return res, err
	}
	defer sdb.Close()
	sdb.SetMaxOpenConns(1)
	conn, err := sdb.Conn(context.Background())
	if err != nil {
		if isSQLiteBusy(err) {
			res.Status = ConvertBusy
			res.Reason = err.Error()
			return res, nil
		}
		return res, err
	}
	defer conn.Close()
	bg := context.Background()

	// the header check above was a pre-filter: opening may have rolled back a hot journal
	if err := conn.QueryRowContext(bg, "PRAGMA page_size").Scan(&ps); err != nil {
		if isSQLiteBusy(err) {
			res.Status = ConvertBusy
			res.Reason = err.Error()
			return res, nil
		}
		return res, fmt.Errorf("read page size: %w", err)
	}
	res.OldPageSize = ps
	if ps == target {
		res.Status = ConvertUnchanged
		res.NewPageSize = ps
		return res, nil
	}
	var oldMode string
	if err := conn.QueryRowContext(bg, "PRAGMA journal_mode").Scan(&oldMode); err != nil {
		if isSQLiteBusy(err) {
			res.Status = ConvertBusy
			res.Reason = err.Error()
			return res, nil
		}
		return res, fmt.Errorf("read journal mode: %w", err)
	}
	restoreMode := opt.JournalMode
	if restoreMode == "" {
		restoreMode = oldMode
	}

	// Leaving WAL mode needs an exclusive lock: it fails at once while any other connection
	// has the file open in WAL mode (busy_timeout 0).
	var mode string
	if err := conn.QueryRowContext(bg, "PRAGMA journal_mode = DELETE").Scan(&mode); err != nil {
		if isSQLiteBusy(err) {
			res.Status = ConvertBusy
			res.Reason = err.Error()
			return res, nil
		}
		return res, fmt.Errorf("journal_mode DELETE: %w", err)
	}
	if !strings.EqualFold(mode, "delete") {
		res.Status = ConvertBusy
		res.Reason = fmt.Sprintf("journal mode stays %q (open elsewhere)", mode)
		return res, nil
	}

	// From here on the file is in DELETE mode: restore the journal mode on every path, on the
	// success path right after VACUUM (restore is called once; the defer covers early returns).
	restored := false
	restore := func() error {
		restored = true
		var got string
		rerr := conn.QueryRowContext(bg, "PRAGMA journal_mode = "+restoreMode).Scan(&got)
		if rerr == nil && !strings.EqualFold(got, restoreMode) {
			rerr = fmt.Errorf("journal mode is %q", got)
		}
		if rerr != nil {
			return fmt.Errorf("restore journal_mode %s: %w", restoreMode, rerr)
		}
		return nil
	}
	defer func() {
		if !restored {
			if rerr := restore(); rerr != nil {
				if err == nil {
					res.Status = ConvertFailed
					err = rerr
				} else {
					err = fmt.Errorf("%w; %v", err, rerr)
				}
			}
		}
		if st, serr := os.Stat(path); serr == nil && res.Status == ConvertDone {
			res.SizeAfter = st.Size()
		}
	}()

	busyTimeout := opt.BusyTimeout
	if busyTimeout <= 0 {
		busyTimeout = SQLITE_busy_timeout
	}
	if _, err := conn.ExecContext(bg, fmt.Sprintf("PRAGMA busy_timeout = %d", busyTimeout)); err != nil {
		return res, fmt.Errorf("busy_timeout: %w", err)
	}
	// VACUUM builds its copy in a temp database: on disk, never in memory
	if _, err := conn.ExecContext(bg, "PRAGMA temp_store = FILE"); err != nil {
		return res, fmt.Errorf("temp_store FILE: %w", err)
	}
	if _, err := conn.ExecContext(bg, fmt.Sprintf("PRAGMA page_size = %d", target)); err != nil {
		return res, fmt.Errorf("page_size %d: %w", target, err)
	}
	// sqlite3_interrupt is a no-op before a statement runs: check a cancelled ctx first
	if err := ctx.Err(); err != nil {
		return res, fmt.Errorf("before VACUUM: %w", err)
	}
	if _, err := conn.ExecContext(ctx, vacuumSQL); err != nil {
		if isSQLiteBusy(err) {
			res.Status = ConvertBusy
			res.Reason = "VACUUM: " + err.Error()
			return res, nil
		}
		return res, fmt.Errorf("VACUUM: %w", err)
	}
	if err := conn.QueryRowContext(bg, "PRAGMA page_size").Scan(&ps); err != nil {
		return res, fmt.Errorf("read page size after VACUUM: %w", err)
	}
	res.NewPageSize = ps
	if ps != target {
		return res, fmt.Errorf("page size is %d after VACUUM, want %d", ps, target)
	}
	if err := restore(); err != nil {
		return res, err
	}
	res.Status = ConvertDone
	if err := quickCheck(ctx, conn); err != nil {
		if ctx.Err() != nil {
			// converted (VACUUM and page size are done), only the check was cut short
			res.Reason = "quick_check interrupted: " + err.Error()
			return res, nil
		}
		res.Status = ConvertFailed
		return res, err
	}
	return res, nil
}

// quickCheck runs PRAGMA quick_check and returns an error unless it reports "ok".
func quickCheck(ctx context.Context, conn *sql.Conn) error {
	rows, err := conn.QueryContext(ctx, "PRAGMA quick_check")
	if err != nil {
		return fmt.Errorf("quick_check: %w", err)
	}
	defer rows.Close()
	var msgs []string
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			return fmt.Errorf("quick_check: %w", err)
		}
		if len(msgs) < 10 {
			msgs = append(msgs, m)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("quick_check: %w", err)
	}
	if len(msgs) != 1 || msgs[0] != "ok" {
		return fmt.Errorf("quick_check: %s", strings.Join(msgs, "; "))
	}
	return nil
}

// LogConvertResult logs the outcome of a conversion with prefix (e.g. "[DATABASE]") and the
// name of the database (group or file).
func LogConvertResult(prefix, name string, res *ConvertResult, err error) {
	if res == nil {
		log.Printf("%s page size of %s: %v", prefix, name, err)
		return
	}
	switch res.Status {
	case ConvertDone:
		note := ""
		if res.Reason != "" {
			note = " (" + res.Reason + ")"
		}
		log.Printf("%s page size of %s converted %d -> %d: %d -> %d bytes in %v%s",
			prefix, name, res.OldPageSize, res.NewPageSize, res.SizeBefore, res.SizeAfter, res.Duration.Round(time.Millisecond), note)
	case ConvertBusy:
		log.Printf("%s page size of %s not converted (%d bytes, page size %d): in use by another connection: %s",
			prefix, name, res.SizeBefore, res.OldPageSize, res.Reason)
	case ConvertTooLarge:
		log.Printf("%s page size of %s not converted (page size %d): %s", prefix, name, res.OldPageSize, res.Reason)
	case ConvertFailed:
		log.Printf("%s page size of %s: conversion %d -> %d failed after %v, database left usable: %v",
			prefix, name, res.OldPageSize, res.Target, res.Duration.Round(time.Millisecond), err)
	}
}

// convertGroupDBOnOpen converts the group database file to DBConfig.PageSize before
// initGroupDB opens its pool (DBConfig.ConvertPageSize). It never fails the open: a file in
// use elsewhere (busy) is logged once per run and tried again on a later open; a file over
// ConvertPageSizeMaxMB or a failed conversion is logged and not tried again in this run; a file
// under ConvertPageSizeMinMB is only counted (logPageSizeSkips at Shutdown). The
// VACUUM is interrupted when the database shuts down (StopChan or Shutdown). Other callers of
// GetGroupDB for the same group wait while it runs (the batch writer without limit, others
// up to the 60 s init timeout).
func (db *Database) convertGroupDBOnOpen(groupName, groupDBfile string) {
	db.pageSizeSkipMu.Lock()
	prev, seen := db.pageSizeSkip[groupName]
	db.pageSizeSkipMu.Unlock()
	if seen && prev != ConvertBusy {
		return
	}
	// the common case (new file, or already converted): one header read, nothing else
	if ps, ok, err := ReadSQLitePageSize(groupDBfile); err == nil && (!ok || ps == effectivePageSize(db.dbconfig.PageSize)) {
		return
	}
	// one VACUUM at a time per process: while another group converts, this one opens as it
	// is and is tried again on a later open
	if !convertMu.TryLock() {
		return
	}
	defer convertMu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopChan, bgStop := db.StopChan, db.backgroundStop()
	if stopChan != nil || bgStop != nil {
		go func() {
			// nil channels never fire; ctx.Done ends the watcher when the conversion returns
			select {
			case <-stopChan:
			case <-bgStop:
			case <-ctx.Done():
			}
			cancel()
		}()
	}

	opt := ConvertOptions{
		PageSize:    db.dbconfig.PageSize,
		MaxBytes:    int64(db.dbconfig.ConvertPageSizeMaxMB) << 20,
		MinBytes:    int64(db.dbconfig.ConvertPageSizeMinMB) << 20,
		JournalMode: "DELETE",
	}
	if db.dbconfig.WALMode {
		opt.JournalMode = "WAL"
	}
	res, err := ConvertPageSize(ctx, groupDBfile, opt)
	status := ConvertFailed
	if res != nil {
		status = res.Status
	}
	switch status {
	case ConvertMissing, ConvertUnchanged:
		return
	case ConvertDone:
		LogConvertResult("[DATABASE]", "group '"+groupName+"'", res, err)
		if seen {
			db.pageSizeSkipMu.Lock()
			delete(db.pageSizeSkip, groupName)
			db.pageSizeSkipMu.Unlock()
		}
		return
	}
	if !seen && status != ConvertTooSmall {
		// busy: once per group per run; too large, failed: once (never tried again); too
		// small: counted only (most groups are small)
		LogConvertResult("[DATABASE]", "group '"+groupName+"'", res, err)
	}
	db.pageSizeSkipMu.Lock()
	if db.pageSizeSkip == nil {
		db.pageSizeSkip = make(map[string]ConvertStatus)
	}
	db.pageSizeSkip[groupName] = status
	db.pageSizeSkipMu.Unlock()
}

// logPageSizeSkips logs how many group databases DBConfig.ConvertPageSize left as they were in
// this run, by reason (Shutdown). Nothing when nothing was skipped.
func (db *Database) logPageSizeSkips() {
	db.pageSizeSkipMu.Lock()
	counts := make(map[ConvertStatus]int)
	for _, st := range db.pageSizeSkip {
		counts[st]++
	}
	db.pageSizeSkipMu.Unlock()
	if len(counts) == 0 || db.dbconfig == nil {
		return
	}
	log.Printf("[DATABASE] -convert-pagesize: group databases not converted in this run: %d under %d MiB, %d over %d MiB, %d busy, %d failed",
		counts[ConvertTooSmall], db.dbconfig.ConvertPageSizeMinMB, counts[ConvertTooLarge], db.dbconfig.ConvertPageSizeMaxMB,
		counts[ConvertBusy], counts[ConvertFailed])
}
