package web

import (
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/processor"
)

// SettingConfig defines configuration for each setting type
type SettingConfig struct {
	FormField    string
	ConfigKey    string
	Normalize    func(string) string // rewrites common typing slips before validation and storage
	Validator    func(string) error
	Processor    func(*WebServer, string) error
	SuccessMsg   func(string) string
	EmptyAllowed bool
}

// adminUpdateSettings handles all admin settings updates in a unified way
func (s *WebServer) adminUpdateSettings(c *Context) {
	if !s.requireAdminAuth(c) {
		return
	}

	session := s.getWebSession(c)

	// Get the setting type from form
	settingType := strings.TrimSpace(c.PostForm("setting"))
	if settingType == "" {
		session.SetError("No setting type specified")
		c.Redirect(http.StatusSeeOther, "/admin?tab=settings")
		return
	}

	if settingType == "history_server" {
		if err := s.DB.SetHistoryRemote(strings.TrimSpace(c.PostForm("history_server")), strings.TrimSpace(c.PostForm("history_password"))); err != nil {
			session.SetError("Could not save history settings. Use an HTTP or HTTPS address and enter the password.")
		} else {
			session.SetSuccess("History settings saved. Restart all programs to apply them.")
		}
		c.Redirect(http.StatusSeeOther, "/admin?tab=settings")
		return
	}
	// Define setting configurations
	settings := map[string]SettingConfig{
		config.FORM_FIELD_HOSTNAME: {
			FormField:    config.FORM_FIELD_HOSTNAME,
			ConfigKey:    config.CFG_KEY_HOSTNAME,
			Validator:    s.validateHostname,
			Processor:    s.processHostname,
			SuccessMsg:   func(value string) string { return "NNTP hostname set to: " + value },
			EmptyAllowed: false,
		},
		config.FORM_FIELD_WEBPOSTSIZE: {
			FormField:    config.FORM_FIELD_WEBPOSTSIZE,
			ConfigKey:    config.CFG_KEY_WEBPOSTSIZE,
			Validator:    s.validateWebPostSize,
			Processor:    nil, // Uses config key directly
			SuccessMsg:   func(value string) string { return "Web post article size limit set to: " + value + " bytes" },
			EmptyAllowed: false,
		},
		config.FORM_FIELD_MAXCROSSPOSTS: {
			FormField: config.FORM_FIELD_MAXCROSSPOSTS,
			ConfigKey: config.CFG_KEY_MAXCROSSPOSTS,
			Validator: s.validateMaxCrossPosts,
			Processor: nil, // Uses config key directly; every process reads it through the config cache
			SuccessMsg: func(value string) string {
				return "Maximum crossposts set to: " + value + " newsgroups per article (fetcher and NNTP server pick it up within 5 minutes)"
			},
			EmptyAllowed: false,
		},
		config.FORM_FIELD_PEERDATEMAXAGE: {
			FormField: config.FORM_FIELD_PEERDATEMAXAGE,
			ConfigKey: config.CFG_KEY_PEERDATEMAXAGE,
			Validator: s.validatePeerDateHours,
			Processor: nil, // Uses config key directly; the NNTP server reads it through the config cache
			SuccessMsg: func(value string) string {
				if value == "0" {
					return "Peer article age limit disabled (no past cutoff)"
				}
				return "Peer article age limit set to: " + value + " hours"
			},
			EmptyAllowed: false,
		},
		config.FORM_FIELD_PEERDATEMAXFUTURE: {
			FormField: config.FORM_FIELD_PEERDATEMAXFUTURE,
			ConfigKey: config.CFG_KEY_PEERDATEMAXFUTURE,
			Validator: s.validatePeerDateHours,
			Processor: nil, // Uses config key directly
			SuccessMsg: func(value string) string {
				if value == "0" {
					return "Peer article future limit disabled"
				}
				return "Peer article future limit set to: " + value + " hours"
			},
			EmptyAllowed: false,
		},
		config.FORM_FIELD_GROUPSEARCH_CACHE_SIZE: {
			FormField: config.FORM_FIELD_GROUPSEARCH_CACHE_SIZE,
			ConfigKey: config.CFG_KEY_GROUPSEARCH_CACHE_SIZE,
			Validator: s.validateGroupSearchCacheSize,
			Processor: nil, // Uses config key directly; applied to the cache at once below
			SuccessMsg: func(value string) string {
				if n, _ := strconv.Atoi(value); n == 0 {
					return "Group search cache disabled"
				}
				return "Group search cache set to: the last " + value + " searches"
			},
			EmptyAllowed: false,
		},
		config.FORM_FIELD_GROUPSEARCH_CACHE_TTL: {
			FormField: config.FORM_FIELD_GROUPSEARCH_CACHE_TTL,
			ConfigKey: config.CFG_KEY_GROUPSEARCH_CACHE_TTL,
			Validator: s.validateGroupSearchCacheTTL,
			Processor: nil, // Uses config key directly; applied to the cache at once below
			SuccessMsg: func(value string) string {
				return "Group search cache entries now expire after " + value + " minutes"
			},
			EmptyAllowed: false,
		},
		config.FORM_FIELD_ABUSEMAIL: {
			FormField:    config.FORM_FIELD_ABUSEMAIL,
			ConfigKey:    config.CFG_KEY_ABUSEMAIL,
			Validator:    s.validateEmail,
			Processor:    nil, // Uses config key directly
			SuccessMsg:   func(value string) string { return "Abuse email set to: " + value },
			EmptyAllowed: false,
		},
		config.FORM_FIELD_WEBLOCALNNTP: {
			FormField: config.FORM_FIELD_WEBLOCALNNTP,
			ConfigKey: config.CFG_KEY_WEBLOCALNNTP,
			Validator: nil, // No validation needed
			Processor: nil, // Uses config key directly
			SuccessMsg: func(value string) string {
				if value == "" {
					return "WebLocalNNTPServerAddrInfo cleared successfully"
				}
				return "WebLocalNNTPServerAddrInfo set to: " + value
			},
			EmptyAllowed: true,
		},
		config.FORM_FIELD_REVERSEPROXY: {
			FormField: config.FORM_FIELD_REVERSEPROXY,
			ConfigKey: config.CFG_KEY_REVERSEPROXY,
			Normalize: normalizeProxyList, // "127.0.0.1; ::1" is stored as "127.0.0.1, ::1"
			Validator: s.validateReverseProxyList,
			Processor: nil, // Uses config key directly
			SuccessMsg: func(value string) string {
				if value == "" {
					return "Ok. Reboot webserver now! Reverse proxy address reset to the default (loopback and private networks)"
				}
				return "Ok. Reboot webserver now! Reverse proxy address set to: " + value
			},
			EmptyAllowed: true,
		},
		config.FORM_FIELD_REVERSEPROXY_IPHEADER: {
			FormField: config.FORM_FIELD_REVERSEPROXY_IPHEADER,
			ConfigKey: config.CFG_KEY_REVERSEPROXY_IPHEADER,
			Validator: func(value string) error {
				switch value {
				case "", "X-Forwarded-For", "X-Real-IP":
					return nil
				}
				return fmt.Errorf("Invalid client IP header: use X-Forwarded-For or X-Real-IP (empty = X-Forwarded-For)")
			},
			Processor: nil, // Uses config key directly
			SuccessMsg: func(value string) string {
				if value == "" {
					return "Ok. Reboot webserver now! Client IP header reset to the default: X-Forwarded-For"
				}
				return "Ok. Reboot webserver now! Client IP header set to: " + value
			},
			EmptyAllowed: true,
		},
		config.FORM_FIELD_REGISTRATION: {
			FormField:    config.FORM_FIELD_REGISTRATION,
			ConfigKey:    config.CFG_KEY_REGISTRATION,
			Validator:    nil, // No validation needed
			Processor:    s.processRegistrationToggle,
			SuccessMsg:   func(value string) string { return value }, // Custom message handled in processor
			EmptyAllowed: true,                                       // Toggle doesn't need a value
		},
		config.FORM_FIELD_BLOCKBADBOTS: {
			FormField:    config.FORM_FIELD_BLOCKBADBOTS,
			ConfigKey:    config.CFG_KEY_BLOCKBADBOTS,
			Validator:    nil, // No validation needed
			Processor:    s.processBlockBadBotsToggle,
			SuccessMsg:   func(value string) string { return value }, // Custom message handled in processor
			EmptyAllowed: true,                                       // Toggle doesn't need a value
		},
		config.FORM_FIELD_BADBOTS: {
			FormField: config.FORM_FIELD_BADBOTS,
			ConfigKey: config.CFG_KEY_BADBOTS,
			Validator: nil,                    // Basic string validation
			Processor: s.processBadBotsUpdate, // Apply changes immediately
			SuccessMsg: func(value string) string {
				if value == "" {
					return "Bad bots list cleared (no patterns)"
				}
				return "Bad bots list updated and applied immediately: " + value
			},
			EmptyAllowed: true,
		},
		config.FORM_FIELD_BLOCKBADIPS: {
			FormField:    config.FORM_FIELD_BLOCKBADIPS,
			ConfigKey:    config.CFG_KEY_BLOCKBADIPS,
			Validator:    nil, // No validation needed
			Processor:    s.processBlockBadIPsToggle,
			SuccessMsg:   func(value string) string { return value }, // Custom message handled in processor
			EmptyAllowed: true,                                       // Toggle doesn't need a value
		},
		config.FORM_FIELD_BADIPS: {
			FormField: config.FORM_FIELD_BADIPS,
			ConfigKey: config.CFG_KEY_BADIPS,
			Normalize: func(v string) string { return strings.ReplaceAll(v, ";", ",") },
			Validator: s.validateCIDRList,    // Validate CIDR ranges
			Processor: s.processBadIPsUpdate, // Apply changes immediately
			SuccessMsg: func(value string) string {
				if value == "" {
					return "Bad IPs list cleared (using defaults)"
				}
				return "Bad IPs list updated: " + value
			},
			EmptyAllowed: true,
		},
		config.FORM_FIELD_PATHCLUSTER: {
			FormField: config.FORM_FIELD_PATHCLUSTER,
			ConfigKey: config.CFG_KEY_PATHCLUSTER,
			Validator: func(value string) error {
				if value != "" && !common.ValidPathIdentity(value) {
					return fmt.Errorf("Invalid Path cluster: one Path identity without '!', ',' or spaces (empty = off)")
				}
				return nil
			},
			Processor: nil, // Uses config key directly; intake reads it through the config cache
			SuccessMsg: func(value string) string {
				if value == "" {
					return "Path cluster cleared (off)"
				}
				return "Path cluster set to: " + value + " (intake picks it up within 5 minutes)"
			},
			EmptyAllowed: true,
		},
		config.FORM_FIELD_FROMSEARCH_PUBLIC: {
			FormField: config.FORM_FIELD_FROMSEARCH_PUBLIC,
			ConfigKey: config.CFG_KEY_FROMSEARCH_PUBLIC,
			Validator: func(value string) error {
				if value != "true" && value != "false" {
					return fmt.Errorf("Invalid From search access: true (public) or false (logged-in users only)")
				}
				return nil
			},
			Processor: nil, // Uses config key directly; the search reads it through the config cache
			SuccessMsg: func(value string) string {
				if value == "true" {
					return "From search is public"
				}
				return "From search is for logged-in users only"
			},
			EmptyAllowed: false,
		},
		config.FORM_FIELD_LAZY_THREADING: {
			FormField: config.FORM_FIELD_LAZY_THREADING,
			ConfigKey: config.CFG_KEY_LAZY_THREADING,
			Validator: func(value string) error {
				if value != "true" && value != "false" {
					return fmt.Errorf("Invalid lazy threading value: true (on) or false (off)")
				}
				return nil
			},
			Processor: nil, // Uses config key directly; each process reads it once at start
			SuccessMsg: func(value string) string {
				if value == "true" {
					return "Lazy threading on: applies after a restart of every process that writes articles"
				}
				return "Lazy threading off: applies after a restart of every process that writes articles"
			},
			EmptyAllowed: false,
		},
		config.FORM_FIELD_INPATHS: {
			FormField: config.FORM_FIELD_INPATHS,
			ConfigKey: config.CFG_KEY_INPATHS,
			Validator: func(value string) error {
				if value != "true" && value != "false" {
					return fmt.Errorf("Invalid inpaths setting: true (record) or false (off)")
				}
				return nil
			},
			Processor: nil, // Uses config key directly; nntp-server and nntp-fetcher read it at start
			SuccessMsg: func(value string) string {
				if value == "true" {
					return "Inpaths recording on (restart nntp-server and nntp-fetcher to apply)"
				}
				return "Inpaths recording off (restart nntp-server and nntp-fetcher to apply; -inpaths still turns it on)"
			},
			EmptyAllowed: false,
		},
		config.FORM_FIELD_API_ENABLED: {
			FormField:    config.FORM_FIELD_API_ENABLED,
			ConfigKey:    config.CFG_KEY_API_ENABLED,
			Validator:    nil, // No validation needed
			Processor:    s.processAPIEnabledToggle,
			SuccessMsg:   func(value string) string { return value }, // Custom message handled in processor
			EmptyAllowed: true,                                       // Toggle doesn't need a value
		},
	}

	// Get setting configuration
	cfg, exists := settings[settingType]
	if !exists {
		session.SetError("Unknown setting type: " + settingType)
		c.Redirect(http.StatusSeeOther, "/admin?tab=settings")
		return
	}

	// Get the value from form
	value := strings.TrimSpace(c.PostForm(cfg.FormField))
	if cfg.Normalize != nil {
		value = cfg.Normalize(value)
	}

	// Validate empty values
	if value == "" && !cfg.EmptyAllowed {
		switch settingType {
		case config.FORM_FIELD_WEBPOSTSIZE:
			session.SetError("Size cannot be empty")
		case config.FORM_FIELD_MAXCROSSPOSTS:
			session.SetError("Maximum crossposts cannot be empty")
		case config.FORM_FIELD_ABUSEMAIL:
			session.SetError("Abuse email cannot be empty")
		default:
			session.SetError("Value cannot be empty for " + settingType)
		}
		c.Redirect(http.StatusSeeOther, "/admin?tab=settings")
		return
	}

	// Run validator if provided
	if cfg.Validator != nil {
		if err := cfg.Validator(value); err != nil {
			session.SetError(err.Error())
			c.Redirect(http.StatusSeeOther, "/admin?tab=settings")
			return
		}
	}

	// Process the setting
	if settingType == config.FORM_FIELD_HOSTNAME || settingType == config.FORM_FIELD_REGISTRATION || settingType == config.FORM_FIELD_BLOCKBADBOTS || settingType == config.FORM_FIELD_BLOCKBADIPS || settingType == config.FORM_FIELD_API_ENABLED || settingType == config.FORM_FIELD_BADBOTS || settingType == config.FORM_FIELD_BADIPS {
		if err := cfg.Processor(s, value); err != nil {
			switch settingType {
			case config.FORM_FIELD_HOSTNAME:
				session.SetError("Failed to set hostname: " + err.Error())
			case config.FORM_FIELD_REGISTRATION:
				session.SetError("Failed to toggle registration: " + err.Error())
			case config.FORM_FIELD_BLOCKBADBOTS:
				session.SetError("Failed to toggle bot blocking: " + err.Error())
			case config.FORM_FIELD_BLOCKBADIPS:
				session.SetError("Failed to toggle IP blocking: " + err.Error())
			case config.FORM_FIELD_API_ENABLED:
				session.SetError("Failed to toggle API: " + err.Error())
			case config.FORM_FIELD_BADBOTS:
				session.SetError("Failed to update the bad bots list: " + err.Error())
			case config.FORM_FIELD_BADIPS:
				session.SetError("Failed to update the bad IPs list: " + err.Error())
			}
			c.Redirect(http.StatusSeeOther, "/admin?tab=settings")
			return
		}
	} else {
		// For other settings, use the config key directly
		if err := s.DB.SetConfigValue(cfg.ConfigKey, value); err != nil {
			switch settingType {
			case config.FORM_FIELD_WEBPOSTSIZE:
				session.SetError("Failed to save configuration: " + err.Error())
			case config.FORM_FIELD_ABUSEMAIL:
				session.SetError("Failed to set abuse email: " + err.Error())
			case config.FORM_FIELD_WEBLOCALNNTP:
				session.SetError("Failed to set WebLocalNNTPServerAddrInfo: " + err.Error())
			case config.FORM_FIELD_REVERSEPROXY:
				session.SetError("Failed to set reverse proxy address: " + err.Error())
			default:
				session.SetError("Failed to update setting: " + err.Error())
			}
			c.Redirect(http.StatusSeeOther, "/admin?tab=settings")
			return
		}
		if settingType == config.FORM_FIELD_WEBPOSTSIZE {
			s.setPostBodyCap(value) // validated above: 1 KiB..1 MiB
		}
		if settingType == config.FORM_FIELD_GROUPSEARCH_CACHE_SIZE || settingType == config.FORM_FIELD_GROUPSEARCH_CACHE_TTL {
			s.applyGroupSearchCacheSettings() // a smaller size drops the oldest entries now
		}
	}

	// Set success message
	if settingType == config.FORM_FIELD_REGISTRATION {
		// Get the new status to show the correct message
		currentStatus, _ := s.DB.GetConfigValue(config.CFG_KEY_REGISTRATION)
		if currentStatus == "true" {
			session.SetSuccess("Registration enabled")
		} else {
			session.SetSuccess("Registration disabled")
		}
	} else if settingType == config.FORM_FIELD_BLOCKBADBOTS {
		// Get the new status to show the correct message
		currentStatus, _ := s.DB.GetConfigValue(config.CFG_KEY_BLOCKBADBOTS)
		if currentStatus == "true" {
			session.SetSuccess("Bot blocking enabled.")
		} else {
			session.SetSuccess("Bot blocking disabled.")
		}
	} else if settingType == config.FORM_FIELD_BLOCKBADIPS {
		// Get the new status to show the correct message
		currentStatus, _ := s.DB.GetConfigValue(config.CFG_KEY_BLOCKBADIPS)
		if currentStatus == "true" {
			session.SetSuccess("IP blocking enabled.")
		} else {
			session.SetSuccess("IP blocking disabled.")
		}
	} else if settingType == config.FORM_FIELD_API_ENABLED {
		// Get the new status to show the correct message
		currentStatus, _ := s.DB.GetConfigValue(config.CFG_KEY_API_ENABLED)
		if currentStatus == "true" {
			session.SetSuccess("API enabled.")
		} else {
			session.SetSuccess("API disabled.")
		}
	} else {
		session.SetSuccess(cfg.SuccessMsg(value))
	}
	c.Redirect(http.StatusSeeOther, "/admin?tab=settings")
}

// Validation functions
func (s *WebServer) validateHostname(hostname string) error {
	if hostname == "" {
		return fmt.Errorf("NNTP hostname can not be empty!")
	}
	// Just validate format here, processor will handle database operations
	return nil
}

func (s *WebServer) validateWebPostSize(sizeStr string) error {
	size, err := strconv.Atoi(sizeStr)
	if err != nil {
		return fmt.Errorf("Invalid size format: must be a number")
	}

	if size < 1024 {
		return fmt.Errorf("Size must be at least 1024 bytes (1KB)")
	}

	if size > 1<<20 {
		return fmt.Errorf("Size must not exceed 1048576 bytes (1MB): a larger limit needs the webserver flag -webpostmaxsize")
	}

	return nil
}

// validateMaxCrossPosts accepts 1..config.MaxCrossPostsLimit (the stored value is
// normalized by strings.TrimSpace in adminUpdateSettings).
func (s *WebServer) validateMaxCrossPosts(value string) error {
	n, err := strconv.Atoi(value)
	if err != nil {
		return fmt.Errorf("Invalid maximum crossposts: must be a number")
	}
	if n < 1 || n > config.MaxCrossPostsLimit {
		return fmt.Errorf("Maximum crossposts must be between 1 and %d", config.MaxCrossPostsLimit)
	}
	return nil
}

// validatePeerDateHours accepts 0..config.PeerDateHoursLimit hours for the two peer Date
// limits (0 = the limit is off, like INN without artcutoff / DATE_FUZZ).
func (s *WebServer) validatePeerDateHours(value string) error {
	n, err := strconv.Atoi(value)
	if err != nil {
		return fmt.Errorf("Invalid limit: must be a number of hours (0 = off)")
	}
	if n < 0 || n > config.PeerDateHoursLimit {
		return fmt.Errorf("Date limit must be between 0 (off) and %d hours", config.PeerDateHoursLimit)
	}
	return nil
}

// validateReverseProxyList refuses a trusted-proxy list with any entry that is not an IP or
// CIDR (the value is already normalized). Empty means the default private ranges, "off" none.
func (s *WebServer) validateReverseProxyList(value string) error {
	if _, _, err := parseTrustedProxyList(splitProxyList(value)); err != nil {
		return fmt.Errorf("Reverse proxy list not saved: %v (use comma-separated IPs or CIDRs, or only off)", err)
	}
	return nil
}

// validateGroupSearchCacheSize accepts 0 (off)..config.GroupSearchCacheSizeLimit searches.
func (s *WebServer) validateGroupSearchCacheSize(value string) error {
	n, err := strconv.Atoi(value)
	if err != nil || n < 0 || n > config.GroupSearchCacheSizeLimit {
		return fmt.Errorf("Group search cache size must be a number between 0 (off) and %d", config.GroupSearchCacheSizeLimit)
	}
	return nil
}

// validateGroupSearchCacheTTL accepts config.GroupSearchCacheTTLMinLimit..MaxLimit minutes.
func (s *WebServer) validateGroupSearchCacheTTL(value string) error {
	n, err := strconv.Atoi(value)
	if err != nil || n < config.GroupSearchCacheTTLMinLimit || n > config.GroupSearchCacheTTLMaxLimit {
		return fmt.Errorf("Group search cache time must be a number of minutes between %d and %d", config.GroupSearchCacheTTLMinLimit, config.GroupSearchCacheTTLMaxLimit)
	}
	return nil
}

func (s *WebServer) validateEmail(email string) error {
	emailRegex := regexp.MustCompile(`^[a-zA-Z0-9._%+-]+@[a-zA-Z0-9.-]+\.[a-zA-Z]{2,}$`)
	if !emailRegex.MatchString(email) {
		return fmt.Errorf("Invalid email format for abuse email")
	}
	return nil
}

// Processor functions
func (s *WebServer) processHostname(server *WebServer, hostname string) error {
	return processor.SetHostname(hostname, server.DB)
}

// switchOff reports whether a settings switch goes off. The page sends the wanted state, so an old
// page cannot undo what another admin changed meanwhile; any other value flips the stored state.
func switchOff(wanted, stored string) bool {
	return wanted == "false" || (wanted != "true" && stored == "true")
}

func (s *WebServer) processRegistrationToggle(server *WebServer, value string) error {
	// Get current registration status
	currentStatus, err := server.DB.GetConfigValue(config.CFG_KEY_REGISTRATION)
	if err != nil {
		// Default to false if not set
		currentStatus = "false"
	}

	// Toggle the status
	var newStatus string
	if switchOff(value, currentStatus) {
		newStatus = "false"
	} else {
		newStatus = "true"
	}

	// Update the configuration
	err = server.DB.SetConfigValue(config.CFG_KEY_REGISTRATION, newStatus)
	if err != nil {
		return fmt.Errorf("failed to toggle registration: %v", err)
	}

	return nil
}

func (s *WebServer) processBlockBadBotsToggle(server *WebServer, value string) error {
	// Get current bot blocking status
	currentStatus, err := server.DB.GetConfigValue(config.CFG_KEY_BLOCKBADBOTS)
	if err != nil {
		return fmt.Errorf("failed to get current BlockBadBots config: %v", err)
	}

	// Toggle the status
	var newStatus string
	blockEnabled := false
	if switchOff(value, currentStatus) {
		newStatus = "false"
		blockEnabled = false
	} else {
		newStatus = "true"
		blockEnabled = true
	}

	// Update the configuration in database
	err = server.DB.SetConfigValue(config.CFG_KEY_BLOCKBADBOTS, newStatus)
	if err != nil {
		return fmt.Errorf("failed to toggle bot blocking: %v", err)
	}

	// Get current bad bots list and apply changes using UpdateBadBots
	badBotsStr, _ := server.DB.GetConfigValue(config.CFG_KEY_BADBOTS)
	config.UpdateBadBots(badBotsStr, blockEnabled)

	return nil
}

// processBlockBadIPsToggle handles the IP blocking toggle
func (s *WebServer) processBlockBadIPsToggle(server *WebServer, value string) error {
	// Get current IP blocking status
	currentStatus, err := server.DB.GetConfigValue(config.CFG_KEY_BLOCKBADIPS)
	if err != nil {
		return fmt.Errorf("failed to get current BlockBadIPs config: %v", err)
	}

	// Toggle the status
	var newStatus string
	blockEnabled := false
	if switchOff(value, currentStatus) {
		newStatus = "false"
		blockEnabled = false
	} else {
		newStatus = "true"
		blockEnabled = true
	}

	// Update the configuration in database
	err = server.DB.SetConfigValue(config.CFG_KEY_BLOCKBADIPS, newStatus)
	if err != nil {
		return fmt.Errorf("failed to toggle IP blocking: %v", err)
	}

	// Get current bad IPs list and apply changes using UpdateBadIPs
	badIPsStr, _ := server.DB.GetConfigValue(config.CFG_KEY_BADIPS)
	config.UpdateBadIPs(badIPsStr, blockEnabled)

	return nil
}

// processAPIEnabledToggle handles the API enabled toggle
func (s *WebServer) processAPIEnabledToggle(server *WebServer, value string) error {
	// Get current API enabled status
	currentStatus, err := server.DB.GetConfigValue(config.CFG_KEY_API_ENABLED)
	if err != nil {
		return fmt.Errorf("failed to get current APIEnabled config: %v", err)
	}

	// Toggle the status
	var newStatus string
	if switchOff(value, currentStatus) {
		newStatus = "false"
	} else {
		newStatus = "true"
	}

	// Update the configuration
	err = server.DB.SetConfigValue(config.CFG_KEY_API_ENABLED, newStatus)
	if err != nil {
		return fmt.Errorf("failed to toggle API: %v", err)
	}

	return nil
}

// validateCIDRList validates a comma-separated list of CIDR ranges
func (s *WebServer) validateCIDRList(value string) error {
	if value == "" {
		return nil // Empty is allowed
	}

	// Parse comma-separated list
	for _, cidr := range strings.Split(value, ",") {
		trimmed := strings.TrimSpace(cidr)
		if trimmed == "" {
			continue // Skip empty entries
		}

		// Validate CIDR format
		_, _, err := net.ParseCIDR(trimmed)
		if err != nil {
			// Try parsing as single IP address
			ip := net.ParseIP(trimmed)
			if ip == nil {
				return fmt.Errorf("invalid IP address or CIDR range: %s", trimmed)
			}
		}
	}

	return nil
}

// processBadBotsUpdate updates bad bots configuration and applies it immediately
func (s *WebServer) processBadBotsUpdate(server *WebServer, value string) error {
	// Get current BlockBadBots setting
	blockBadBotsStr, err := server.DB.GetConfigValue(config.CFG_KEY_BLOCKBADBOTS)
	if err != nil {
		return fmt.Errorf("failed to get BlockBadBots config: %v", err)
	}
	blockEnabled := (blockBadBotsStr == "true")

	// Update database first
	err = server.DB.SetConfigValue(config.CFG_KEY_BADBOTS, value)
	if err != nil {
		return fmt.Errorf("failed to update BadBots config: %v", err)
	}

	// Apply changes immediately to global variables
	config.UpdateBadBots(value, blockEnabled)

	return nil
}

// processBadIPsUpdate updates bad IPs configuration and applies it immediately
func (s *WebServer) processBadIPsUpdate(server *WebServer, value string) error {
	// Get current BlockBadIPs setting
	blockBadIPsStr, err := server.DB.GetConfigValue(config.CFG_KEY_BLOCKBADIPS)
	if err != nil {
		return fmt.Errorf("failed to get BlockBadIPs config: %v", err)
	}
	blockEnabled := (blockBadIPsStr == "true")

	// Update database first
	err = server.DB.SetConfigValue(config.CFG_KEY_BADIPS, value)
	if err != nil {
		return fmt.Errorf("failed to update BadIPs config: %v", err)
	}

	// Apply changes immediately to global variables
	err = config.UpdateBadIPs(value, blockEnabled)
	if err != nil {
		return fmt.Errorf("failed to apply IP config changes: %v", err)
	}

	return nil
}
