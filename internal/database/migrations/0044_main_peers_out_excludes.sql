-- go-pugleaf: per-peer outgoing Path excludes (INN newsfeeds "sitename/exclude,exclude"):
-- a comma list of Path identities; an article whose Path names one of them is not queued for
-- the peer. Empty = none. Editable on /admin/peers.
ALTER TABLE peers ADD COLUMN out_excludes TEXT NOT NULL DEFAULT '';
