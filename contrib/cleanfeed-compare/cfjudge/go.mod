module github.com/go-while/go-pugleaf/contrib/cleanfeed-compare/cfjudge

go 1.27.4

// go-cleanfeed-ng is not published yet: build in workspace mode with a go.work that uses a
// local go-cleanfeed-ng tree at cf-sync-2026-12-6-gw (9fc1346) or later (see ../README.md).
require (
	github.com/go-while/go-cleanfeed-ng v0.0.0-00010101000000-000000000000
	github.com/mattn/go-sqlite3 v1.14.53
)
