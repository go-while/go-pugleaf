package main

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"sort"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

// convertTotals counts the outcomes of convertGroupsPageSize.
type convertTotals struct {
	Converted, Unchanged, Missing, Busy, TooSmall, TooLarge, Failed int
	BytesBefore, BytesAfter                                         int64 // of the converted files
}

// convertGroupsPageSize rewrites the group database of every group with pageSize (VACUUM,
// database.ConvertPageSize), offline: the files are converted directly (never through
// GetGroupDB, which would create a missing one). A file another process has open is skipped
// as busy, a file under minMB MiB (0 = no minimum) as too small (only counted), a file over
// maxMB MiB (0 = no limit) as too large; a failure leaves that database
// as it was. largestFirst converts the biggest files first. ctx stops before the next group
// and interrupts a running VACUUM.
func convertGroupsPageSize(ctx context.Context, dataDir string, groups []*models.Newsgroup, pageSize, minMB, maxMB int, largestFirst bool) convertTotals {
	type item struct {
		name, path string
		size       int64
	}
	items := make([]item, 0, len(groups))
	for _, g := range groups {
		it := item{name: g.Name, path: database.GroupDBFile(dataDir, g.Name)}
		if st, err := os.Stat(it.path); err == nil {
			it.size = st.Size()
		}
		items = append(items, it)
	}
	if largestFirst {
		sort.SliceStable(items, func(i, j int) bool { return items[i].size > items[j].size })
	}
	opt := database.ConvertOptions{
		PageSize:    pageSize,
		MaxBytes:    int64(maxMB) << 20,
		MinBytes:    int64(minMB) << 20,
		TempDir:     filepath.Join(dataDir, "db"),
		JournalMode: "WAL",
	}
	var tot convertTotals
	for i, it := range items {
		if ctx.Err() != nil {
			log.Printf("[RECOVER] -convert-pagesize stopped before group %d/%d", i+1, len(items))
			break
		}
		res, err := database.ConvertPageSize(ctx, it.path, opt)
		status := database.ConvertFailed
		if res != nil {
			status = res.Status
		}
		switch status {
		case database.ConvertDone:
			tot.Converted++
			tot.BytesBefore += res.SizeBefore
			tot.BytesAfter += res.SizeAfter
		case database.ConvertUnchanged:
			tot.Unchanged++
		case database.ConvertMissing:
			tot.Missing++
			log.Printf("[RECOVER] [%d/%d] group '%s': no database file", i+1, len(items), it.name)
			continue
		case database.ConvertBusy:
			tot.Busy++
		case database.ConvertTooSmall:
			tot.TooSmall++
			continue
		case database.ConvertTooLarge:
			tot.TooLarge++
		default:
			tot.Failed++
		}
		if status != database.ConvertUnchanged {
			database.LogConvertResult("[RECOVER]", "group '"+it.name+"'", res, err)
		}
	}
	log.Printf("[RECOVER] -convert-pagesize %d: %d converted (%d -> %d bytes), %d already, %d without file, %d busy, %d under %d MiB, %d over %d MiB, %d failed",
		pageSize, tot.Converted, tot.BytesBefore, tot.BytesAfter, tot.Unchanged, tot.Missing, tot.Busy, tot.TooSmall, minMB, tot.TooLarge, maxMB, tot.Failed)
	return tot
}
