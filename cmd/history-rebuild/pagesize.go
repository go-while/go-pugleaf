package main

import (
	"context"
	"log"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/history"
)

// convertHistoryPageSize rewrites every history database file in historyDir with pageSize
// (VACUUM, database.ConvertPageSize), one after the other. Run it with every go-pugleaf
// process stopped: a file another process has open is skipped as busy. The VACUUM copy goes
// to a temp file in historyDir. A failure leaves that file as it was. It returns the number
// of files that were not converted (busy or failed); missing files are only logged. ctx stops
// before the next file and interrupts a running VACUUM.
func convertHistoryPageSize(ctx context.Context, historyDir string, pageSize int) (notConverted int) {
	numDBs, _, _ := history.GetShardConfig(history.SHARD_16_256)
	opt := database.ConvertOptions{
		PageSize:    pageSize,
		TempDir:     historyDir,
		JournalMode: "WAL",
	}
	converted, unchanged, missing := 0, 0, 0
	for dbIndex := 0; dbIndex < numDBs; dbIndex++ {
		if ctx.Err() != nil {
			log.Printf("[HISTORY-REBUILD] -convert-pagesize stopped before file %d/%d", dbIndex+1, numDBs)
			notConverted += numDBs - dbIndex
			break
		}
		path := historyFilePath(historyDir, dbIndex)
		res, err := database.ConvertPageSize(ctx, path, opt)
		status := database.ConvertFailed
		if res != nil {
			status = res.Status
		}
		switch status {
		case database.ConvertDone:
			converted++
		case database.ConvertUnchanged:
			unchanged++
			continue
		case database.ConvertMissing:
			missing++
			log.Printf("[HISTORY-REBUILD] %s: no history database file", path)
			continue
		default:
			notConverted++
		}
		database.LogConvertResult("[HISTORY-REBUILD]", path, res, err)
	}
	log.Printf("[HISTORY-REBUILD] -convert-pagesize %d: %d converted, %d already, %d missing, %d not converted",
		pageSize, converted, unchanged, missing, notConverted)
	return notConverted
}
