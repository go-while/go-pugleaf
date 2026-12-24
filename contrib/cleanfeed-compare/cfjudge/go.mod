module github.com/go-while/go-pugleaf/contrib/cleanfeed-compare/cfjudge

go 1.27.4

// github.com/go-while/go-cleanfeed-ng is not published yet, so it is not required here: build
// in workspace mode with a go.work that also uses a local go-cleanfeed-ng tree at
// cf-sync-2026-12-6-gw (9fc1346) or later (see ../README.md).
require github.com/mattn/go-sqlite3 v1.14.53
