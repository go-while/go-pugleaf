package inpaths

import (
	"log"

	"github.com/go-while/go-pugleaf/internal/config"
)

// Enabled reports whether a process records inpaths: the -inpaths flag is set or the main DB
// setting config.CFG_KEY_INPATHS is "true". getValue reads a config value
// (database.GetConfigValue); a read error counts as off and is logged.
func Enabled(flag bool, getValue func(string) (string, error)) bool {
	if flag {
		return true
	}
	v, err := getValue(config.CFG_KEY_INPATHS)
	if err != nil {
		log.Printf("[INPATHS] reading setting %s: %v", config.CFG_KEY_INPATHS, err)
		return false
	}
	return v == "true"
}
