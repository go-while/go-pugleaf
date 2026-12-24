# go-pugleaf v0.6.38

The inbound per-peer connection limit of v0.6.37 is now a setting of each peer on the admin peers page instead of
the command-line flag `-peer-maxconns-in`. One database migration (0042, main database).

## Upgrading

1. **Remove `-peer-maxconns-in` from the nntp-server command line** (systemd unit, screen or script) if you added it
   for v0.6.37: the flag is gone and nntp-server refuses to start with it.
2. **Stop the services, install the new binaries, start again.** Migration 0042 adds `max_conns_in` to the peers
   table; every existing peer gets 8, the old default.

## Changes since v0.6.37

- Admin peers page: "Max connections in" (0..64, 0 = unlimited, default 8) in the peer form. Every established
  connection from the peer counts, also one that never sends a command. The existing field is now labelled
  "Max connections out" and still limits outgoing connections only. A change applies without a restart (logins at
  once, address-matched peers within 30 seconds).
