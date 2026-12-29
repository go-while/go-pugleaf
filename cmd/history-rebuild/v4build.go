package main

// history-rebuild -v4-build: build the v4 index of the history directory, offline.
//
//   - From a v3 index: the rows of every hist3 file are read in key order and written bucket by bucket, so no sorting
//     and little memory are needed. A v2 index or the group databases go through -v3-migrate first. The v3 files and
//     VERSION.v3 stay; putting VERSION.v3 back as VERSION returns to them.
//   - From a v4 index: twice the buckets (history.V4Grow), when it is getting full.
//
// The directory changes over with its VERSION file, which is written last. A build that stopped earlier is started again.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"sync"
	"time"

	"github.com/go-while/go-pugleaf/internal/history"
)

const (
	v4MinLog2Buckets = 10  // smallest new index: room for 20 million entries, and for growing
	v4GrowAbove      = 0.5 // a v4 index less full than this does not grow
	v4BuildParallel  = 4   // files built at once
	v4OldVersionFile = history.V3VersionFile + ".v3"
)

func runV4Build(ctx context.Context, dataDir, hd string, bucketSize int) error {
	if !v3Supported {
		return errors.New("-v4-build is supported on linux, darwin and freebsd")
	}
	if !history.DirExists(hd) {
		return fmt.Errorf("history directory %s does not exist", hd)
	}
	unlock, err := v3LockInit(filepath.Join(hd, history.V3InitLockFile))
	if errors.Is(err, errV3LockBusy) {
		return fmt.Errorf("%s is in use: stop every go-pugleaf service, cron job and importer first", hd)
	}
	if err != nil {
		return err
	}
	defer unlock()
	v3WarnOwner(hd)
	if err := v3CheckHolders(dataDir, hd, "start"); err != nil {
		return err
	}
	ver, err := readIndexVersion(hd)
	if err != nil {
		return err
	}
	if ver == nil {
		return fmt.Errorf("%s holds no v3 index: build one first with -v3-migrate (with -v3-migrate-from-groupdbs when there is no v2 index either)", hd)
	}
	if ver.IsV4() {
		return growV4(hd)
	}
	if m, err := v3ReadManifest(hd); err != nil {
		return err
	} else if m != nil {
		if err := v3RemoveInitLeftover(hd, true); err != nil {
			return err
		}
	}
	return buildV4(ctx, hd, ver, bucketSize)
}

func growV4(hd string) error {
	load, err := history.V4Load(hd)
	if err != nil {
		return err
	}
	if load < v4GrowAbove {
		log.Printf("%s the v4 index is about %.0f%% full: nothing to do", v3Log, load*100)
		return nil
	}
	log.Printf("%s the v4 index is about %.0f%% full: doubling its buckets", v3Log, load*100)
	return history.V4Grow(hd)
}

func buildV4(ctx context.Context, hd string, ver *history.V3Version, bucketSize int) error {
	start := time.Now()
	var dbs [history.V3NumFiles]*sql.DB
	defer func() {
		for _, db := range dbs {
			if db != nil {
				_ = db.Close()
			}
		}
	}()
	for f := range dbs {
		p := filepath.Join(hd, history.V3FileName(f))
		if kind, err := v3PathKind(p); err != nil || kind != 1 {
			return fmt.Errorf("%s is missing or not a file (%v)", p, err)
		}
		db, err := sql.Open("sqlite3", v3DSN(p, "mode=rw&_busy_timeout=30000"))
		if err != nil {
			return err
		}
		dbs[f] = db
	}
	entries, err := countV3Entries(ctx, dbs[:])
	if err != nil {
		return err
	}
	b, err := history.V4Log2Buckets(entries/history.V3NumFiles, bucketSize)
	if err != nil {
		return err
	}
	b = max(b, v4MinLog2Buckets)
	size := uint64(history.V3NumFiles) * uint64(bucketSize) << b
	log.Printf("%s about %d entries: 16 files of 2^%d buckets, %s", v3Log, entries, b, formatBytes(size))
	if free, _, err := v3MaintDiskFree(hd); err != nil {
		return err
	} else if free < size {
		return fmt.Errorf("not enough free space in %s: need up to %s, free %s", hd, formatBytes(size), formatBytes(free))
	}

	var wg sync.WaitGroup
	slot := make(chan struct{}, v4BuildParallel)
	errs := make([]error, len(dbs))
	for f, db := range dbs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slot <- struct{}{}
			defer func() { <-slot }()
			if errs[f] = buildV4File(ctx, hd, f, db, ver, bucketSize, b); errs[f] != nil {
				errs[f] = fmt.Errorf("%s: %w", history.V4FileName(f), errs[f])
			}
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return err
	}
	if err := v3WriteFileAtomic(hd, v4OldVersionFile, history.V3FormatVersionFile(*ver), 0o600); err != nil {
		return err
	}
	if err := history.V4Publish(hd, history.V3Version{Format: history.V4FormatVersion, Files: history.V3NumFiles,
		BucketSize: bucketSize, Salt: ver.Salt, Created: time.Now()}); err != nil {
		return err
	}
	if rs := v4RecordSize(filepath.Join(hd, history.V4FileName(0))); rs > int64(bucketSize) {
		log.Printf("%s WARNING: the filesystem stores these files in blocks of %d bytes; lookups are much faster with %d "+
			"(ZFS: set recordsize=%d on the history dataset, put %s back as VERSION and build again)", v3Log, rs, bucketSize, bucketSize, v4OldVersionFile)
	}
	log.Printf("%s v4 index ready after %v. The v3 files (hist3_*) stay for the way back (put %s back as VERSION); "+
		"delete them when you are happy with v4.", v3Log, time.Since(start).Truncate(time.Second), v4OldVersionFile)
	return nil
}

// countV3Entries estimates the entries of a v4 index: the rows, and the locations per row from the first rows of
// each file (the keys are hashes, so these rows are a fair sample)
func countV3Entries(ctx context.Context, dbs []*sql.DB) (int64, error) {
	var rows, rejects, sample, locs int64
	for _, db := range dbs {
		var n, r int64
		if err := db.QueryRowContext(ctx, "SELECT (SELECT COUNT(*) FROM loc), (SELECT COUNT(*) FROM rej)").Scan(&n, &r); err != nil {
			return 0, err
		}
		rows, rejects = rows+n, rejects+r
		err := v3ReadRows(ctx, db, "SELECT k, v, 0 FROM loc ORDER BY k LIMIT 10000", func(k int64, v []byte, _ int64) error {
			l, err := history.V3DecodeLocs(v)
			sample++
			locs += int64(len(l))
			return err
		})
		if err != nil {
			return 0, err
		}
	}
	if sample == 0 {
		return rejects, nil
	}
	return int64(float64(rows)*float64(locs)/float64(sample)) + rejects, nil
}

// v3ReadRows calls fn for every row (key, locations or NULL, day)
func v3ReadRows(ctx context.Context, db *sql.DB, query string, fn func(k int64, v []byte, day int64) error) error {
	rows, err := db.Query(query)
	if err != nil {
		return err
	}
	defer rows.Close()
	for n := 0; rows.Next(); n++ {
		if n%10000 == 0 && ctx.Err() != nil { // a context in the query costs a goroutine per row
			return ctx.Err()
		}
		var k, day int64
		var v sql.RawBytes
		if err := rows.Scan(&k, &v, &day); err != nil {
			return err
		}
		if err := fn(k, v, day); err != nil {
			return fmt.Errorf("row %d: %w", k, err)
		}
	}
	return rows.Err()
}

func buildV4File(ctx context.Context, hd string, f int, db *sql.DB, ver *history.V3Version, bucketSize int, b uint) error {
	path := filepath.Join(hd, history.V4FileName(f)+".new")
	if err := v3RemoveIfExists(path); err != nil {
		return err
	}
	w, err := history.NewV4Builder(path, f, bucketSize, b, ver.Salt)
	if err != nil {
		return err
	}
	var want uint64
	err = v3ReadRows(ctx, db, "SELECT k, v, 0 FROM loc UNION ALL SELECT k, NULL, day FROM rej ORDER BY k",
		func(k int64, v []byte, day int64) error {
			if v == nil {
				want++
				return w.AddReject(k, day)
			}
			locs, err := history.V3DecodeLocs(v)
			if err != nil {
				return fmt.Errorf("%w (repair the v3 index with -v3-rebuild)", err)
			}
			want += uint64(len(locs))
			for _, l := range locs {
				if err := w.AddLocation(k, l.GroupID); err != nil {
					return err
				}
			}
			return nil
		})
	if err != nil {
		w.Abort()
		return err
	}
	if err := w.Finish(); err != nil {
		return err
	}
	if got := w.Slots + w.Dropped + w.Merged; got != want {
		return fmt.Errorf("wrote %d entries of %d", got, want)
	}
	log.Printf("%s %s: %d entries (%d merged, %d rejects without room)", v3Log, history.V4FileName(f), w.Slots, w.Merged, w.Dropped)
	return nil
}

// analyzeV4 checks every bucket and prints what the index holds; false = damaged
func analyzeV4(hd string) (bool, error) {
	st, err := history.V4Verify(hd)
	if err != nil {
		return false, err
	}
	perBucket := float64(st.Slots) / float64(st.Buckets)
	fmt.Printf("  Buckets:        %d of %d bytes, %.1f%% full (build again above %.0f%%)\n", st.Buckets, st.BucketSize,
		100*perBucket/float64(st.BucketSize/8-1), history.V4WarnLoad*100)
	fmt.Printf("  Locations:      %d (%d in the bucket after their own)\n", st.Locations, st.Spilled)
	fmt.Printf("  Rejects:        %d\n", st.Rejects)
	fmt.Printf("  False known:    about %.2f of a billion new message-ids\n", perBucket/float64(uint64(1)<<st.MinFPBits)*1e9)
	if st.Damaged() {
		fmt.Printf("  DAMAGED:        %d buckets with a wrong checksum, %d bad entries, %d lost ones: build the index again\n",
			st.BadChecksum, st.BadSlots, st.LostSpills)
	}
	return !st.Damaged(), nil
}
