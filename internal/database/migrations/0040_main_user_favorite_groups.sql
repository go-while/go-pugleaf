-- go-pugleaf: favorite newsgroups of web users (plan web-redesign)
--   user_favorite_groups  one row per user and favorite group; position orders the sidebar list
--                         (0..n-1, renumbered by every write; not UNIQUE so a write can renumber
--                         in place). Rows go with their user or newsgroup (ON DELETE CASCADE).
-- Guests keep their favorites in the browser (localStorage); this table holds logged-in users only.

CREATE TABLE IF NOT EXISTS user_favorite_groups (
    user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    newsgroup_id INTEGER NOT NULL REFERENCES newsgroups(id) ON DELETE CASCADE,
    position INTEGER NOT NULL,
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (user_id, newsgroup_id)
) WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_user_favorite_groups_order ON user_favorite_groups(user_id, position);
CREATE INDEX IF NOT EXISTS idx_user_favorite_groups_newsgroup ON user_favorite_groups(newsgroup_id);
