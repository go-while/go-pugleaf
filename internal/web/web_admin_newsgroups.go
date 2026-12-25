package web

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

// buildNewsgroupAdminRedirectURL builds a redirect URL preserving search and pagination state.
// The values are query-encoded, so '&' or '#' in a search term stay part of it (A-web-16).
func buildNewsgroupAdminRedirectURL(c *Context) string {
	redirectURL := "/admin?tab=newsgroups"
	q := url.Values{}
	if search := c.PostForm("search"); search != "" {
		q.Set("search", search)
	}
	if searchDesc := c.PostForm("search_description"); searchDesc == "on" {
		q.Set("search_description", "on")
	}
	if page := c.PostForm("ng_page"); page != "" {
		q.Set("ng_page", page)
	}
	if len(q) > 0 {
		redirectURL += "&" + q.Encode()
	}
	return redirectURL
}

// adminNewsgroupExists reports whether name has a row in the main newsgroups table.
// It returns an error only for a failed lookup, not for an unknown name.
func (s *WebServer) adminNewsgroupExists(name string) (*models.Newsgroup, bool, error) {
	ng, err := s.DB.MainDBGetNewsgroup(name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return ng, true, nil
}

// validAdminNewsgroupStatus reports whether status is one the admin forms accept:
// y, m, n, j, x or a redirect "=group" (the rules of adminUpdateNewsgroup).
func validAdminNewsgroupStatus(status string) bool {
	switch status {
	case "y", "m", "n", "j", "x":
		return true
	}
	return strings.HasPrefix(status, "=")
}

// adminCreateNewsgroup handles newsgroup creation
func (s *WebServer) adminCreateNewsgroup(c *Context) {
	if !s.requireAdminAuth(c) {
		return
	}

	session := s.getWebSession(c)

	// Get form data
	name := strings.TrimSpace(c.PostForm("name"))
	description := strings.TrimSpace(c.PostForm("description"))
	expiryDaysStr := strings.TrimSpace(c.PostForm("expiry_days"))
	maxArticlesStr := strings.TrimSpace(c.PostForm("max_articles"))
	maxArtSizeStr := strings.TrimSpace(c.PostForm("max_art_size"))
	activeStr := c.PostForm("active")
	status := strings.TrimSpace(c.PostForm("status"))

	// Validate input
	if name == "" {
		session.SetError("Newsgroup name is required")
		c.Redirect(http.StatusSeeOther, "/admin?tab=newsgroups")
		return
	}
	if !common.ValidGroupNameSyntax(name) {
		session.SetError("Invalid newsgroup name: use dot-separated components of letters, digits, '+', '-' and '_'")
		c.Redirect(http.StatusSeeOther, "/admin?tab=newsgroups")
		return
	}

	// Validate status like adminUpdateNewsgroup. A blank status is "y" (posting allowed):
	// NNTP intake drops every article for a group with an empty status.
	if status == "" {
		status = "y"
	}
	if !validAdminNewsgroupStatus(status) {
		session.SetError("Invalid status value. Must be y, m, n, j, x, or =group.name")
		c.Redirect(http.StatusSeeOther, "/admin?tab=newsgroups")
		return
	}

	// Parse expiry days
	var err error
	expiryDays := 0
	if expiryDaysStr != "" {
		expiryDays, err = strconv.Atoi(expiryDaysStr)
		if err != nil || expiryDays < 0 {
			session.SetError("Invalid expiry days")
			c.Redirect(http.StatusSeeOther, "/admin?tab=newsgroups")
			return
		}
	}

	// Parse max articles
	maxArticles := 0
	if maxArticlesStr != "" {
		maxArticles, err = strconv.Atoi(maxArticlesStr)
		if err != nil || maxArticles < 0 {
			session.SetError("Invalid max articles")
			c.Redirect(http.StatusSeeOther, "/admin?tab=newsgroups")
			return
		}
	}

	// Parse max art size
	maxArtSize := 0
	if maxArtSizeStr != "" {
		maxArtSize, err = strconv.Atoi(maxArtSizeStr)
		if err != nil || maxArtSize < 0 {
			session.SetError("Invalid max article size")
			c.Redirect(http.StatusSeeOther, "/admin?tab=newsgroups")
			return
		}
	}

	// Parse active status
	active := activeStr == "on" || activeStr == "true"

	// Check if newsgroup already exists; only "no row" means the name is free.
	_, exists, err := s.adminNewsgroupExists(name)
	if err != nil {
		log.Printf("[WEB]: adminCreateNewsgroup: MainDBGetNewsgroup(%s): %v", name, err)
		session.SetError("Failed to check newsgroup '" + name + "'")
		c.Redirect(http.StatusSeeOther, "/admin?tab=newsgroups")
		return
	}
	if exists {
		session.SetError("Newsgroup already exists")
		c.Redirect(http.StatusSeeOther, "/admin?tab=newsgroups")
		return
	}

	// Create newsgroup
	newsgroup := &models.Newsgroup{
		Name:         name,
		Description:  description,
		Active:       active,
		ExpiryDays:   expiryDays,
		MaxArticles:  maxArticles,
		MaxArtSize:   maxArtSize,
		Status:       status,
		LastArticle:  0,
		MessageCount: 0,
		CreatedAt:    time.Now(),
		// Note: UpdatedAt will be set only when articles are processed via batch
	}

	err = s.DB.InsertNewsgroup(newsgroup)
	if err != nil {
		log.Printf("[WEB]: adminCreateNewsgroup: InsertNewsgroup(%s): %v", name, err)
		session.SetError("Failed to create newsgroup")
		c.Redirect(http.StatusSeeOther, "/admin?tab=newsgroups")
		return
	}

	s.groupSearch.invalidate() // /groups?q= shows the change at once, not after the snapshot TTL
	session.SetSuccess("Newsgroup created successfully")
	c.Redirect(http.StatusSeeOther, "/admin?tab=newsgroups")
}

// adminUpdateNewsgroup handles newsgroup updates
func (s *WebServer) adminUpdateNewsgroup(c *Context) {
	if !s.requireAdminAuth(c) {
		return
	}

	session := s.getWebSession(c)

	// Get form data
	var err error
	name := strings.TrimSpace(c.PostForm("name"))
	description := strings.TrimSpace(c.PostForm("description"))
	expiryDaysStr := strings.TrimSpace(c.PostForm("expiry_days"))
	maxArticlesStr := strings.TrimSpace(c.PostForm("max_articles"))
	maxArtSizeStr := strings.TrimSpace(c.PostForm("max_art_size"))
	activeStr := c.PostForm("active")
	status := strings.TrimSpace(c.PostForm("status"))

	// Validate input
	if name == "" {
		session.SetError("Newsgroup name is required")
		c.Redirect(http.StatusSeeOther, "/admin?tab=newsgroups")
		return
	}

	// Validate status field
	if status != "" {
		validStatuses := []string{"y", "m", "n", "j", "x"}
		isValid := false
		for _, validStatus := range validStatuses {
			if status == validStatus {
				isValid = true
				break
			}
		}
		// Check if it's a redirect status (starts with =)
		if !isValid && !strings.HasPrefix(status, "=") {
			session.SetError("Invalid status value. Must be y, m, n, j, x, or =group.name")
			c.Redirect(http.StatusSeeOther, "/admin?tab=newsgroups")
			return
		}
	}

	// Expiry days, max articles and max art size take the limits of the bulk settings
	// (0 to MaxInt32, blank = 0), so a value a bulk change stored can be edited (issues.md #26).
	expiryDays, _, err := adminBulkParseCount(expiryDaysStr)
	if err != nil {
		session.SetError("Invalid expiry days")
		c.Redirect(http.StatusSeeOther, "/admin?tab=newsgroups")
		return
	}
	maxArticles, _, err := adminBulkParseCount(maxArticlesStr)
	if err != nil {
		session.SetError("Invalid max articles")
		c.Redirect(http.StatusSeeOther, "/admin?tab=newsgroups")
		return
	}
	maxArtSize, _, err := adminBulkParseCount(maxArtSizeStr)
	if err != nil {
		session.SetError("Invalid max article size")
		c.Redirect(http.StatusSeeOther, "/admin?tab=newsgroups")
		return
	}

	// Parse active status
	active := activeStr == "on" || activeStr == "true"

	// The UPDATEs below match by name and succeed on zero rows: check the group first.
	_, exists, err := s.adminNewsgroupExists(name)
	if err != nil {
		log.Printf("[WEB]: adminUpdateNewsgroup: MainDBGetNewsgroup(%s): %v", name, err)
		session.SetError("Failed to look up newsgroup '" + name + "'")
		c.Redirect(http.StatusSeeOther, buildNewsgroupAdminRedirectURL(c))
		return
	}
	if !exists {
		session.SetError("Newsgroup not found: " + name)
		c.Redirect(http.StatusSeeOther, buildNewsgroupAdminRedirectURL(c))
		return
	}

	// /groups?q= shows the change at once, not after the snapshot TTL, also a partial one when a
	// later write fails.
	defer s.groupSearch.invalidate()

	// The form sends the values the page showed as orig_*: only a field the admin changed is
	// written, so an old page does not restore values changed meanwhile.
	changed := func(field, value string) bool {
		orig, sent := c.GetPostForm("orig_" + field)
		return !sent || strings.TrimSpace(orig) != value
	}

	// Update newsgroup fields
	if changed("description", description) {
		err = s.DB.UpdateNewsgroupDescription(name, description)
	}
	if err != nil {
		session.SetError("Failed to update newsgroup description")
		c.Redirect(http.StatusSeeOther, "/admin?tab=newsgroups")
		return
	}

	if changed("expiry_days", expiryDaysStr) {
		err = s.DB.UpdateNewsgroupExpiry(name, expiryDays)
	}
	if err != nil {
		session.SetError("Failed to update newsgroup expiry")
		c.Redirect(http.StatusSeeOther, "/admin?tab=newsgroups")
		return
	}

	if changed("max_articles", maxArticlesStr) {
		err = s.DB.UpdateNewsgroupMaxArticles(name, maxArticles)
	}
	if err != nil {
		session.SetError("Failed to update newsgroup max articles")
		c.Redirect(http.StatusSeeOther, "/admin?tab=newsgroups")
		return
	}

	if changed("max_art_size", maxArtSizeStr) {
		err = s.DB.UpdateNewsgroupMaxArtSize(name, maxArtSize)
	}
	if err != nil {
		session.SetError("Failed to update newsgroup max article size")
		c.Redirect(http.StatusSeeOther, "/admin?tab=newsgroups")
		return
	}

	if changed("active", strconv.FormatBool(active)) {
		err = s.DB.UpdateNewsgroupActive(name, active)
	}
	if err != nil {
		session.SetError("Failed to update newsgroup status")
		c.Redirect(http.StatusSeeOther, "/admin?tab=newsgroups")
		return
	}

	// Update status if provided
	if status != "" && changed("status", status) {
		err = s.DB.UpdateNewsgroupStatus(name, status)
		if err != nil {
			session.SetError("Failed to update newsgroup NNTP status")
			c.Redirect(http.StatusSeeOther, "/admin?tab=newsgroups")
			return
		}
	}

	session.SetSuccess("Newsgroup updated successfully")
	c.Redirect(http.StatusSeeOther, buildNewsgroupAdminRedirectURL(c))
}

// forgetDeletedGroups takes deleted groups out of the group search and the From search filters.
func (s *WebServer) forgetDeletedGroups(names ...string) {
	s.groupSearch.invalidate() // /groups?q= shows the change at once, not after the snapshot TTL
	if b := s.authorBloom.Load(); b != nil {
		b.Remove(names...)
	}
}

// adminDeleteNewsgroup handles newsgroup deletion
func (s *WebServer) adminDeleteNewsgroup(c *Context) {
	if !s.requireAdminAuth(c) {
		return
	}

	session := s.getWebSession(c)

	// Get newsgroup name
	name := strings.TrimSpace(c.PostForm("name"))
	if name == "" {
		session.SetError("Invalid newsgroup name")
		c.Redirect(http.StatusSeeOther, "/admin?tab=newsgroups")
		return
	}

	// Delete newsgroup. DeleteNewsgroup only deletes an inactive group, so a nil error does
	// not mean a row went away - report success only when one did (B3).
	deleted, err := s.DB.DeleteNewsgroup(name)
	if deleted {
		s.forgetDeletedGroups(name)
	}
	if err != nil {
		session.SetError("Failed to delete newsgroup: " + err.Error())
		c.Redirect(http.StatusSeeOther, "/admin?tab=newsgroups")
		return
	}
	if !deleted {
		// Two causes reach this branch: the group is still active, or there is no row with
		// that name at all (a double submit, or a stale admin page). Advising a deactivation
		// for a group that is already gone is misleading, so name the cause when the id
		// lookup can tell them apart, and stay vague when it cannot (E10a).
		msg := "Newsgroup '" + name + "' was not deleted: it must exist and be deactivated first"
		if _, idErr := s.DB.GetNewsgroupID(name); errors.Is(idErr, sql.ErrNoRows) {
			msg = "Newsgroup '" + name + "' was not deleted: no newsgroup with that name exists"
		} else if idErr != nil {
			// Keep the vague wording, but do not swallow the reason: without this an
			// operator debugging the message has nothing to go on.
			log.Printf("[WEB]: adminDeleteNewsgroup: GetNewsgroupID(%s): %v", name, idErr)
		}
		session.SetError(msg)
		c.Redirect(http.StatusSeeOther, buildNewsgroupAdminRedirectURL(c))
		return
	}

	session.SetSuccess("Newsgroup deleted successfully. " + recreateHint)
	c.Redirect(http.StatusSeeOther, buildNewsgroupAdminRedirectURL(c))
}

// recreateHint follows every message about deleted groups.
const recreateHint = "Wait 10 minutes before you create a deleted group again: a running NNTP server or fetcher may still have its old files open."

// adminAssignNewsgroupSection handles section assignment for newsgroups
func (s *WebServer) adminAssignNewsgroupSection(c *Context) {
	if !s.requireAdminAuth(c) {
		return
	}

	session := s.getWebSession(c)

	newsgroupName := strings.TrimSpace(c.PostForm("newsgroup_name"))
	sectionIDStr := strings.TrimSpace(c.PostForm("section_id"))

	// Validate inputs
	if newsgroupName == "" {
		session.SetError("Newsgroup name is required")
		c.Redirect(http.StatusSeeOther, "/admin?tab=newsgroups")
		return
	}

	// Parse section ID (0 means unassign)
	sectionID, err := strconv.Atoi(sectionIDStr)
	if err != nil {
		session.SetError("Invalid section ID")
		c.Redirect(http.StatusSeeOther, "/admin?tab=newsgroups")
		return
	}

	// Every earlier assignment is replaced in one transaction: a failed insert (a section
	// deleted meanwhile, a stale form) keeps them. An assignment needs an existing group (no
	// orphan section_groups rows); unassigning (section 0) does not, so stale rows of a
	// deleted group can still be removed.
	if err := s.DB.ReplaceNewsgroupSection(newsgroupName, sectionID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			session.SetError("Newsgroup not found: " + newsgroupName)
		} else {
			log.Printf("[WEB]: adminAssignNewsgroupSection(%s, section %d): %v", newsgroupName, sectionID, err)
			session.SetError("Failed to assign newsgroup to section")
		}
		c.Redirect(http.StatusSeeOther, buildNewsgroupAdminRedirectURL(c))
		return
	}
	if sectionID == 0 {
		session.SetSuccess("Newsgroup unassigned from section")
	} else {
		session.SetSuccess("Newsgroup assigned to section successfully")
	}
	c.Redirect(http.StatusSeeOther, buildNewsgroupAdminRedirectURL(c))
}

// wantedState returns the state a switch form asks for in its field "active": an old page cannot
// undo a change made meanwhile. Without the field the stored state is flipped.
func wantedState(c *Context, stored bool) bool {
	if want := c.PostForm("active"); want != "" {
		return want == "true"
	}
	return !stored
}

// adminToggleNewsgroup handles toggling the active status of a newsgroup
func (s *WebServer) adminToggleNewsgroup(c *Context) {
	if !s.requireAdminAuth(c) {
		return
	}

	session := s.getWebSession(c)

	// Get newsgroup name from form
	name := strings.TrimSpace(c.PostForm("name"))
	if name == "" {
		session.SetError("Newsgroup name is required")
		c.Redirect(http.StatusSeeOther, "/admin?tab=newsgroups")
		return
	}

	// Get current newsgroup to check its current status
	newsgroup, err := s.DB.MainDBGetNewsgroup(name)
	if err != nil {
		session.SetError("Newsgroup not found")
		c.Redirect(http.StatusSeeOther, "/admin?tab=newsgroups")
		return
	}

	newActiveStatus := wantedState(c, newsgroup.Active)

	// Update the newsgroup active status
	err = s.DB.UpdateNewsgroupActive(name, newActiveStatus)
	if err != nil {
		session.SetError("Failed to toggle newsgroup status")
		c.Redirect(http.StatusSeeOther, "/admin?tab=newsgroups")
		return
	}

	// Set success message based on new status
	statusText := "activated"
	if !newActiveStatus {
		statusText = "deactivated"
	}
	s.groupSearch.invalidate() // /groups?q= shows the change at once, not after the snapshot TTL
	session.SetSuccess("Newsgroup '" + name + "' has been " + statusText)
	c.Redirect(http.StatusSeeOther, buildNewsgroupAdminRedirectURL(c))
}

// adminBulkEnableNewsgroups handles bulk enabling of newsgroups
func (s *WebServer) adminBulkEnableNewsgroups(c *Context) {
	s.handleBulkNewsgroupAction(c, true, "enable")
}

// adminBulkDisableNewsgroups handles bulk disabling of newsgroups
func (s *WebServer) adminBulkDisableNewsgroups(c *Context) {
	s.handleBulkNewsgroupAction(c, false, "disable")
}

// adminBulkDeleteNewsgroups handles bulk deletion of inactive newsgroups
func (s *WebServer) adminBulkDeleteNewsgroups(c *Context) {
	if !s.requireAdminAuth(c) {
		return
	}

	session := s.getWebSession(c)

	// Get newsgroup names from form array
	newsgroups := c.PostFormArray("newsgroups")
	if len(newsgroups) == 0 {
		session.SetError("No newsgroups selected for deletion")
		c.Redirect(http.StatusSeeOther, buildNewsgroupAdminRedirectURL(c))
		return
	}

	// Bulk delete newsgroups (only inactive ones will be deleted)
	rowsAffected, err := s.DB.BulkDeleteNewsgroups(newsgroups)
	if rowsAffected > 0 {
		s.forgetDeletedGroups(newsgroups...) // one that stays gets its filter back with the next update
	}
	if err != nil {
		session.SetError("Failed to delete newsgroups: " + err.Error())
		c.Redirect(http.StatusSeeOther, buildNewsgroupAdminRedirectURL(c))
		return
	}

	// Set success message
	if rowsAffected == 0 {
		session.SetError("No newsgroups were deleted. Only inactive newsgroups can be deleted.")
	} else {
		session.SetSuccess(fmt.Sprintf("Successfully deleted %d newsgroups. %s", rowsAffected, recreateHint))
	}
	c.Redirect(http.StatusSeeOther, buildNewsgroupAdminRedirectURL(c))
}

// handleBulkNewsgroupAction is a helper function for bulk enable/disable operations
func (s *WebServer) handleBulkNewsgroupAction(c *Context, activeStatus bool, actionName string) {
	if !s.requireAdminAuth(c) {
		return
	}

	session := s.getWebSession(c)

	// Get newsgroup names from form array
	newsgroups := c.PostFormArray("newsgroups")
	if len(newsgroups) == 0 {
		session.SetError("No newsgroups selected for " + actionName)
		c.Redirect(http.StatusSeeOther, buildNewsgroupAdminRedirectURL(c))
		return
	}

	// Bulk update newsgroups
	rowsAffected, err := s.DB.BulkUpdateNewsgroupActive(newsgroups, activeStatus)
	if err != nil {
		session.SetError("Failed to " + actionName + " newsgroups: " + err.Error())
		c.Redirect(http.StatusSeeOther, buildNewsgroupAdminRedirectURL(c))
		return
	}

	// Set success message
	actionPastTense := "enabled"
	if !activeStatus {
		actionPastTense = "disabled"
	}
	s.groupSearch.invalidate() // /groups?q= shows the change at once, not after the snapshot TTL
	session.SetSuccess(fmt.Sprintf("Successfully %s %d newsgroups", actionPastTense, rowsAffected))
	c.Redirect(http.StatusSeeOther, buildNewsgroupAdminRedirectURL(c))
}

// adminBulkSettingsMaxNames bounds the selection of one bulk settings POST: the largest page
// of the newsgroups tab (adminNewsgroupPageSizes), so "Select All" on any page fits.
const adminBulkSettingsMaxNames = 5000

// adminBulkSelectedNames trims the selected newsgroup names and drops empty ones and
// duplicates, keeping the order of their first appearance.
func adminBulkSelectedNames(raw []string) []string {
	seen := make(map[string]struct{}, len(raw))
	names := make([]string, 0, len(raw))
	for _, name := range raw {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	return names
}

// adminBulkParseCount parses one optional number of the bulk settings form. Blank means
// "leave unchanged" (set false); otherwise it must be a whole number from 0 to MaxInt32.
func adminBulkParseCount(raw string) (value int, set bool, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false, nil
	}
	n, err := strconv.ParseInt(raw, 10, 32)
	if err != nil {
		return 0, false, err
	}
	if n < 0 {
		return 0, false, fmt.Errorf("negative value %d", n)
	}
	return int(n), true, nil
}

// adminBulkNewsgroupSettings sets expiry days, max articles, posting status and max article
// size of the selected newsgroups in one transaction. A blank field stays unchanged; only
// the selected groups and the given columns are written.
func (s *WebServer) adminBulkNewsgroupSettings(c *Context) {
	if !s.requireAdminAuth(c) {
		return
	}

	session := s.getWebSession(c)
	redirectURL := buildNewsgroupAdminRedirectURL(c)
	fail := func(msg string) {
		session.SetError(msg)
		c.Redirect(http.StatusSeeOther, redirectURL)
	}

	names := adminBulkSelectedNames(c.PostFormArray("newsgroups"))
	if len(names) == 0 {
		fail("No newsgroups selected for the settings change")
		return
	}
	if len(names) > adminBulkSettingsMaxNames {
		fail(fmt.Sprintf("Too many newsgroups selected: %d, at most %d at once", len(names), adminBulkSettingsMaxNames))
		return
	}

	var settings database.NewsgroupBulkSettings
	var changed []string
	parseCount := func(field, label string, dst **int) bool {
		v, set, err := adminBulkParseCount(c.PostForm(field))
		if err != nil {
			fail(fmt.Sprintf("Invalid %s: use a whole number from 0 to %d, or leave it blank to keep the current values", label, math.MaxInt32))
			return false
		}
		if set {
			*dst = &v
			changed = append(changed, fmt.Sprintf("%s = %d", label, v))
		}
		return true
	}
	if !parseCount("expiry_days", "expiry days", &settings.ExpiryDays) ||
		!parseCount("max_articles", "max articles", &settings.MaxArticles) {
		return
	}
	switch status := strings.TrimSpace(c.PostForm("status")); status {
	case "":
	case "y", "m", "n":
		settings.Status = &status
		changed = append(changed, "posting status = "+status)
	default:
		fail("Invalid posting status: use y, m or n, or leave it unchanged")
		return
	}
	if !parseCount("max_art_size", "max article size", &settings.MaxArtSize) {
		return
	}
	if len(changed) == 0 {
		fail("Nothing to change: fill in at least one setting")
		return
	}

	n, err := s.DB.BulkUpdateNewsgroupSettings(names, settings)
	if err != nil {
		log.Printf("[WEB]: adminBulkNewsgroupSettings: BulkUpdateNewsgroupSettings(%d newsgroups): %v", len(names), err)
		fail("Failed to update the settings of the selected newsgroups")
		return
	}
	if n == 0 {
		fail("No newsgroups were updated: none of the selected newsgroups exist")
		return
	}
	log.Printf("[WEB]: admin bulk settings: %s for %d of %d selected newsgroups", strings.Join(changed, ", "), n, len(names))
	msg := fmt.Sprintf("Set %s for %d newsgroups", strings.Join(changed, ", "), n)
	if missing := len(names) - n; missing > 0 {
		msg += fmt.Sprintf(" (%d of the selected newsgroups do not exist)", missing)
	}
	session.SetSuccess(msg)
	c.Redirect(http.StatusSeeOther, redirectURL)
}

// adminMigrateNewsgroupActivity handles migrating activity timestamp for a specific newsgroup
func (s *WebServer) adminMigrateNewsgroupActivity(c *Context) {
	if !s.requireAdminAuth(c) {
		return
	}

	session := s.getWebSession(c)

	// Get newsgroup name from form
	name := strings.TrimSpace(c.PostForm("newsgroup_name"))
	if name == "" {
		session.SetError("Newsgroup name is required")
		c.Redirect(http.StatusSeeOther, "/admin?tab=newsgroups")
		return
	}

	// Check if newsgroup exists
	newsgroup, err := s.DB.MainDBGetNewsgroup(name)
	if err != nil {
		session.SetError("Newsgroup not found: " + name)
		c.Redirect(http.StatusSeeOther, buildNewsgroupAdminRedirectURL(c))
		return
	}

	// Get the group database for this newsgroup
	groupDB, err := s.DB.GetGroupDB(name)
	if err != nil {
		session.SetError("Failed to access newsgroup database: " + err.Error())
		c.Redirect(http.StatusSeeOther, buildNewsgroupAdminRedirectURL(c))
		return
	}

	// Query the latest article date from visible articles only
	var latestDate sql.NullString
	err = database.RetryableQueryRowScan(groupDB.DB, "SELECT MAX(date_sent) FROM articles WHERE hide = 0", nil, &latestDate)
	groupDB.Return() // Always return the database connection

	if err != nil {
		session.SetError("Failed to query latest article for " + name + ": " + err.Error())
		c.Redirect(http.StatusSeeOther, buildNewsgroupAdminRedirectURL(c))
		return
	}

	// Update newsgroup timestamp if we found a latest date
	if latestDate.Valid {
		_, err = database.RetryableExec(s.DB.GetMainDB(), "UPDATE newsgroups SET updated_at = ? WHERE id = ?", latestDate.String, newsgroup.ID)
		if err != nil {
			session.SetError("Failed to update newsgroup activity timestamp: " + err.Error())
			c.Redirect(http.StatusSeeOther, buildNewsgroupAdminRedirectURL(c))
			return
		}
		session.SetSuccess("Successfully updated activity timestamp for newsgroup: " + name)
	} else {
		session.SetError("No visible articles found in newsgroup: " + name)
	}

	c.Redirect(http.StatusSeeOther, buildNewsgroupAdminRedirectURL(c))
}

// adminFixThreadActivity handles fixing thread activity timestamps for a specific newsgroup
func (s *WebServer) adminFixThreadActivity(c *Context) {
	if !s.requireAdminAuth(c) {
		return
	}

	session := s.getWebSession(c)

	// Get newsgroup name from form
	name := strings.TrimSpace(c.PostForm("newsgroup_name"))
	if name == "" {
		session.SetError("Newsgroup name is required")
		c.Redirect(http.StatusSeeOther, "/admin?tab=newsgroups")
		return
	}

	// Check if newsgroup exists
	_, err := s.DB.MainDBGetNewsgroup(name)
	if err != nil {
		session.SetError("Newsgroup not found: " + name)
		c.Redirect(http.StatusSeeOther, buildNewsgroupAdminRedirectURL(c))
		return
	}

	// Call the fix thread activity function (same logic as cmd/fix-thread-activity)
	if err := s.fixGroupThreadActivity(name); err != nil {
		session.SetError("Failed to fix thread activity for " + name + ": " + err.Error())
		c.Redirect(http.StatusSeeOther, buildNewsgroupAdminRedirectURL(c))
		return
	}

	session.SetSuccess("Successfully fixed thread activity timestamps for newsgroup: " + name)
	c.Redirect(http.StatusSeeOther, buildNewsgroupAdminRedirectURL(c))
}

const query_fixGroupThreadActivity1 = "SELECT thread_root, child_articles, last_activity FROM thread_cache"
const query_fixGroupThreadActivity2 = "SELECT date_sent FROM articles WHERE article_num = ? AND hide = 0"
const query_fixGroupThreadActivity3 = "UPDATE thread_cache SET last_activity = ? WHERE thread_root = ?"

// fixGroupThreadActivity implements the same logic as cmd/fix-thread-activity for a single group
func (s *WebServer) fixGroupThreadActivity(groupName string) error {
	groupDB, err := s.DB.GetGroupDB(groupName)
	if err != nil {
		return fmt.Errorf("failed to get group DB: %w", err)
	}
	defer groupDB.Return()
	updated, err := s.fixThreadActivityInDB(groupDB, groupName)
	if updated > 0 {
		log.Printf("[WEB]: fix thread activity '%s': %d thread(s) updated", groupName, updated)
	}
	return err
}

// fixThreadActivityInDB sets the last_activity of every thread of an open group database to the
// newest visible article of the thread and returns how many threads changed (FTA; the global job
// of the CFG tab calls it for every group).
func (s *WebServer) fixThreadActivityInDB(groupDB *database.GroupDB, groupName string) (int, error) {
	rows, err := database.RetryableQuery(groupDB.DB, query_fixGroupThreadActivity1)
	if err != nil {
		return 0, fmt.Errorf("failed to query thread cache: %w", err)
	}
	defer rows.Close()

	type threadInfo struct {
		root          int64
		childArticles string
		lastActivity  time.Time
	}
	updatedCount := 0
	for rows.Next() {
		var thread threadInfo
		var lastActivityStr sql.NullString
		if err := rows.Scan(&thread.root, &thread.childArticles, &lastActivityStr); err != nil {
			return updatedCount, fmt.Errorf("failed to scan thread in '%s': %w", groupName, err)
		}
		if lastActivityStr.Valid {
			// Try SQLite format first, then RFC3339 format (same as recover-db/main.go)
			if parsed, err := time.Parse(time.RFC3339, lastActivityStr.String); err == nil {
				thread.lastActivity = parsed
			} else if parsed, err := time.Parse("2006-01-02 15:04:05", lastActivityStr.String); err == nil {
				thread.lastActivity = parsed
			}
		} else {
			log.Printf("Thread %d in '%s': last_activity is NULL", thread.root, groupName)
		}
		// Build list of all articles in this thread
		articleNums := []int64{thread.root}
		if thread.childArticles != "" {
			parts := strings.Split(thread.childArticles, ",")
			for _, part := range parts {
				part = strings.TrimSpace(part)
				if part != "" {
					if num, err := strconv.ParseInt(part, 10, 64); err == nil {
						articleNums = append(articleNums, num)
					}
				}
			}
		}

		// Find the actual maximum date_sent among all articles in this thread
		maxDate := time.Time{}
		found := false

		for _, articleNum := range articleNums {
			// Debug logging for specific article in de.admin.mail
			//if groupName == "de.admin.mail" && articleNum == 1598 {
			//	log.Printf("DEBUG: Processing article %d in newsgroup %s, thread %d", articleNum, groupName, thread.root)
			//}

			var dateSent time.Time
			var dateStr sql.NullString
			err := database.RetryableQueryRowScan(groupDB.DB, query_fixGroupThreadActivity2, []interface{}{articleNum}, &dateStr)

			if err != nil || !dateStr.Valid {
				continue
			}

			//if groupName == "de.admin.mail" && articleNum == 1598 {
			//	log.Printf("DEBUG: Article %d in %s - Raw date_sent string: '%s'", articleNum, groupName, dateStr.String)
			//}

			// Try SQLite format first, then RFC3339 format (same as recover-db/main.go)
			var parseErr error
			dateSent, parseErr = time.Parse("2006-01-02 15:04:05", dateStr.String)
			if parseErr != nil {
				// Try RFC3339 format as fallback
				dateSent, parseErr = time.Parse(time.RFC3339, dateStr.String)
				if parseErr != nil {
					//if groupName == "de.admin.mail" && articleNum == 1598 {
					//	log.Printf("DEBUG: Article %d in %s - Failed to parse date_sent '%s' with both SQLite and RFC3339 formats: %v", articleNum, groupName, dateStr.String, parseErr)
					//}
					continue
				} else {
					//if groupName == "de.admin.mail" && articleNum == 1598 {
					//	log.Printf("DEBUG: Article %d in %s - Parsed date_sent with RFC3339 format: %v", articleNum, groupName, dateSent)
					//}
				}
			} else {
				//if groupName == "de.admin.mail" && articleNum == 1598 {
				//	log.Printf("DEBUG: Article %d in %s - Parsed date_sent with SQLite format: %v", articleNum, groupName, dateSent)
				//}
			}

			if !found || dateSent.After(maxDate) {
				maxDate = dateSent
				found = true
				//if groupName == "de.admin.mail" && articleNum == 1598 {
				//	log.Printf("DEBUG: Article %d in %s - Set as new maxDate: %v", articleNum, groupName, maxDate)
				//}
			}
		}

		// Update thread cache if we found a valid date
		if found && !maxDate.Equal(thread.lastActivity) {
			// Format as UTC string to avoid timezone encoding issues
			utcTimeStr := maxDate.UTC().Format("2006-01-02 15:04:05")

			_, err := database.RetryableExec(groupDB.DB, query_fixGroupThreadActivity3, utcTimeStr, thread.root)

			if err != nil {
				log.Print("Failed to update thread activity for thread ", thread.root, ": ", err)
				continue // Skip threads that fail to update
			}
			updatedCount++
		}
	}

	if err := rows.Err(); err != nil {
		return updatedCount, fmt.Errorf("error iterating threads: %w", err)
	}

	return updatedCount, nil
}

// adminHideFuturePosts handles hiding future-dated posts for a specific newsgroup using the spam system
func (s *WebServer) adminHideFuturePosts(c *Context) {
	if !s.requireAdminAuth(c) {
		return
	}

	session := s.getWebSession(c)

	// Get newsgroup name from form
	name := strings.TrimSpace(c.PostForm("newsgroup_name"))
	if name == "" {
		session.SetError("Newsgroup name is required")
		c.Redirect(http.StatusSeeOther, "/admin?tab=newsgroups")
		return
	}

	// Check if newsgroup exists
	_, err := s.DB.MainDBGetNewsgroup(name)
	if err != nil {
		session.SetError("Newsgroup not found: " + name)
		c.Redirect(http.StatusSeeOther, buildNewsgroupAdminRedirectURL(c))
		return
	}

	// Calculate the cutoff time (current time + 48 hours)
	cutoffTime := time.Now().Add(48 * time.Hour)

	// Get the group database for this newsgroup
	groupDB, err := s.DB.GetGroupDB(name)
	if err != nil {
		session.SetError("Failed to access newsgroup database: " + err.Error())
		c.Redirect(http.StatusSeeOther, buildNewsgroupAdminRedirectURL(c))
		return
	}

	// Find articles that are posted more than 48 hours in the future and not already hidden
	futureArticles, err := adminQueryFutureArticles(groupDB, name, cutoffTime)
	groupDB.Return()
	if err != nil {
		session.SetError("Failed to query future articles: " + err.Error())
		c.Redirect(http.StatusSeeOther, buildNewsgroupAdminRedirectURL(c))
		return
	}

	if len(futureArticles) == 0 {
		session.SetSuccess("No future-dated articles found in newsgroup: " + name)
		c.Redirect(http.StatusSeeOther, buildNewsgroupAdminRedirectURL(c))
		return
	}

	// Process each future article using the proper spam increment system
	processedCount := 0
	for _, articleNum := range futureArticles {
		// Use the proper spam increment function which:
		// 1. Increments spam counter (spam = spam + 1)
		// 2. Adds entry to main spam table for admin tracking
		// 3. Handles proper error logging
		if err := s.DB.IncrementArticleSpam(name, articleNum); err != nil {
			continue // Skip articles that fail spam increment
		}

		// Also set the hide flag for these future-dated articles
		groupDB, err := s.DB.GetGroupDB(name)
		if err != nil {
			continue // Skip if can't get DB connection
		}
		_, err = database.RetryableExec(groupDB.DB, "UPDATE articles SET hide = 1 WHERE article_num = ?", articleNum)
		groupDB.Return()

		if err != nil {
			continue // Skip articles that fail hide update
		}

		processedCount++
	}

	if processedCount > 0 {
		session.SetSuccess(fmt.Sprintf("Successfully processed %d future-dated articles in newsgroup %s. Articles marked as spam and hidden, now visible in spam management.", processedCount, name))
	} else {
		session.SetError("Failed to process any future-dated articles in newsgroup: " + name)
	}

	c.Redirect(http.StatusSeeOther, buildNewsgroupAdminRedirectURL(c))
}

// adminQueryFutureArticles returns the numbers of the visible articles of groupDB dated after
// cutoff. The rows are closed before it returns, so the caller can Return groupDB afterwards.
func adminQueryFutureArticles(groupDB *database.GroupDB, name string, cutoff time.Time) ([]int64, error) {
	rows, err := database.RetryableQuery(groupDB.DB, "SELECT article_num FROM articles WHERE date_sent > ? AND hide = 0", cutoff.UTC().Format("2006-01-02 15:04:05"))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var futureArticles []int64
	for rows.Next() {
		var articleNum int64
		if err := rows.Scan(&articleNum); err != nil {
			log.Printf("[WEB]: adminHideFuturePosts: scan article_num in %s: %v", name, err)
			continue // Skip problematic articles
		}
		futureArticles = append(futureArticles, articleNum)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return futureArticles, nil
}
