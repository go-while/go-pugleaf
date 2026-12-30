package database

import (
	"database/sql"
	"github.com/go-while/go-pugleaf/internal/history"
)

// Read both settings in one snapshot. A read failure must never select local files.
func HistoryRemote(db *sql.DB) (history.RemoteConfig, error) {
	var cfg history.RemoteConfig
	err := db.QueryRow(`SELECT coalesce((SELECT value FROM config WHERE key='HistoryServer'),''),
 coalesce((SELECT value FROM config WHERE key='HistoryPassword'),'')`).Scan(&cfg.Address, &cfg.Password)
	return cfg, err
}

func (db *Database) HistoryRemote() (history.RemoteConfig, error) {
	cfg, err := HistoryRemote(db.mainDB)
	if err == nil && cfg.Address != "" {
		cfg.RejectDays = db.HistoryRejectDays()
	}
	return cfg, err
}

// Require the password again when changing servers, so the old one cannot be forwarded.
func (db *Database) SetHistoryRemote(address, password string) error {
	if address == "" {
		password = ""
	}
	if err := (history.RemoteConfig{Address: address, Password: password}).Validate(); err != nil {
		return err
	}
	_, err := db.mainDB.Exec("INSERT OR REPLACE INTO config (key,value) VALUES ('HistoryServer',?),('HistoryPassword',?)", address, password)
	if db.ConfigCache != nil {
		db.ConfigCache.InvalidateCache()
	}
	return err
}
