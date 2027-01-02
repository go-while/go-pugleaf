package web

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
)

// countEnabledAPITokens counts how many API tokens are enabled
func (s *WebServer) countEnabledAPITokens(tokens []*database.APIToken) (count int64) {
	for _, token := range tokens {
		if token.IsEnabled {
			count++
		}
	}
	return
}

// adminCreateAPIToken handles API token creation from admin form
func (s *WebServer) adminCreateAPIToken(c *Context) {
	if !s.requireAdminAuth(c) {
		return
	}

	session := s.getWebSession(c)

	// Get form data
	ownerName := strings.TrimSpace(c.PostForm("owner_name"))
	ownerIDStr := strings.TrimSpace(c.PostForm("owner_id"))
	expiresAtStr := strings.TrimSpace(c.PostForm("expires_at"))

	// Validate required fields
	if ownerName == "" {
		session.SetError("Owner name is required")
		c.Redirect(http.StatusSeeOther, "/admin?tab=apitokens")
		return
	}

	// Parse owner ID (optional)
	var ownerID int64
	if ownerIDStr != "" {
		var err error
		ownerID, err = strconv.ParseInt(ownerIDStr, 10, 64)
		if err != nil {
			session.SetError("Invalid owner ID")
			c.Redirect(http.StatusSeeOther, "/admin?tab=apitokens")
			return
		}
	}

	// Parse expiration date (optional): the form sends date and time, a date alone is midnight; UTC
	var expiresAt *time.Time
	if expiresAtStr != "" {
		parsedTime, err := time.Parse("2006-01-02T15:04", expiresAtStr)
		if err != nil {
			parsedTime, err = time.Parse("2006-01-02", expiresAtStr)
		}
		if err != nil {
			session.SetError("Invalid expiration date format (use YYYY-MM-DD or YYYY-MM-DDTHH:MM)")
			c.Redirect(http.StatusSeeOther, "/admin?tab=apitokens")
			return
		}
		expiresAt = &parsedTime
	}

	// Create API token
	token, plainToken, err := s.DB.CreateAPIToken(ownerName, ownerID, expiresAt)
	if err != nil {
		session.SetError("Failed to create API token")
		c.Redirect(http.StatusSeeOther, "/admin?tab=apitokens")
		return
	}

	// A new token is stored enabled; nobody has seen it yet, so switching it off here is in time
	if c.PostForm("enabled") != "on" {
		if err := s.DB.DisableAPIToken(int(token.ID)); err != nil {
			session.SetError("API token created, but it could not be disabled")
			c.Redirect(http.StatusSeeOther, "/admin?tab=apitokens")
			return
		}
	}

	// Store the plain token in session flash for one-time display
	session.SetSuccess("API token created successfully. Token: " + plainToken + " - Save this token securely - it will not be shown again!")
	c.Redirect(http.StatusSeeOther, "/admin?tab=apitokens")
}

// adminToggleAPIToken handles enabling/disabling API tokens
func (s *WebServer) adminToggleAPIToken(c *Context) {
	if !s.requireAdminAuth(c) {
		return
	}

	session := s.getWebSession(c)

	// Get form data
	idStr := strings.TrimSpace(c.PostForm("id"))
	action := strings.TrimSpace(c.PostForm("action"))

	if idStr == "" || (action != "enable" && action != "disable") {
		session.SetError("Invalid token ID or action")
		c.Redirect(http.StatusSeeOther, "/admin?tab=apitokens")
		return
	}

	// Parse ID
	id, err := strconv.Atoi(idStr)
	if err != nil {
		session.SetError("Invalid token ID")
		c.Redirect(http.StatusSeeOther, "/admin?tab=apitokens")
		return
	}

	// Perform action
	if action == "enable" {
		err = s.DB.EnableAPIToken(id)
	} else {
		err = s.DB.DisableAPIToken(id)
	}

	if err != nil {
		session.SetError("Failed to " + action + " API token")
		c.Redirect(http.StatusSeeOther, "/admin?tab=apitokens")
		return
	}

	session.SetSuccess("API token " + action + "d successfully")
	c.Redirect(http.StatusSeeOther, "/admin?tab=apitokens")
}

// adminDeleteAPIToken handles API token deletion
func (s *WebServer) adminDeleteAPIToken(c *Context) {
	if !s.requireAdminAuth(c) {
		return
	}

	session := s.getWebSession(c)

	// Get token ID
	idStr := strings.TrimSpace(c.PostForm("id"))
	if idStr == "" {
		session.SetError("Invalid token ID")
		c.Redirect(http.StatusSeeOther, "/admin?tab=apitokens")
		return
	}

	id, err := strconv.Atoi(idStr)
	if err != nil {
		session.SetError("Invalid token ID")
		c.Redirect(http.StatusSeeOther, "/admin?tab=apitokens")
		return
	}

	// Delete token
	err = s.DB.DeleteAPIToken(id)
	if err != nil {
		session.SetError("Failed to delete API token")
		c.Redirect(http.StatusSeeOther, "/admin?tab=apitokens")
		return
	}

	session.SetSuccess("API token deleted successfully")
	c.Redirect(http.StatusSeeOther, "/admin?tab=apitokens")
}
