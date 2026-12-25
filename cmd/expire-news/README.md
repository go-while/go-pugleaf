# expire-news

A comprehensive news article expiration and pruning tool for go-pugleaf NNTP server.

## Overview

The `expire-news` tool manages article lifecycle in newsgroups by providing two main operations:
- **Age-based expiry**: Remove articles older than specified days
- **Count-based pruning**: Remove oldest articles to respect maximum article limits

## Features

- **Dual Operation Modes**: Expiry by age and/or pruning by count
- **Flexible Group Selection**: Single groups, wildcards, or all groups
- **Safety Features**: Dry-run mode, force flag requirement, comprehensive logging
- **Performance Optimized**: Batch processing with SQLite parameter limit handling
- **Database Integration**: Respects per-group settings and updates counters automatically

## Usage

### Basic Commands

```bash
# Show help and examples
./expire-news -help

# Dry run to see what would be deleted
./expire-news -group '$all' -days 30 -dry-run

# Actually expire articles (requires -force)
./expire-news -group '$all' -days 30 -force

# Prune groups to respect max_articles limits
./expire-news -group '$all' -prune -force

# Combined expiry and pruning
./expire-news -group '$all' -days 30 -prune -force
```

### Command Line Options

| Flag | Description | Default |
|------|-------------|---------|
| `-group` | Newsgroup pattern (`$all`, `alt.*`, or specific group) | Required |
| `-days` | Delete articles older than N days (one of `-days`, `-respect-expiry`, `-peer-cutoff`, or `-prune` is required) | 0 (no age expiry) |
| `-prune` | Remove oldest articles to respect max_articles limit | false |
| `-respect-expiry` | Use per-group expiry_days from database | false |
| `-peer-cutoff` | Match peer intake age on transit installations | false |
| `-dry-run` | Preview mode - show what would be deleted | false |
| `-force` | Required for actual deletions | false |
| `-batch-size` | Articles to process per batch (1-10000) | 1000 |
| `-trim-history` | Trim history locations at least 24 hours after article deletion | false |
| `-history-init` | With `-trim-history`: allow creating a new empty v3 history index although group databases with articles exist (an empty history directory beside them is otherwise refused as a likely unmounted dataset). Use it for one run only, then remove it: kept in a cron line or unit file it disables that guard. Only for a deliberately empty history: convert an existing v2 index with `history-rebuild -v3-migrate`; without a v2 index, index the group databases with `history-rebuild -v3-migrate -v3-migrate-from-groupdbs` | false |
| `-data` | Data directory | `./data` |
| `-help` | Show usage examples and exit | false |

### Group Selection Patterns

- `$all` - Process all active newsgroups
- `alt.*` - Process all groups starting with "alt."
- `comp.lang.go` - Process specific newsgroup
- `news.*` - Process all groups starting with "news."

`$all` and wildcards (a name prefix followed by `*`) select only active groups. A single group
that does not exist or is inactive is an error (exit code 1). With `-trim-history`, `$all` and
wildcards also visit the inactive groups, only to run the history trims that are due there (a
group that was deactivated after an expiry); an inactive group is never expired or pruned.

An active group can appear in the catalog before its first article arrives. Expiry, pruning
and history trimming skip groups without a database file, including during dry runs.
Existing databases are checked even when the catalog reports zero articles.

## Operation Modes

### Age-Based Expiry

Removes articles older than specified days using the article's `date_sent` field.

```bash
# Expire articles older than 30 days in all groups
./expire-news -group '$all' -days 30 -force

# Use per-group expiry_days settings from database
./expire-news -group '$all' -respect-expiry -force
```

**Default Behavior**: Groups with `expiry_days = 0` are considered to have infinite retention (no expiry).
With `-respect-expiry` a group's `expiry_days` overrides `-days`, and groups with `expiry_days = 0`
are not expired by age even when `-days` is set.

### Transit Expiry

`-peer-cutoff` uses the same `PeerArticleMaxAgeHours` database setting as
`IHAVE` and `TAKETHIS`. It prefers a valid `Injection-Date` and falls back to
the stored sender date. Set the peer limit to `168` for a seven-day transit
policy. Migration 0037 seeds `PeerArticleMaxAgeHours=240` if the setting is
absent. An unset, non-numeric, or out-of-range value also uses this 240-hour
(ten-day) default. Set it explicitly to `0` to skip age deletion. Previously
scheduled history trims can still finish.

Use this mode only on the transit server's data root. It applies the age
limit to all articles in the selected groups, including fetched, imported,
and locally posted articles. A future `Injection-Date` also delays expiry.
The peer intake setting `PeerArticleMaxFutureHours` bounds future-dated
offers unless set to `0`, which allows arbitrarily future-dated articles.
Run the same command again to process history trims after their 24-hour hold:

```bash
./expire-news -data /path/to/transit-data -group '$all' -peer-cutoff -force -trim-history
```

### Count-Based Pruning

Removes oldest articles (by `article_num`) to keep groups under their `max_articles` limit.

```bash
# Prune all groups to respect their max_articles settings
./expire-news -group '$all' -prune -force

# Prune specific newsgroup pattern
./expire-news -group 'alt.*' -prune -force
```

**Default Behavior**: Groups with `max_articles = 0` are considered to have no count limit (keep forever).

**Pruning Logic**: If a group has 920 articles and `max_articles = 10`, it will delete articles 1-910 and keep articles 911-920 (the newest 10).

### Threads whose first article expires

When the first article of a thread expires or is pruned while replies to it stay, the replies
are threaded again when the group's run ends, as `recover-db -thread-pending` would thread
them: the thread stays in the web group view, now starting at its oldest remaining reply (two
replies that both answered only the expired article become two threads). For this the run reads
the article numbers between the lowest and the highest such reply once more; a run that removed
no thread start with remaining replies reads nothing extra.

### History Index (`-trim-history`)

By default expired or pruned articles **stay in the message-id history index**
(`<data>/history`), INN-style "remember": the server keeps rejecting them as duplicates
when a peer or fetcher offers them again.

With `-trim-history` (live mode only), each deletion schedules a history trim
in the same group database transaction. A later `-trim-history` run for that
group removes the deleted location once it has been kept for 24 hours. Run the
command on a schedule to process due trims, including on days when there are
no new deletions. An entry without any group left is deleted. Crossposts keep
their other locations, and an article restored to the group keeps its history.
A later deletion without `-trim-history` cancels any older scheduled trim
for that location. Run large trim backlogs off-peak. The command holds the
group write transaction while each batch of history removals commits, so
writers for that group may wait.

The trim works the same on a v2 and a v3 history index (history-v3): it goes
through the history API, which removes the group's location by message-id.

```bash
./expire-news -group '$all' -days 30 -force -trim-history
```

A manual `history-rebuild -trim` reconciles the whole index immediately and can
remove history still within the one-day window.

### Articles without date_sent

With `-peer-cutoff`, a valid `Injection-Date` can determine expiry even
when `date_sent` is NULL or unparseable. Other age-based modes require a
valid `date_sent`. The command reports articles without a usable expiry date
per group. `-prune` can still remove them by article number.

## Database Schema Requirements

The tool expects newsgroups to have the following fields:

```sql
CREATE TABLE newsgroups (
    name TEXT PRIMARY KEY,
    expiry_days INTEGER DEFAULT 0,     -- 0 = infinite retention
    max_articles INTEGER DEFAULT 0,    -- 0 = no limit
    message_count INTEGER,
    last_article INTEGER,
    high_water INTEGER,
    low_water INTEGER,
    -- ... other fields
);
```

## Safety Features

1. **Dry-Run First**: Always test with `-dry-run` before using `-force`
2. **Force Required**: Actual deletions require explicit `-force` flag
3. **Batch Processing**: Handles large datasets without memory issues
4. **Transaction Safety**: Each batch is deleted in one group database transaction (articles,
   threads and the thread caches `tree_stats`, `cached_trees`, `thread_cache`); the spam flags of the
   deleted articles in the main database are removed afterwards
5. **Counter Updates**: After each committed batch, expiry subtracts the number of rows
   actually deleted from `message_count`. It raises `low_water` to the first surviving
   article number, or to the next article number if the group is empty. The batch
   writer normally publishes `last_article` and `high_water`. Expiry raises them to
   at least the last assigned number so deleting a row before the writer reads
   back its number cannot leave the high marks behind. The group delete and
   catalog update commit separately. Catalogs with existing counter drift or a
   failure between those commits may need a one-time catalog repair.
6. **Progress Logging**: Detailed logging of operations and progress

## Performance Considerations

- **Batch Size**: Default 1000 articles per batch, adjustable with `-batch-size`
- **SQLite Limits**: Automatically chunks operations to stay under SQLite's parameter limits
- **Memory Management**: Processes articles in batches to avoid memory issues
- **Database Connections**: Properly manages and returns database connections

## Examples

### Daily Maintenance
```bash
# Combined daily maintenance: expire old articles and enforce limits
./expire-news -group '$all' -respect-expiry -prune -force
```

### Specific Group Management
```bash
# Clean up alt.* groups - expire after 7 days, prune each group to its max_articles
./expire-news -group 'alt.*' -days 7 -prune -force
```

### Testing Changes
```bash
# Always test first with dry-run
./expire-news -group 'comp.lang.go' -days 90 -prune -dry-run

# Then apply if results look correct
./expire-news -group 'comp.lang.go' -days 90 -prune -force
```

### Emergency Cleanup
```bash
# Aggressive cleanup for storage issues
./expire-news -group '$all' -days 14 -prune -force
```

## Building

```bash
# Build the tool
cd /path/to/go-pugleaf
go build -o build/expire-news ./cmd/expire-news

# Or use the build script
./build_expire-news.sh
```

## Output Example

```
2025/08/04 03:39:04 Starting go-pugleaf News Expiration Tool (version 1.0.0)
Found 150 newsgroups to process
DRY RUN MODE: No articles will actually be deleted
PRUNE MODE: Will respect max_articles limits
EXPIRY MODE: Will remove old articles

[1/150] Processing alt.binaries.test expiry (using command line: 30 days)
Expiring articles older than: 2025-07-05 03:39:04
Skipping alt.binaries.test pruning (no max_articles limit set)
Would process alt.binaries.test: expired 450 (age) (scanned 1200)

[2/150] Processing comp.lang.go expiry (using command line: 30 days)
Expiring articles older than: 2025-07-05 03:39:04
Pruning comp.lang.go to max 1000 articles
Group comp.lang.go has 1250 articles, need to remove 250 to stay under limit of 1000
Would process comp.lang.go: expired 12 (age), pruned 250 (count) (scanned 2500)

=== Expiration Summary ===
Would process 15420 articles total (scanned 125000 articles)
Use -force to actually perform deletions
```

## Error Handling

The tool handles various error conditions gracefully:
- With `$all` or a wildcard, inactive groups are not expired or pruned; a single `-group` that is
  missing or inactive stops the run (exit code 1)
- Database connection issues are logged and processing continues with other groups
- Invalid article data is logged but doesn't stop the process
- Transaction failures cause rollback and error reporting
- Ctrl+C stops after the current group; queued history removals are flushed and the
  databases are shut down cleanly
- Exit code: 0 ok, 1 errors, 130 interrupted

## Integration

This tool is designed to be run as part of regular maintenance:
- Cron jobs for automated cleanup
- Integration with monitoring systems
- Safe for concurrent operation with NNTP server
