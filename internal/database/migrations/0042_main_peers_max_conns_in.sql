-- go-pugleaf: per-peer limit of the inbound connections a peer may hold at once (0 = unlimited).
-- nntp-server counts every established connection of the peer (matched by address before the
-- greeting, or by its peer login at AUTHINFO PASS) and refuses one over the limit with 400.
-- It replaces the nntp-server flag -peer-maxconns-in (default 8); max_conns stays the limit of
-- our outgoing connections to the peer. Editable on /admin/peers.
ALTER TABLE peers ADD COLUMN max_conns_in INTEGER NOT NULL DEFAULT 8;
