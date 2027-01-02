package database

import (
	"database/sql"
	"errors"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/config"
)

// GetConfigValue retrieves a configuration value using the cache layer
func (db *Database) GetConfigValue(key string) (string, error) {
	if db.ConfigCache != nil {
		return db.ConfigCache.GetConfigValue(key)
	}
	// Fallback to direct query if cache is not initialized
	return db.getConfigValueDirect(key)
}

// getConfigValueDirect retrieves a configuration value directly from the database
func (db *Database) getConfigValueDirect(key string) (string, error) {
	var value string
	err := RetryableQueryRowScan(db.mainDB, "SELECT value FROM config WHERE key = ?", []interface{}{key}, &value)
	if err != nil {
		if err == sql.ErrNoRows {
			return "", nil // Return empty string for missing keys
		}
		return "", err
	}
	return value, nil
}

// SetConfigValue sets or updates a configuration value using the cache layer
func (db *Database) SetConfigValue(key, value string) error {
	if db.ConfigCache != nil {
		return db.ConfigCache.SetConfigValue(key, value)
	}
	// Fallback to direct update if cache is not initialized
	return db.setConfigValueDirect(key, value)
}

// setConfigValueDirect sets or updates a configuration value directly in the database
func (db *Database) setConfigValueDirect(key, value string) error {
	_, err := RetryableExec(db.mainDB, `
		INSERT OR REPLACE INTO config (key, value)
		VALUES (?, ?)
	`, key, value)
	return err
}

// GetConfigBool retrieves a boolean configuration value
func (db *Database) GetConfigBool(key string) (bool, error) {
	value, err := db.GetConfigValue(key)
	if err != nil {
		return false, err
	}
	return value == "true", nil
}

// SetConfigBool sets a boolean configuration value
func (db *Database) SetConfigBool(key string, value bool) error {
	var stringValue string
	if value {
		stringValue = "true"
	} else {
		stringValue = "false"
	}
	return db.SetConfigValue(key, stringValue)
}

// IsRegistrationEnabled checks if user registration is enabled
func (db *Database) IsRegistrationEnabled() (bool, error) {
	// Default to true if no setting exists
	value, err := db.GetConfigValue("registration_enabled")
	if err != nil {
		return false, err
	}
	if value == "" {
		return true, nil // Default to enabled
	}
	return value == "true", nil
}

// CFG_KEY_COPYXREFMODE is the main DB config key of copy/xref mode ("true" = on, absent = off):
// intake keeps the received Xref in the stored header block and nntp-transfer sends it on
// unchanged (docs/copy-xref-mode.md). It is set only while no newsgroup holds articles and is
// never cleared.
const CFG_KEY_COPYXREFMODE = "CopyXrefMode"

// ErrCopyXrefModeNotFresh refuses EnableCopyXrefMode while a newsgroup holds articles.
var ErrCopyXrefModeNotFresh = errors.New("copy/xref mode can only be enabled while no newsgroup holds articles")

// query_CopyXrefModeUsedGroup finds a newsgroup that holds articles by the main DB counters
// (no group DB is opened).
const query_CopyXrefModeUsedGroup = `SELECT 1 FROM newsgroups WHERE message_count > 0 OR last_article > 0`

// CopyXrefModeAllowed reports whether EnableCopyXrefMode would accept now: no newsgroup has
// message_count > 0 or last_article > 0 (0 newsgroups, or only empty ones).
func (db *Database) CopyXrefModeAllowed() (bool, error) {
	var one int
	err := RetryableQueryRowScan(db.mainDB, query_CopyXrefModeUsedGroup+" LIMIT 1", nil, &one)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	return false, err
}

// IsCopyXrefMode reports whether copy/xref mode is on. It reads the main DB directly, not the
// config cache: the tools read it once at start.
func (db *Database) IsCopyXrefMode() (bool, error) {
	v, err := db.getConfigValueDirect(CFG_KEY_COPYXREFMODE)
	if err != nil {
		return false, err
	}
	return v == "true", nil
}

// EnableCopyXrefMode turns copy/xref mode on. One statement checks the rule of
// CopyXrefModeAllowed (no newsgroup holds articles, by the main DB counters) and sets the key
// (check and write in one statement); otherwise it returns
// ErrCopyXrefModeNotFresh, unless the mode is already on (then it is a no-op). Nothing clears
// the key.
func (db *Database) EnableCopyXrefMode() error {
	res, err := RetryableExec(db.mainDB, `
		INSERT OR REPLACE INTO config (key, value)
		SELECT ?, 'true' WHERE NOT EXISTS (`+query_CopyXrefModeUsedGroup+`)
	`, CFG_KEY_COPYXREFMODE)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		on, err := db.IsCopyXrefMode()
		if err != nil {
			return err
		}
		if !on {
			return ErrCopyXrefModeNotFresh
		}
	}
	if db.ConfigCache != nil {
		db.ConfigCache.InvalidateCache()
	}
	return nil
}

// MaxCrossPosts returns the config key MaxCrossPosts: the most newsgroups one article may be
// filed into (1..config.MaxCrossPostsLimit). A missing, invalid or out-of-range value reads as
// config.DefaultMaxCrossPosts. The read goes through the config cache, so it is cheap enough
// for every article.
func (db *Database) MaxCrossPosts() int {
	v, err := db.GetConfigValue(config.CFG_KEY_MAXCROSSPOSTS)
	if err != nil {
		log.Printf("Database: Failed to read %s, using %d: %v", config.CFG_KEY_MAXCROSSPOSTS, config.DefaultMaxCrossPosts, err)
		return config.DefaultMaxCrossPosts
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 1 || n > config.MaxCrossPostsLimit {
		return config.DefaultMaxCrossPosts
	}
	return n
}

// PeerDateMaxAge returns the admin setting PeerArticleMaxAgeHours as a duration: how old the
// Date (or Injection-Date) of an article a peer feeds us may be before intake refuses it
// (INN artcutoff). 0 means no past cutoff; a missing, invalid, negative or out-of-range
// value reads as config.DefaultPeerDateMaxAgeHours. The read goes through the config cache,
// so it is cheap enough for every article.
func (db *Database) PeerDateMaxAge() time.Duration {
	return db.peerDateLimit(config.CFG_KEY_PEERDATEMAXAGE, config.DefaultPeerDateMaxAgeHours)
}

// PeerDateMaxFuture returns the admin setting PeerArticleMaxFutureHours as a duration: how
// far a peer's article may lie in the future (INN DATE_FUZZ). 0 means no future limit; a
// missing, invalid, negative or out-of-range value reads as
// config.DefaultPeerDateMaxFutureHours.
func (db *Database) PeerDateMaxFuture() time.Duration {
	return db.peerDateLimit(config.CFG_KEY_PEERDATEMAXFUTURE, config.DefaultPeerDateMaxFutureHours)
}

// peerDateLimit reads one of the two peer Date limits (hours) and returns it as a duration.
// A nil database (tests without a main DB) reads as the default.
func (db *Database) peerDateLimit(key string, def int) time.Duration {
	if db == nil {
		return time.Duration(def) * time.Hour
	}
	v, err := db.GetConfigValue(key)
	if err != nil {
		log.Printf("Database: Failed to read %s, using %d: %v", key, def, err)
		return time.Duration(def) * time.Hour
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 || n > config.PeerDateHoursLimit {
		return time.Duration(def) * time.Hour
	}
	return time.Duration(n) * time.Hour
}

// PathCluster returns the admin setting PathCluster (INN inn.conf pathcluster): the Path
// identity intake writes left of ours ("<cluster>!<identity>!"), "" = off. A value that is
// not one Path element reads as off. A nil database or one without a main DB (tests) reads
// as "". The read goes through the config cache, so it is cheap enough for every article.
func (db *Database) PathCluster() string {
	if db == nil || (db.ConfigCache == nil && db.mainDB == nil) {
		return ""
	}
	v, err := db.GetConfigValue(config.CFG_KEY_PATHCLUSTER)
	if err != nil {
		log.Printf("Database: Failed to read %s, using none: %v", config.CFG_KEY_PATHCLUSTER, err)
		return ""
	}
	if v = strings.TrimSpace(v); !common.ValidPathIdentity(v) {
		return ""
	}
	return v
}

// Bounds of the setting "Article Size Limit" (config WebPostMaxArticleSize). The admin page
// stores at most 1 MiB; more needs the webserver flag -webpostmaxsize.
const (
	MinArticleSizeLimit int64 = 1000
	MaxArticleSizeLimit int64 = 16 << 20
	// MinFeedSizeLimit is what nntp-server accepts at least: a smaller setting limits only web posts.
	MinFeedSizeLimit int64 = 262144
)

// ArticleSizeLimit returns the limit of nntp-server in bytes when it runs without -maxartsize:
// the admin setting "Article Size Limit" (config WebPostMaxArticleSize), at least
// MinFeedSizeLimit. ok is false when the setting is missing, unreadable or out of range.
func (db *Database) ArticleSizeLimit() (int64, bool) {
	v, err := db.GetConfigValue(config.CFG_KEY_WEBPOSTSIZE)
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil || n < MinArticleSizeLimit || n > MaxArticleSizeLimit {
		return 0, false
	}
	return max(n, MinFeedSizeLimit), true
}
