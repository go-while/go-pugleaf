-- go-pugleaf: per-peer standby (plan peer-fallback-feed). standby_for is the id of the peer this
-- peer stands in for (0 = none): while that primary's outgoing feed cannot connect, this peer's
-- feed sends the primary's queue (rows queued since the failure included) and finishes them on
-- the primary's id; when the primary connects again it stops. Editable on /admin/peers.
ALTER TABLE peers ADD COLUMN standby_for INTEGER NOT NULL DEFAULT 0;
