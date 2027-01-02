package web

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

// adminCreateProvider handles provider creation
func (s *WebServer) adminCreateProvider(c *Context) {
	if !s.requireAdminAuth(c) {
		return
	}

	session := s.getWebSession(c)

	// Get form data
	name := strings.TrimSpace(c.PostForm("name"))
	grp := strings.TrimSpace(c.PostForm("grp"))
	host := strings.TrimSpace(c.PostForm("host"))
	portStr := strings.TrimSpace(c.PostForm("port"))
	sslStr := c.PostForm("ssl")
	username := strings.TrimSpace(c.PostForm("username"))
	password := c.PostForm("password")
	maxConnsStr := strings.TrimSpace(c.PostForm("max_conns"))
	priorityStr := strings.TrimSpace(c.PostForm("priority"))
	maxArtSizeStr := strings.TrimSpace(c.PostForm("max_art_size"))
	enabledStr := c.PostForm("enabled")
	postingEnabledStr := c.PostForm("posting_enabled")
	compressStr := c.PostForm("compress")

	// Get proxy form data
	proxyEnabledStr := c.PostForm("proxy_enabled")
	proxyType := strings.TrimSpace(c.PostForm("proxy_type"))
	proxyHost := strings.TrimSpace(c.PostForm("proxy_host"))
	proxyPortStr := strings.TrimSpace(c.PostForm("proxy_port"))
	proxyUsername := strings.TrimSpace(c.PostForm("proxy_username"))
	proxyPassword := c.PostForm("proxy_password")

	// Validate required fields
	if name == "" || host == "" {
		session.SetError("Provider name and host are required")
		c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
		return
	}

	// Fetcher routing (plan fetcher-group-routing): empty = no restriction
	routing, err := cleanRoutingPatterns(c.PostForm("routing"))
	if err != nil {
		session.SetError("Invalid routing: " + err.Error())
		c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
		return
	}

	// Parse port
	port := 119 // Default NNTP port
	if portStr != "" {

		port, err = strconv.Atoi(portStr)
		if err != nil || port <= 0 || port > 65535 {
			session.SetError("Invalid port number")
			c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
			return
		}
	}

	// Parse SSL
	ssl := sslStr == "on" || sslStr == "true"

	// Parse max connections
	maxConns := 1
	if maxConnsStr != "" {
		maxConns, err = strconv.Atoi(maxConnsStr)
		if err != nil || maxConns < 1 {
			session.SetError("Invalid max connections")
			c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
			return
		}
	}

	// Parse priority
	priority := 1
	if priorityStr != "" {
		priority, err = strconv.Atoi(priorityStr)
		if err != nil || priority < 1 {
			session.SetError("Invalid priority")
			c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
			return
		}
	}

	// Parse max article size
	maxArtSize := 0
	if maxArtSizeStr != "" {
		maxArtSize, err = strconv.Atoi(maxArtSizeStr)
		if err != nil || maxArtSize < 0 {
			session.SetError("Invalid max article size")
			c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
			return
		}
	}

	// Parse enabled status
	enabled := enabledStr == "on" || enabledStr == "true"

	// Parse posting enabled status
	postingEnabled := postingEnabledStr == "on" || postingEnabledStr == "true"

	// Parse COMPRESS DEFLATE (RFC 8054) status
	compress := compressStr == "on" || compressStr == "true"

	// Parse proxy settings
	proxyEnabled := proxyEnabledStr == "on" || proxyEnabledStr == "true"

	// Parse proxy port
	proxyPort := 0
	if proxyPortStr != "" {
		proxyPort, err = strconv.Atoi(proxyPortStr)
		if err != nil || proxyPort < 0 || proxyPort > 65535 {
			session.SetError("Invalid proxy port number")
			c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
			return
		}
	}

	// Validate proxy configuration if enabled
	if proxyEnabled {
		// Validate proxy type
		if proxyType != "socks5" {
			session.SetError("Invalid proxy type. Must be socks5")
			c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
			return
		}

		// Validate host and port for proxy
		if proxyHost == "" {
			session.SetError("Proxy host is required for proxy type " + proxyType)
			c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
			return
		}
		if proxyPort <= 0 || proxyPort > 65535 {
			session.SetError(fmt.Sprintf("Invalid proxy port %d for proxy type %s", proxyPort, proxyType))
			c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
			return
		}
	}

	if !database.ValidHost(host) || proxyEnabled && !database.ValidHost(proxyHost) {
		session.SetError("Invalid host or proxy host: an IP address or a host name is needed, without scheme, port or path")
		c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
		return
	}

	// Check if provider already exists
	// GetProviderByName returns (nil, nil) when the name is free.
	res, err := s.DB.GetProviderByName(name)
	if err != nil {
		log.Printf("[WEB]: Error checking provider existence for '%s': %v", name, err)
		session.SetError("Failed to check provider '" + name + "'")
		c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
		return
	}
	if res != nil {
		session.SetError("Provider already exists '" + name + "'")
		c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
		return
	}

	// Create provider
	provider := &models.Provider{
		Name:          name,
		Grp:           grp,
		Host:          host,
		Port:          port,
		SSL:           ssl,
		Username:      username,
		Password:      password,
		MaxConns:      maxConns,
		Priority:      priority,
		MaxArtSize:    maxArtSize,
		Enabled:       enabled,
		Posting:       postingEnabled,
		Compress:      compress,
		Routing:       routing,
		ProxyEnabled:  proxyEnabled,
		ProxyType:     proxyType,
		ProxyHost:     proxyHost,
		ProxyPort:     proxyPort,
		ProxyUsername: proxyUsername,
		ProxyPassword: proxyPassword,
		CreatedAt:     time.Now(),
	}

	err = s.DB.AddProvider(provider)
	if err != nil {
		log.Printf("[WEB]: Error creating provider '%s': %v", name, err)
		session.SetError("Failed to create provider")
		c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
		return
	}

	// routing set: warn about groups with articles whose older articles this provider will not
	// fetch on its own
	session.SetSuccess("Provider created successfully" + s.routingBacklogNotice(routing, name))
	c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
}

// adminUpdateProvider handles provider updates
func (s *WebServer) adminUpdateProvider(c *Context) {
	if !s.requireAdminAuth(c) {
		return
	}

	session := s.getWebSession(c)

	// Get form data
	idStr := strings.TrimSpace(c.PostForm("id"))
	name := strings.TrimSpace(c.PostForm("name"))
	grp := strings.TrimSpace(c.PostForm("grp"))
	host := strings.TrimSpace(c.PostForm("host"))
	portStr := strings.TrimSpace(c.PostForm("port"))
	sslStr := c.PostForm("ssl")
	username := strings.TrimSpace(c.PostForm("username"))
	password := c.PostForm("password")
	clearUsernameStr := c.PostForm("clear_username")
	clearPasswordStr := c.PostForm("clear_password")
	maxConnsStr := strings.TrimSpace(c.PostForm("max_conns"))
	priorityStr := strings.TrimSpace(c.PostForm("priority"))
	maxArtSizeStr := strings.TrimSpace(c.PostForm("max_art_size"))
	enabledStr := c.PostForm("enabled")
	postingEnabledStr := c.PostForm("posting_enabled")
	compressStr := c.PostForm("compress")

	// Get proxy form data
	proxyEnabledStr := c.PostForm("proxy_enabled")
	proxyType := strings.TrimSpace(c.PostForm("proxy_type"))
	proxyHost := strings.TrimSpace(c.PostForm("proxy_host"))
	proxyPortStr := strings.TrimSpace(c.PostForm("proxy_port"))
	proxyUsername := strings.TrimSpace(c.PostForm("proxy_username"))
	proxyPassword := c.PostForm("proxy_password")
	clearProxyUsernameStr := c.PostForm("clear_proxy_username")
	clearProxyPasswordStr := c.PostForm("clear_proxy_password")

	// Validate required fields. The name is not required: it cannot be changed
	// (SetProvider does not write it) and is only checked against the stored one.
	if idStr == "" || host == "" {
		session.SetError("Provider ID and host are required")
		c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
		return
	}

	// Parse ID
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		session.SetError("Invalid provider ID")
		c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
		return
	}

	// Fetcher routing: SetProvider writes every field, so a request without the routing field
	// keeps the stored value (below); a posted empty field clears it.
	routingRaw, routingPosted := c.GetPostForm("routing")
	routing, err := cleanRoutingPatterns(routingRaw)
	if err != nil {
		session.SetError("Invalid routing: " + err.Error())
		c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
		return
	}

	// Parse port
	port := 119
	if portStr != "" {
		port, err = strconv.Atoi(portStr)
		if err != nil || port <= 0 || port > 65535 {
			session.SetError("Invalid port number")
			c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
			return
		}
	}

	// Parse SSL
	ssl := sslStr == "on" || sslStr == "true"

	// Parse max connections
	maxConns := 1
	if maxConnsStr != "" {
		maxConns, err = strconv.Atoi(maxConnsStr)
		if err != nil || maxConns < 1 {
			session.SetError("Invalid max connections")
			c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
			return
		}
	}

	// Parse priority
	priority := 1
	if priorityStr != "" {
		priority, err = strconv.Atoi(priorityStr)
		if err != nil || priority < 1 {
			session.SetError("Invalid priority")
			c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
			return
		}
	}

	// Parse max article size
	maxArtSize := 0
	if maxArtSizeStr != "" {
		maxArtSize, err = strconv.Atoi(maxArtSizeStr)
		if err != nil || maxArtSize < 0 {
			session.SetError("Invalid max article size")
			c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
			return
		}
	}

	// Parse enabled status
	enabled := enabledStr == "on" || enabledStr == "true"

	// Parse posting enabled status
	postingEnabled := postingEnabledStr == "on" || postingEnabledStr == "true"

	// Parse COMPRESS DEFLATE (RFC 8054) status
	compress := compressStr == "on" || compressStr == "true"

	// Parse proxy settings
	proxyEnabled := proxyEnabledStr == "on" || proxyEnabledStr == "true"

	// Parse proxy port
	proxyPort := 0
	if proxyPortStr != "" {
		proxyPort, err = strconv.Atoi(proxyPortStr)
		if err != nil || proxyPort < 0 || proxyPort > 65535 {
			session.SetError("Invalid proxy port number")
			c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
			return
		}
	}

	// Validate proxy configuration if enabled
	if proxyEnabled {
		if proxyHost == "" || proxyPort == 0 {
			session.SetError("ERROR: Proxy host and port are required when proxy is enabled")
			c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
			return
		}
		if proxyPort <= 0 || proxyPort > 65535 {
			session.SetError("ERROR: Invalid proxy port number")
			c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
			return
		}

		if proxyType == "" {
			session.SetError("ERROR: Proxy type is not set.")
			c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
			return
		}
	}

	if !database.ValidHost(host) || proxyEnabled && !database.ValidHost(proxyHost) {
		session.SetError("Invalid host or proxy host: an IP address or a host name is needed, without scheme, port or path")
		c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
		return
	}

	// Handle username and password clearing/preservation
	clearUsername := clearUsernameStr == "on" || clearUsernameStr == "true"
	clearPassword := clearPasswordStr == "on" || clearPasswordStr == "true"

	// Get existing provider to preserve current credentials if needed
	// GetProviderByID returns (nil, nil) for an unknown id.
	existingProvider, err := s.DB.GetProviderByID(id)
	if err != nil {
		log.Printf("[WEB]: Error getting provider %d: %v", id, err)
		session.SetError("Failed to get existing provider")
		c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
		return
	}
	if existingProvider == nil {
		session.SetError(fmt.Sprintf("Provider not found (ID %d)", id))
		c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
		return
	}
	if name != "" && name != existingProvider.Name {
		session.SetError("Provider name cannot be changed ('" + existingProvider.Name + "')")
		c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
		return
	}
	name = existingProvider.Name
	if !routingPosted {
		routing = existingProvider.Routing
	}

	// Handle username: clear if checkbox is checked, otherwise use form value or preserve existing
	finalUsername := username
	if clearUsername {
		finalUsername = ""
	} else if username == "" {
		finalUsername = existingProvider.Username
	}

	// Handle password: clear if checkbox is checked, otherwise use form value or preserve existing
	finalPassword := password
	if clearPassword {
		finalPassword = ""
	} else if password == "" {
		finalPassword = existingProvider.Password
	}

	// Handle proxy credentials clearing/preservation
	clearProxyUsername := clearProxyUsernameStr == "on" || clearProxyUsernameStr == "true"
	clearProxyPassword := clearProxyPasswordStr == "on" || clearProxyPasswordStr == "true"

	// Handle proxy username: clear if checkbox is checked, otherwise use form value or preserve existing
	finalProxyUsername := proxyUsername
	if clearProxyUsername {
		finalProxyUsername = ""
	} else if proxyUsername == "" {
		finalProxyUsername = existingProvider.ProxyUsername
	}

	// Handle proxy password: clear if checkbox is checked, otherwise use form value or preserve existing
	finalProxyPassword := proxyPassword
	if clearProxyPassword {
		finalProxyPassword = ""
	} else if proxyPassword == "" {
		finalProxyPassword = existingProvider.ProxyPassword
	}

	// Create provider struct for update
	provider := &models.Provider{
		ID:            id,
		Name:          name,
		Grp:           grp,
		Host:          host,
		Port:          port,
		SSL:           ssl,
		Username:      finalUsername,
		Password:      finalPassword,
		MaxConns:      maxConns,
		Priority:      priority,
		MaxArtSize:    maxArtSize,
		Enabled:       enabled,
		Posting:       postingEnabled,
		Compress:      compress,
		Routing:       routing,
		ProxyEnabled:  proxyEnabled,
		ProxyType:     proxyType,
		ProxyHost:     proxyHost,
		ProxyPort:     proxyPort,
		ProxyUsername: finalProxyUsername,
		ProxyPassword: finalProxyPassword,
	}

	// Validate proxy configuration if enabled
	if provider.ProxyEnabled {
		// Validate proxy type
		if proxyType != "socks5" {
			session.SetError("Invalid proxy type. Must be socks5")
			c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
			return
		}

		// Validate host and port for proxy
		if proxyHost == "" {
			session.SetError("Proxy host is required for proxy type " + proxyType)
			c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
			return
		}
		if proxyPort <= 0 || proxyPort > 65535 {
			session.SetError(fmt.Sprintf("Invalid proxy port %d for proxy type %s", proxyPort, proxyType))
			c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
			return
		}
	}

	err = s.DB.SetProvider(provider)
	if err != nil {
		log.Printf("[WEB]: Error updating provider %d: %v", id, err)
		session.SetError("Failed to update provider")
		c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
		return
	}

	// routing changed: warn about groups with articles whose older articles this provider will
	// not fetch on its own
	notice := ""
	if routing != existingProvider.Routing {
		notice = s.routingBacklogNotice(routing, name)
	}
	session.SetSuccess("Provider updated successfully" + notice)
	c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
}

// adminDeleteProvider handles provider deletion
func (s *WebServer) adminDeleteProvider(c *Context) {
	if !s.requireAdminAuth(c) {
		return
	}

	session := s.getWebSession(c)

	// Get provider ID
	idStr := strings.TrimSpace(c.PostForm("id"))
	if idStr == "" {
		session.SetError("Invalid provider ID")
		c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
		return
	}

	id, err := strconv.Atoi(idStr)
	if err != nil {
		session.SetError("Invalid provider ID")
		c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
		return
	}

	// Delete provider (we need to add DeleteProvider function to queries.go)
	err = s.DB.DeleteProvider(id)
	if errors.Is(err, database.ErrProviderHasRoutes) {
		session.SetError("Provider id=" + idStr + " is not deleted: global routing pins groups to it. Delete or move those routes first.")
		c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
		return
	}
	if err != nil {
		log.Printf("Error deleting provider ID %d: %v", id, err)
		session.SetError("Failed to delete provider id=" + idStr)
		c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
		return
	}

	session.SetSuccess("Provider deleted successfully")
	c.Redirect(http.StatusSeeOther, "/admin?tab=providers")
}
