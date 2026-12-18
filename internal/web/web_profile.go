package web

import (
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/models"
)

// ProfilePageData represents data for profile page
type ProfilePageData struct {
	TemplateData
	User                *models.User
	NNTPUser            *models.NNTPUser
	LocalNNTPServerAddr string
	Joined              string
	Error               string
	Success             string
}

// profilePage displays the user profile
func (s *WebServer) profilePage(c *Context) {
	// Check authentication
	session := s.getWebSession(c)
	if session == nil {
		c.Redirect(http.StatusSeeOther, "/login?redirect=/profile")
		return
	}

	// Get user details
	user, err := s.DB.GetUserByID(session.UserID)
	if err != nil {
		s.renderError(c, http.StatusInternalServerError, "User Error", "Failed to load user profile")
		return
	}
	// Get NNTP user details if available
	nntpUser, err := s.DB.GetNNTPUserByWebUserID(session.UserID)
	if err != nil {
		// NNTP user doesn't exist - this is okay, not all users have NNTP accounts
		nntpUser = nil
	}

	// days since User.CreatedAt
	timereg := int(time.Since(user.CreatedAt).Hours() / 24)
	joined := ""
	switch timereg {
	case 0:
		joined = "today"
	case 1:
		joined = "1 day ago"
	default:
		joined = fmt.Sprintf("%d days ago", timereg)
	}
	localNNTPaddr, err := s.DB.GetConfigValue(config.CFG_KEY_WEBLOCALNNTP)
	if err != nil {
		s.renderError(c, http.StatusInternalServerError, "Config Error", "Failed to load NNTP server address")
		return
	}
	data := ProfilePageData{
		TemplateData:        s.getBaseTemplateData(c, "Profile"),
		User:                user,
		Joined:              joined,
		NNTPUser:            nntpUser,
		LocalNNTPServerAddr: localNNTPaddr,
		Error:               session.GetError(),
		Success:             session.GetSuccess(),
	}

	s.renderPage(c, http.StatusOK, data, "profile.html")
}

// profileUpdate handles profile updates
func (s *WebServer) profileUpdate(c *Context) {
	// Check authentication
	session := s.getWebSession(c)
	if session == nil {
		c.Redirect(http.StatusSeeOther, "/login?redirect=/profile")
		return
	}

	// Get current user
	user, err := s.DB.GetUserByID(int64(session.UserID))
	if err != nil {
		session.SetError("Failed to load user")
		c.Redirect(http.StatusSeeOther, "/login") // /logout is POST-only
		return
	}

	// Get form data
	email := strings.TrimSpace(c.PostForm("email"))
	displayName := strings.TrimSpace(c.PostForm("display_name"))
	currentPassword := c.PostForm("current_password")
	newPassword := c.PostForm("new_password")
	confirmPassword := c.PostForm("confirm_password")
	resetNNTPPassword := c.PostForm("reset_nntp_password")

	// Handle NNTP password reset
	if resetNNTPPassword == "true" {
		// Check if user has an NNTP account
		nntpUser, err := s.DB.GetNNTPUserByWebUserID(int64(session.UserID))
		if err != nil {
			session.SetError("No NNTP account found")
			c.Redirect(http.StatusSeeOther, "/profile")
			return
		}

		// Generate new random 32-character password (128 bits)
		newNNTPPassword, err := generateRandomHex(32)
		if err != nil {
			session.SetError("Failed to generate new NNTP password")
			c.Redirect(http.StatusSeeOther, "/profile")
			return
		}

		// Update NNTP password
		err = s.DB.UpdateNNTPUserPassword(nntpUser.ID, newNNTPPassword)
		if err != nil {
			session.SetError("Failed to reset NNTP password")
			c.Redirect(http.StatusSeeOther, "/profile")
			return
		}

		// Invalidate auth cache for this user
		s.DB.InvalidateNNTPUserAuth(nntpUser.Username)

		session.SetSuccess(fmt.Sprintf("New NNTP password: %s (for NNTP username %s). Copy it into your newsreader now: it is not shown again, and the previous NNTP password no longer works.", newNNTPPassword, nntpUser.Username))
		log.Printf("User %d reseted NNTP password", user.ID)
		c.Redirect(http.StatusSeeOther, "/profile")
		return
	}

	// Validate everything before the first write: a rejection in the middle used to leave
	// a partial update behind (new password and email stored, display name refused).

	// Validate email (a changed one only, like the display name below)
	if email == "" {
		session.SetError("Email is required")
		c.Redirect(http.StatusSeeOther, "/profile")
		return
	}
	if email != user.Email && !validateEmail(email) {
		session.SetError("Invalid email format")
		c.Redirect(http.StatusSeeOther, "/profile")
		return
	}

	// Validate the display name only when it changed (it ends up in the From: header of
	// web posts). A stored legacy name such as "Jane <jane@example.org>" would otherwise
	// block every email and password change, because the form re-sends it unchanged.
	displayNameChanged := displayName != user.DisplayName
	if displayNameChanged {
		if err := validateDisplayName(displayName); err != nil {
			session.SetError(err.Error())
			c.Redirect(http.StatusSeeOther, "/profile")
			return
		}
	}

	// Validate current password
	if !checkPassword(currentPassword, user.PasswordHash) {
		session.SetError("Current password is incorrect")
		c.Redirect(http.StatusSeeOther, "/profile")
		return
	}

	// Check if email is already taken by another user
	if email != user.Email {
		existingUser, err := s.DB.GetUserByEmail(email)
		if err == nil && existingUser.ID != user.ID {
			session.SetError("Email is already in use")
			c.Redirect(http.StatusSeeOther, "/profile")
			return
		}
	}

	// Both new-password fields or neither: one filled field used to count as "no password
	// change" and the other edits were saved with the old password kept (issues.md #21).
	if (newPassword == "") != (confirmPassword == "") {
		session.SetError("Fill in both new password fields, or leave both empty to keep your password")
		c.Redirect(http.StatusSeeOther, "/profile")
		return
	}

	// If a password change is requested, validate and hash it (still no write)
	changePassword := currentPassword != "" && newPassword != "" && confirmPassword != ""
	var hashedPassword string
	if changePassword {
		// Validate new password
		if newPassword != confirmPassword {
			session.SetError("New passwords do not match")
			c.Redirect(http.StatusSeeOther, "/profile")
			return
		}

		// Validate password
		if err := validatePassword(newPassword); err != nil {
			session.SetError(err.Error())
			c.Redirect(http.StatusSeeOther, "/profile")
			return
		}

		// Hash new password
		hashedPassword, err = hashPassword(newPassword)
		if err != nil {
			session.SetError("Failed to update password")
			c.Redirect(http.StatusSeeOther, "/profile")
			return
		}
	}

	// Everything is valid: write all of it at once. Three separate statements meant a
	// failure on the second left the first committed — a user changing password and email
	// could end up with the password silently changed and only "Failed to update email"
	// to show for it (A1). UpdateUserProfile writes every changed field in one
	// transaction, so either all of them land or none does.
	var newPasswordHash *string
	if changePassword {
		newPasswordHash = &hashedPassword
	}
	var newDisplayName *string
	if displayNameChanged {
		newDisplayName = &displayName
	}
	if err := s.DB.UpdateUserProfile(user.ID, newPasswordHash, &email, newDisplayName); err != nil {
		log.Printf("[WEB]: profileUpdate: user %d: %v", user.ID, err)
		session.SetError("Failed to update profile")
		c.Redirect(http.StatusSeeOther, "/profile")
		return
	}

	// A new password gets a new session: whoever held the old session cookie is logged out.
	if changePassword {
		sessionID, err := s.DB.CreateUserSession(user.ID, c.ClientIP())
		if err != nil {
			log.Printf("[WEB]: profileUpdate: user %d: new session: %v", user.ID, err)
			c.Redirect(http.StatusSeeOther, "/login")
			return
		}
		s.setSessionCookie(c, sessionID)
		s.clearRequestSession(c)
		SetFlashSuccess(sessionID, "Profile updated successfully")
		c.Redirect(http.StatusSeeOther, "/profile")
		return
	}

	session.SetSuccess("Profile updated successfully")
	c.Redirect(http.StatusSeeOther, "/profile")
}
