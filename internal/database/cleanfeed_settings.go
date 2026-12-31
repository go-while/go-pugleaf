package database

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"

	"github.com/go-while/go-cleanfeed-ng"
	"github.com/go-while/go-pugleaf/internal/config"
)

const cleanfeedSettingsKey = "cleanfeed_settings"
const cleanfeedRevisionKey = "cleanfeed_settings_revision"

var ErrCleanfeedSettingsConflict = errors.New("Cleanfeed settings changed since this form was opened. Reload the tab before saving.")

type CleanfeedSettings struct {
	Revision      string `json:"-"`
	LegacyWarning string `json:"-"`
	Enabled       map[string]bool
	Policy        cleanfeed.Config
	Lists         map[string]string
}

func (settings CleanfeedSettings) build() (*cleanfeed.Filter, error) {
	cfg, err := cleanfeed.ApplyLists(settings.Policy, settings.Lists)
	if err != nil {
		return nil, err
	}
	return cleanfeed.New(cfg)
}

func cleanfeedRevision(raw string) string {
	digest := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(digest[:])
}

func (db *Database) readCleanfeedSetting(key string) (string, error) {
	var raw string
	err := RetryableQueryRowScan(db.mainDB, "SELECT value FROM config WHERE key = ?", []interface{}{key}, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return raw, err
}

// CleanfeedSettings returns the saved configuration or seeds the editor from
// the legacy intake switches, the library defaults, and any local rule files.
func (db *Database) CleanfeedSettings() (CleanfeedSettings, error) {
	raw, err := db.readCleanfeedSetting(cleanfeedSettingsKey)
	if err != nil {
		return CleanfeedSettings{}, err
	}
	if raw != "" {
		return decodeCleanfeedSettings(raw)
	}

	settings := CleanfeedSettings{
		Enabled: make(map[string]bool),
		Policy:  cleanfeed.DefaultConfig(),
	}
	settings.Lists, err = cleanfeed.ReadLists(db.cleanfeedListDir())
	if err != nil {
		settings.LegacyWarning = err.Error()
	}
	patterns := append([]string(nil), settings.Policy.BinaryGroupPatterns...)
	if site := settings.Lists["binary_groups"]; site != "" {
		patterns = append(patterns, site)
	}
	settings.Lists["binary_groups"] = strings.Join(patterns, "\n")
	settings.Policy.BinaryGroupPatterns = nil
	for _, key := range [...]string{config.CleanfeedNNTP, config.CleanfeedWeb, config.CleanfeedImporter, config.CleanfeedFetcher} {
		value, err := db.readCleanfeedSetting(key)
		if err != nil {
			return CleanfeedSettings{}, err
		}
		settings.Enabled[key] = value == "true"
	}
	return settings, nil
}

func (db *Database) cleanfeedListDir() string {
	return filepath.Join(db.GetDataDir(), "cfg", "cleanfeed")
}

func decodeCleanfeedSettings(raw string) (CleanfeedSettings, error) {
	var settings CleanfeedSettings
	err := json.Unmarshal([]byte(raw), &settings)
	settings.Revision = cleanfeedRevision(raw)
	return settings, err
}

// Validate checks the full policy and all rule lists.
func (settings CleanfeedSettings) Validate() error {
	_, err := settings.build()
	return err
}

// SaveCleanfeedSettings validates the entire configuration before updating it.
// A stale form cannot overwrite another administrator's changes.
func (db *Database) SaveCleanfeedSettings(settings CleanfeedSettings) error {
	if err := settings.Validate(); err != nil {
		return err
	}
	data, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	raw := string(data)
	return RetryableTransactionExec(db.mainDB, func(tx *sql.Tx) error {
		var current string
		err := tx.QueryRow("SELECT value FROM config WHERE key = ?", cleanfeedRevisionKey).Scan(&current)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if current != settings.Revision {
			return ErrCleanfeedSettingsConflict
		}
		_, err = tx.Exec("INSERT OR REPLACE INTO config (key, value) VALUES (?, ?), (?, ?)",
			cleanfeedSettingsKey, raw, cleanfeedRevisionKey, cleanfeedRevision(raw))
		return err
	})
}
