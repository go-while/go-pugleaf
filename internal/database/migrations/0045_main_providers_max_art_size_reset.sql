-- go-pugleaf: providers.max_art_size 32768 was a preset nobody chose (the default providers and
-- the add form of /admin/providers until 2026-12-04). The fetcher skips every article over a
-- provider's limit and never comes back to it, so that preset silently loses articles. Rows with
-- exactly 32768 get 0 (no limit); every other value stays. A limit of 32768 that was meant has
-- to be set again on /admin/providers.
UPDATE providers SET max_art_size = 0 WHERE max_art_size = 32768;
