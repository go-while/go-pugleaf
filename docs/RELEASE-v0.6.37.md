# go-pugleaf v0.6.37

Changes since v0.6.35: fixes from a security audit (NNTP server, NNTP client and fetcher, database, web, tools),
a per-peer limit for inbound NNTP connections, lines over 998 octets refused (RFC 5322 §2.1.1), Go 1.27.5 and
updated dependencies. One database migration (0041, main database).

## Upgrading

1. **Build with Go 1.27.5 or newer** (Go security fixes GO-2026-7037 to GO-2026-7052; golang.org/x/net v0.65.0).
   go-sqlite3 still needs cgo and a C compiler.
2. **Stop the services, the fetcher and any running import, install the new binaries, start again.** Migration 0041
   runs on the first start.
3. **Admin rights:** user ID 1 is no longer an admin by its ID alone (before, whoever registered first on a fresh
   install became admin). Migration 0041 gives an existing user 1 the `admin` permission, so existing installs keep
   their admin. On a new install create the admin with `usermgr -create -username <name> -email <mail> -admin`.
4. **Inbound peer connections:** the NNTP server allows at most 8 established connections per configured peer
   (`-peer-maxconns-in`, 0 = unlimited). Every open connection counts, also one that never sends a command. The
   peer setting `max_conns` limits outgoing connections only, as before.
5. **Long lines:** articles with a header or body line over 998 octets (the Path header excepted) are refused on
   intake in every mode and are not sent to peers.
6. `/logout` takes POST only; `/api/thread-tree` is removed.

## Changes since v0.6.35

### NNTP server
- Per-peer inbound connection limit `-peer-maxconns-in` (default 8).
- Lines over 998 octets refused on POST, IHAVE and TAKETHIS; such articles are skipped on output and by
  `nntp-transfer` (no requeue).
- Articles posted to more newsgroups than the crosspost limit are refused, and peers get the refusal remembered.
- `Approved:` is refused on POST; a web user muted by an admin cannot post over NNTP either.
- An article that fails to parse or whose message-id does not match is not remembered as rejected.

### NNTP client and fetcher
- Message-ID XHDR lines are capped at 4 KiB; a range that hits the cap pauses 10, 20, 40, 80, 160 s and is then
  skipped. Message-IDs from XHDR are validated again.
- Any greeting error aborts the connection; GROUP replies with an impossible range are refused; the COMPRESS line
  cap has a floor of 4 KiB.

### Web
- Admin rights come from the permission table only (see Upgrading).
- `X-Forwarded-For` with several header values is read correctly; email addresses up to 254 bytes; site post checks.
- Logout is POST-only; the session is renewed after a password change.
- Paging offsets are clamped; group names in URLs are escaped.
- Admin newsgroups: page size 50 to 5000 (remembered in a cookie), search paged in SQL.

### Database and tools
- bcrypt runs behind one semaphore of NumCPU slots.
- Cache size limits in bytes (512 MiB), LIKE patterns escaped in searches, References capped at 64 ids.
- `backup-importer` and `mbox-importer`: checked article numbers, valid group names only, absolute disc image paths.

### Build
- Go 1.27.5; go-sqlite3 v1.14.53, go-redis v9.24.1, golang.org/x modules updated.
