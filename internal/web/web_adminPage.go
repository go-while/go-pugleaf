package web

import (
	"errors"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/go-while/go-pugleaf/internal/models"
)

// adminPage displays the admin interface
func (s *WebServer) adminPage(c *Context) {
	if !s.requireAdminAuth(c) {
		return
	}

	session := s.getWebSession(c)

	// Get current user for template
	currentUser, err := s.DB.GetUserByID(int64(session.UserID))
	if err != nil {
		session.SetError("Failed to load user")
		c.Redirect(http.StatusSeeOther, "/profile")
		return
	}

	var users []*models.User
	userSearch := c.Query("user_search")
	nonce := c.Query("nonce")

	// Only search users if search term is provided and has at least 2 characters
	if userSearch != "" && len(strings.TrimSpace(userSearch)) >= 2 {
		var err error

		// If nonce is provided, treat userSearch as a computed hash and search by hash
		if nonce != "" && len(strings.TrimSpace(nonce)) > 0 {
			targetHash := strings.TrimSpace(userSearch)
			nonceValue := strings.TrimSpace(nonce)

			// Search for user by computed hash
			user, err := s.DB.SearchUserByComputedHash(targetHash, nonceValue)
			if err != nil {
				log.Printf("Failed to search user by computed hash: %v", err)
				s.renderError(c, http.StatusInternalServerError, "Database Error", "Failed to search user by computed hash")
				return
			}

			if user != nil {
				users = []*models.User{user}
			}
		} else {
			// Regular search by username, email, or display name
			users, err = s.DB.SearchUsers(strings.TrimSpace(userSearch), 100) // Limit to 100 results for performance
			if err != nil {
				log.Printf("Failed to search users: %v", err)
				s.renderError(c, http.StatusInternalServerError, "Database Error", "Failed to search users")
				return
			}
		}
	}

	// Create a map of user IDs to their NNTP users
	userNNTPMap := make(map[int64]*models.NNTPUser)
	for _, user := range users {
		nntpUser, err := s.DB.GetNNTPUserByWebUserID(user.ID)
		if err == nil && nntpUser != nil {
			userNNTPMap[user.ID] = nntpUser
		}
	}

	// Get newsgroups with pagination and search
	page := 1
	pageSize := adminNewsgroupPageSize(c)
	searchTerm := c.Query("search")
	searchDescription := c.Query("search_description") == "on"

	if p := c.Query("ng_page"); p != "" {
		if parsed, err := strconv.Atoi(p); err == nil && parsed > 0 {
			page = parsed
		}
	}

	var newsgroups []*models.Newsgroup
	var newsgroupCount int

	if searchTerm != "" {
		// Use search function with description option if search term provided
		newsgroups, err = s.DB.SearchNewsgroupsWithOptions(searchTerm, pageSize, (page-1)*pageSize, true, searchDescription)
		if errors.Is(err, database.ErrTooManyWildcards) {
			s.renderError(c, http.StatusBadRequest, "Search Error", fmt.Sprintf("Use at most %d wildcards (* or %%) in a search.", database.MaxNewsgroupSearchWildcards))
			return
		}
		if err != nil {
			s.renderError(c, http.StatusInternalServerError, "Database Error", "Failed to search newsgroups")
			return
		}
		// Get accurate count using the same search options
		newsgroupCount, err = s.DB.CountSearchNewsgroupsWithOptions(searchTerm, searchDescription, true)
		if err != nil {
			s.renderError(c, http.StatusInternalServerError, "Database Error", "Failed to count search results")
			return
		}
	} else {
		// Use paginated function for normal listing
		newsgroups, newsgroupCount, err = s.DB.GetNewsgroupsPaginatedAdmin(page, pageSize)
		if err != nil {
			log.Printf("Failed to load newsgroups: %v", err)
			s.renderError(c, http.StatusInternalServerError, "Database Error", "Failed to load newsgroups")
			return
		}
	}

	// Get all providers
	providers, err := s.DB.GetProviders()
	if err != nil {
		log.Printf("Failed to load providers: %v", err)
		s.renderError(c, http.StatusInternalServerError, "Database Error", "Failed to load providers")
		return
	}

	// Get all API tokens
	apiTokens, err := s.DB.ListAPITokens()
	if err != nil {
		log.Printf("Failed to load API tokens: %v", err)
		s.renderError(c, http.StatusInternalServerError, "Database Error", "Failed to load API tokens")
		return
	}

	// Get all AI models
	aiModels, err := s.DB.GetAllAIModels()
	if err != nil {
		log.Printf("Failed to load AI models: %v", err)
		s.renderError(c, http.StatusInternalServerError, "Database Error", "Failed to load AI models")
		return
	}

	// Get all site news
	siteNews, err := s.DB.GetAllSiteNews()
	if err != nil {
		log.Printf("Failed to load site news: %v", err)
		s.renderError(c, http.StatusInternalServerError, "Database Error", "Failed to load site news")
		return
	}

	// Get all cron jobs
	cronJobs, err := s.DB.GetAllCronJobs()
	if err != nil {
		log.Printf("Failed to load cron jobs: %v", err)
		s.renderError(c, http.StatusInternalServerError, "Database Error", "Failed to load cron jobs")
		return
	}

	// Get all NNTP users
	var nntpUsers []*models.NNTPUser
	nntpUserSearch := c.Query("nntp_user_search")

	// Only search NNTP users if search term is provided and has at least 2 characters
	if nntpUserSearch != "" && len(strings.TrimSpace(nntpUserSearch)) >= 2 {
		var err error
		nntpUsers, err = s.DB.SearchNNTPUsers(strings.TrimSpace(nntpUserSearch), 100) // Limit to 100 results for performance
		if err != nil {
			log.Printf("Failed to search NNTP users: %v", err)
			s.renderError(c, http.StatusInternalServerError, "Database Error", "Failed to search NNTP users")
			return
		}
	}

	// Get all sections with their group counts (efficient single query)
	sections, err := s.DB.GetAllSectionsWithCounts()
	if err != nil {
		log.Printf("Failed to load sections: %v", err)
		s.renderError(c, http.StatusInternalServerError, "Database Error", "Failed to load sections")
		return
	}

	// Get all section groups (needed for both sections and newsgroups tabs)
	sectionGroups, err := s.DB.GetAllSectionGroups()
	if err != nil {
		log.Printf("Failed to load section groups: %v", err)
		s.renderError(c, http.StatusInternalServerError, "Database Error", "Failed to load section groups")
		return
	}

	// Read tab parameter to control active tab in template
	activeTab := c.Query("tab")
	if activeTab == "" {
		activeTab = "settings" // or any other default tab you want
	}

	// Create pagination info for newsgroups
	newsgroupPagination := models.NewPaginationInfo(page, pageSize, newsgroupCount)

	// Get cache statistics
	var cacheStats map[string]interface{}
	if cache := models.GetSanitizedCache(); cache != nil {
		cacheStats = cache.Stats()
		// Calculate utilization percentage
		if entries, ok := cacheStats["entries"].(int); ok {
			if maxEntries, ok := cacheStats["max_entries"].(int); ok && maxEntries > 0 {
				utilization := float64(entries) / float64(maxEntries) * 100
				cacheStats["utilization_percent"] = int(utilization)
			} else {
				cacheStats["utilization_percent"] = 0
			}
		} else {
			cacheStats["utilization_percent"] = 0
		}
		cacheStats["status"] = "active"
		cacheStats["size_bytes"] = cache.GetCachedSize()
		cacheStats["size_human"] = cache.GetCachedSizeHuman()
	} else {
		cacheStats = map[string]interface{}{
			"entries":             0,
			"max_entries":         0,
			"max_age":             "N/A",
			"status":              "not initialized",
			"utilization_percent": 0,
			"size_bytes":          0,
			"size_human":          "0 bytes",
		}
	}

	// Get newsgroup cache statistics
	var newsgroupCacheStats map[string]interface{}
	if ngCache := models.GetNewsgroupCache(); ngCache != nil {
		newsgroupCacheStats = ngCache.GetStats()
		// Calculate utilization percentage
		if entries, ok := newsgroupCacheStats["entries"].(int); ok {
			if maxEntries, ok := newsgroupCacheStats["max_entries"].(int); ok && maxEntries > 0 {
				utilization := float64(entries) / float64(maxEntries) * 100
				newsgroupCacheStats["utilization_percent"] = int(utilization)
			} else {
				newsgroupCacheStats["utilization_percent"] = 0
			}
		} else {
			newsgroupCacheStats["utilization_percent"] = 0
		}
		newsgroupCacheStats["status"] = "active"
	} else {
		newsgroupCacheStats = map[string]interface{}{
			"entries":             0,
			"max_entries":         0,
			"max_age":             "N/A",
			"status":              "not initialized",
			"utilization_percent": 0,
			"size_bytes":          0,
			"size_human":          "0 bytes",
		}
	}

	// Get article cache statistics
	var articleCacheStats map[string]interface{}
	if s.DB.ArticleCache != nil {
		articleCacheStats = s.DB.ArticleCache.Stats()
		articleCacheStats["status"] = "active"
	} else {
		articleCacheStats = map[string]interface{}{
			"size":                0,
			"max_size":            0,
			"hits":                0,
			"misses":              0,
			"evictions":           0,
			"hit_rate":            0.0,
			"total_size":          0,
			"memory_mb":           0.0,
			"max_age":             "0s",
			"utilization_percent": 0.0,
			"status":              "not initialized",
		}
	}

	// Get NNTP auth cache statistics
	var nntpAuthCacheStats map[string]interface{}
	if s.DB.NNTPAuthCache != nil {
		nntpAuthCacheStats = s.DB.NNTPAuthCache.Stats()
		nntpAuthCacheStats["status"] = "active"
	} else {
		nntpAuthCacheStats = map[string]interface{}{
			"entries":   0,
			"hits":      0,
			"misses":    0,
			"hit_rate":  0.0,
			"evictions": 0,
			"memory_mb": 0.0,
			"status":    "not initialized",
		}
	}

	// Get message ID cache statistics
	// The cache is a fixed set of shards (maps); the older "bucket" keys are kept for the template.
	var messageIdCacheStats map[string]interface{}
	if history.MsgIdCache != nil {
		shards, occupiedShards, items, largestShard, itemsPerShard := history.MsgIdCache.DetailedStats()

		// share of all items held by the largest shard
		largestShardPercent := 0.0
		if items > 0 {
			largestShardPercent = float64(largestShard) / float64(items) * 100
		}
		// largest shard relative to the average shard (1.00 = perfectly even distribution)
		shardSkew := 0.0
		if itemsPerShard > 0 {
			shardSkew = float64(largestShard) / itemsPerShard
		}
		shardOccupancyPercent := 0.0
		if shards > 0 {
			shardOccupancyPercent = float64(occupiedShards) / float64(shards) * 100
		}

		messageIdCacheStats = map[string]interface{}{
			"shards":                shards,
			"occupied_shards":       occupiedShards,
			"items":                 items,
			"largest_shard":         largestShard,
			"items_per_shard":       itemsPerShard,
			"largest_shard_percent": largestShardPercent,
			"shard_skew":            shardSkew,
			// keys used by admin_statistics.html
			"total_buckets":            shards,
			"occupied_buckets":         occupiedShards,
			"max_chain_length":         largestShard,
			"load_factor":              itemsPerShard,
			"utilization_percent":      largestShardPercent,
			"bucket_occupancy_percent": shardOccupancyPercent,
			"max_buckets":              shards,
			"max_load_factor":          shardSkew,
			"status":                   "active",
		}
	} else {
		messageIdCacheStats = map[string]interface{}{
			"shards":                   0,
			"occupied_shards":          0,
			"items":                    0,
			"largest_shard":            0,
			"items_per_shard":          0.0,
			"largest_shard_percent":    0.0,
			"shard_skew":               0.0,
			"total_buckets":            0,
			"occupied_buckets":         0,
			"max_chain_length":         0,
			"load_factor":              0.0,
			"utilization_percent":      0.0,
			"bucket_occupancy_percent": 0.0,
			"max_buckets":              0,
			"max_load_factor":          0.0,
			"status":                   "not initialized",
		}
	}

	// Load spam data if spam tab is active
	var spamArticles []*SpamArticleInfo
	var spamPagination *models.PaginationInfo
	if activeTab == "spam" {
		// Get spam pagination parameters
		spamPage := 1
		spamPageSize := 50
		if p := c.Query("page"); p != "" {
			if parsed, err := strconv.Atoi(p); err == nil && parsed > 0 {
				spamPage = parsed
			}
		}

		// Calculate offset
		spamOffset := (spamPage - 1) * spamPageSize

		// Get spam articles with pagination
		var spamCount int
		var groupNames []string
		var overviews []*models.Overview
		overviews, groupNames, spamCount, err = s.DB.GetSpamArticles(spamOffset, spamPageSize)
		if err != nil {
			log.Printf("Failed to load spam articles: %v", err)
			// Don't fail completely, just show empty spam data
			spamArticles = []*SpamArticleInfo{}
			spamCount = 0
		} else {
			// Convert to SpamArticleInfo
			spamArticles = make([]*SpamArticleInfo, len(overviews))
			for i, overview := range overviews {
				spamArticles[i] = &SpamArticleInfo{
					Overview:  overview,
					GroupName: groupNames[i],
				}
			}
		}

		// Create pagination info for spam
		spamPagination = models.NewPaginationInfo(spamPage, spamPageSize, spamCount)
	}

	// Global routing pins of the providers tab (plan fetcher-group-routing)
	var groupRoutes []*GroupRouteView
	if activeTab == "providers" {
		routes, err := s.DB.GetGroupRoutes()
		if err != nil {
			log.Printf("Failed to load group routes: %v", err)
			s.renderError(c, http.StatusInternalServerError, "Database Error", "Failed to load group routes")
			return
		}
		groupRoutes = groupRouteViews(routes, providers)
	}

	// Handle post queue data if on postqueue tab
	var postQueue []*database.PostQueueEntryWithDetails
	var queueStats map[string]int
	statusFilter := c.Query("status_filter")
	queueSearch := c.Query("search")

	if activeTab == "postqueue" {
		// Get post queue entries with filtering
		var err error
		postQueue, err = s.DB.GetAllPostQueueEntries(100, 0, statusFilter, queueSearch)
		if err != nil {
			log.Printf("Failed to load post queue entries: %v", err)
			s.renderError(c, http.StatusInternalServerError, "Database Error", "Failed to load post queue entries")
			return
		}

		// Get queue statistics
		queueStats, err = s.DB.GetPostQueueStats()
		if err != nil {
			log.Printf("Failed to load post queue stats: %v", err)
			// Don't fail the request, just log the error
		}
	}

	// Get registration status
	registrationEnabled, err := s.DB.IsRegistrationEnabled()
	if err != nil {
		log.Printf("Failed to get registration status: %v", err)
		registrationEnabled = true // Default to enabled on error
	}

	// Get current NNTP hostname from database
	currentHostname, err := s.DB.GetConfigValue("local_nntp_hostname")
	if err != nil {
		log.Printf("Failed to get NNTP hostname: %v", err)
		currentHostname = "" // Default to empty on error
	}

	// Get current WebPostMaxArticleSize from database
	webPostMaxSize, err := s.DB.GetConfigValue(config.CFG_KEY_WEBPOSTSIZE)
	if err != nil {
		log.Printf("Failed to get WebPostMaxArticleSize: %v", err)
		webPostMaxSize = "262144" // Default to 256KB on error
	}

	// Get current AbuseMail from database
	abuseMail, err := s.DB.GetConfigValue(config.CFG_KEY_ABUSEMAIL)
	if err != nil {
		log.Printf("Failed to get AbuseMail: %v", err)
		abuseMail = "" // Default to empty on error
	}

	// Get current WebLocalNNTPServerAddrInfo from database
	webLocalNNTPServerAddrInfo, err := s.DB.GetConfigValue(config.CFG_KEY_WEBLOCALNNTP)
	if err != nil {
		log.Printf("Failed to get WebLocalNNTPServerAddrInfo: %v", err)
		webLocalNNTPServerAddrInfo = "" // Default to empty on error
	}

	// Get current ReverseProxyAddr from database
	reverseProxyAddr, err := s.DB.GetConfigValue(config.CFG_KEY_REVERSEPROXY)
	if err != nil {
		log.Printf("Failed to get ReverseProxyAddr: %v", err)
		reverseProxyAddr = "" // Default to empty on error
	}

	// Get current ReverseProxyIPHeader from database
	reverseProxyIPHeader, err := s.DB.GetConfigValue(config.CFG_KEY_REVERSEPROXY_IPHEADER)
	if err != nil {
		log.Printf("Failed to get ReverseProxyIPHeader: %v", err)
		reverseProxyIPHeader = "" // Default to empty (X-Forwarded-For) on error
	}

	// Get current BadBots from database
	badBots, err := s.DB.GetConfigValue(config.CFG_KEY_BADBOTS)
	if err != nil {
		log.Printf("Failed to get BadBots: %v", err)
		badBots = "" // Default to empty on error
	}

	// Get current BlockBadBots from database
	blockBadBotsStr, err := s.DB.GetConfigValue(config.CFG_KEY_BLOCKBADBOTS)
	if err != nil {
		log.Printf("Failed to get BlockBadBots: %v", err)
		blockBadBotsStr = "false" // Default to false on error
	}
	blockBadBots := blockBadBotsStr == "true"

	// Get current BadIPs from database
	badIPs, err := s.DB.GetConfigValue(config.CFG_KEY_BADIPS)
	if err != nil {
		log.Printf("Failed to get BadIPs: %v", err)
		badIPs = "" // Default to empty on error
	}

	// Get current BlockBadIPs from database
	blockBadIPsStr, err := s.DB.GetConfigValue(config.CFG_KEY_BLOCKBADIPS)
	if err != nil {
		log.Printf("Failed to get BlockBadIPs: %v", err)
		blockBadIPsStr = "false" // Default to false on error
	}
	blockBadIPs := blockBadIPsStr == "true"

	// Get current API Enabled from database
	apiEnabledStr, err := s.DB.GetConfigValue(config.CFG_KEY_API_ENABLED)
	if err != nil {
		log.Printf("Failed to get APIEnabled: %v", err)
		apiEnabledStr = "false" // Default to false on error
	}
	apiEnabled := apiEnabledStr == "true"

	fromSearchPublic, err := s.DB.GetConfigValue(config.CFG_KEY_FROMSEARCH_PUBLIC)
	if err != nil {
		log.Printf("Failed to get FromSearchPublic: %v", err)
	}
	lazyThreading, err := s.DB.GetConfigValue(config.CFG_KEY_LAZY_THREADING)
	if err != nil {
		log.Printf("Failed to get LazyThreading: %v", err)
	}
	recordInpaths, err := s.DB.GetConfigValue(config.CFG_KEY_INPATHS)
	if err != nil {
		log.Printf("Failed to get RecordInpaths: %v", err)
	}
	fromSearchGroups := -1
	if b := s.authorBloom.Load(); b != nil {
		fromSearchGroups = b.Len()
	}

	// Group search cache settings and counters (group_search_cache.go)
	gsCacheSize, gsCacheTTL := s.groupSearchCacheSettings()
	var gsCacheStats groupSearchCacheStats
	if s.groupSearch != nil {
		gsCacheStats = s.groupSearch.cache.stats()
	}

	// Get total users count for statistics
	totalUsersCount := s.DB.GetUsersCount()
	// Get total admin users count for statistics
	totalAdminCount := s.DB.GetAdminUsersCount()

	addr, _ := s.DB.GetConfigValue("HistoryServer")
	state := "disabled"
	if s.HistoryState != nil {
		state = s.HistoryState()
	}
	var cleanfeedForm *cleanfeedEditor
	status := http.StatusOK
	if draft, ok := c.Get(cleanfeedDraftKey); ok {
		activeTab = "cleanfeed"
		cleanfeedForm = draft.(*cleanfeedEditor)
		if cleanfeedForm.Error != "" {
			status = http.StatusUnprocessableEntity
		}
	} else if activeTab == "cleanfeed" {
		cleanfeedForm = s.loadCleanfeedEditor()
	}
	data := AdminPageData{
		HistoryServer: addr, HistoryState: state,
		TemplateData:               s.getBaseTemplateData(c, "Admin Interface"),
		Users:                      users,
		UserSearch:                 userSearch,
		Nonce:                      nonce,
		UserNNTPMap:                userNNTPMap,
		Newsgroups:                 newsgroups,
		NewsgroupPagination:        newsgroupPagination,
		NewsgroupSearch:            searchTerm,
		SearchDescription:          searchDescription,
		Providers:                  providers,
		GroupRoutes:                groupRoutes,
		ProviderPresets:            providerPresets(),
		APITokens:                  apiTokens,
		AIModels:                   aiModels,
		NNTPUsers:                  nntpUsers,
		NNTPUserSearch:             nntpUserSearch,
		SiteNews:                   siteNews,
		CronJobs:                   cronJobs,
		CronEdit:                   s.CronEdit,
		Sections:                   sections,
		SectionGroups:              sectionGroups,
		SpamArticles:               spamArticles,
		SpamPagination:             spamPagination,
		CurrentUser:                currentUser,
		TotalUsersCount:            totalUsersCount,
		AdminCount:                 s.countAdminUsers(users),
		TotalAdminCount:            totalAdminCount,
		EnabledTokensCount:         s.countEnabledAPITokens(apiTokens),
		ActiveSessions:             s.countActiveSessions(),
		ActiveNNTPUsers:            s.countActiveNNTPUsers(nntpUsers),
		PostingNNTPUsers:           s.countPostingNNTPUsers(nntpUsers),
		Uptime:                     s.getUptime(),
		CacheStats:                 cacheStats,
		NewsgroupCacheStats:        newsgroupCacheStats,
		ArticleCacheStats:          articleCacheStats,
		NNTPAuthCacheStats:         nntpAuthCacheStats,
		MessageIdCacheStats:        messageIdCacheStats,
		RegistrationEnabled:        registrationEnabled,
		CurrentHostname:            currentHostname,
		WebPostMaxArticleSize:      webPostMaxSize,
		MaxCrossPosts:              s.DB.MaxCrossPosts(),
		Cleanfeed:                  cleanfeedForm,
		Maintenance:                s.maintenanceStatus(),
		MaxCrossPostsLimit:         config.MaxCrossPostsLimit,
		PeerDateMaxAgeHours:        int(s.DB.PeerDateMaxAge() / time.Hour),
		PeerDateMaxFutureHours:     int(s.DB.PeerDateMaxFuture() / time.Hour),
		PeerDateHoursLimit:         config.PeerDateHoursLimit,
		GroupSearchCacheSize:       gsCacheSize,
		GroupSearchCacheTTLMinutes: gsCacheTTL,
		GroupSearchCacheStats:      gsCacheStats,
		PathCluster:                s.DB.PathCluster(),
		AbuseMail:                  abuseMail,
		WebLocalNNTPServerAddrInfo: webLocalNNTPServerAddrInfo,
		ReverseProxyAddr:           reverseProxyAddr,
		ReverseProxyIPHeader:       reverseProxyIPHeader,
		BadBots:                    badBots,
		BlockBadBots:               blockBadBots,
		BadIPs:                     badIPs,
		BlockBadIPs:                blockBadIPs,
		APIEnabled:                 apiEnabled,
		// Form field constants for admin settings
		FormFieldHostname:             config.FORM_FIELD_HOSTNAME,
		FormFieldWebPostSize:          config.FORM_FIELD_WEBPOSTSIZE,
		FormFieldMaxCrossPosts:        config.FORM_FIELD_MAXCROSSPOSTS,
		FormFieldPeerDateMaxAge:       config.FORM_FIELD_PEERDATEMAXAGE,
		FormFieldPeerDateMaxFuture:    config.FORM_FIELD_PEERDATEMAXFUTURE,
		FormFieldGroupSearchCacheSize: config.FORM_FIELD_GROUPSEARCH_CACHE_SIZE,
		FormFieldGroupSearchCacheTTL:  config.FORM_FIELD_GROUPSEARCH_CACHE_TTL,
		FormFieldPathCluster:          config.FORM_FIELD_PATHCLUSTER,
		FormFieldAbuseMail:            config.FORM_FIELD_ABUSEMAIL,
		FormFieldWebLocalNNTP:         config.FORM_FIELD_WEBLOCALNNTP,
		FormFieldReverseProxy:         config.FORM_FIELD_REVERSEPROXY,
		FormFieldReverseProxyIPHeader: config.FORM_FIELD_REVERSEPROXY_IPHEADER,
		FormFieldRegistration:         config.FORM_FIELD_REGISTRATION,
		FormFieldBadBots:              config.FORM_FIELD_BADBOTS,
		FormFieldBlockBadBots:         config.FORM_FIELD_BLOCKBADBOTS,
		FormFieldBadIPs:               config.FORM_FIELD_BADIPS,
		FormFieldBlockBadIPs:          config.FORM_FIELD_BLOCKBADIPS,
		FormFieldAPIEnabled:           config.FORM_FIELD_API_ENABLED,
		FromSearchPublic:              fromSearchPublic == "true",
		FromSearchGroups:              fromSearchGroups,
		FormFieldFromSearchPublic:     config.FORM_FIELD_FROMSEARCH_PUBLIC,
		LazyThreading:                 lazyThreading == "true",
		FormFieldLazyThreading:        config.FORM_FIELD_LAZY_THREADING,
		RecordInpaths:                 recordInpaths == "true",
		FormFieldInpaths:              config.FORM_FIELD_INPATHS,
		PostQueue:                     postQueue,
		QueueStats:                    queueStats,
		StatusFilter:                  statusFilter,
		QueueSearch:                   queueSearch,
		Success:                       session.GetSuccess(),
		Error:                         session.GetError(),
		ActiveTab:                     activeTab,
	}

	// Copy/xref mode of the settings tab (docs/copy-xref-mode.md)
	view := adminPageView{AdminPageData: data}
	if view.CopyXrefMode, err = s.DB.IsCopyXrefMode(); err != nil {
		log.Printf("[WEB] Failed to read %s: %v", database.CFG_KEY_COPYXREFMODE, err)
	} else if !view.CopyXrefMode {
		if view.CopyXrefModeAvailable, err = s.DB.CopyXrefModeAllowed(); err != nil {
			log.Printf("[WEB] Failed to check whether copy/xref mode can be enabled: %v", err)
		}
	}

	// Render the modular admin templates (cached under the "admin" name with adminTemplateFuncs)
	s.renderTemplateSet(c, status, "admin", adminTemplateFuncs, "base.html", view, adminTemplateFiles...)
}

// adminPageView is AdminPageData with the copy/xref mode state of the settings tab.
type adminPageView struct {
	AdminPageData
	CopyXrefMode          bool // main DB key CopyXrefMode is on (permanent)
	CopyXrefModeAvailable bool // off and no newsgroup holds articles: it can be enabled
}

// adminEnableCopyXrefMode turns copy/xref mode on (docs/copy-xref-mode.md). The mode is
// permanent: no handler turns it off, and EnableCopyXrefMode refuses it while a newsgroup holds
// articles (checked in the same statement that sets it). The confirm checkbox must be ticked.
func (s *WebServer) adminEnableCopyXrefMode(c *Context) {
	if !s.requireAdminAuth(c) {
		return
	}
	session := s.getWebSession(c)
	if c.PostForm("confirm") != "on" {
		session.SetError("Copy/xref mode not enabled: tick the confirmation box")
		c.Redirect(http.StatusSeeOther, "/admin?tab=settings")
		return
	}
	err := s.DB.EnableCopyXrefMode()
	switch {
	case errors.Is(err, database.ErrCopyXrefModeNotFresh):
		session.SetError("Copy/xref mode not enabled: " + err.Error())
	case err != nil:
		log.Printf("[WEB] Failed to enable copy/xref mode: %v", err)
		session.SetError("Failed to enable copy/xref mode: " + err.Error())
	default:
		log.Printf("[WEB] copy/xref mode enabled (permanent)")
		session.SetSuccess("Copy/xref mode enabled (permanent). Restart running fetchers, importers, nntp-server and nntp-transfer to pick it up.")
	}
	c.Redirect(http.StatusSeeOther, "/admin?tab=settings")
}

// adminTemplateFuncs are the template functions of the admin page. They hold no request state,
// so the parsed set can be cached.
var adminTemplateFuncs = template.FuncMap{
	"ngPageSizes": func() []int { return adminNewsgroupPageSizes },
	"since": func(t time.Time) int64 {
		return int64(time.Since(t).Seconds())
	},
	"div": func(a, b int64) int64 {
		if b == 0 {
			return 0
		}
		return a / b
	},
	"routingShort": routingShort,
}

// adminTemplateFiles are the modular admin templates (names inside web/templates).
var adminTemplateFiles = []string{
	"base.html",
	"admin_modular.html",
	"admin_users.html",
	"admin_newsgroups.html",
	"admin_providers.html",
	"admin_apitokens.html",
	"admin_aimodels.html",
	"admin_nntpusers.html",
	"admin_sitenews.html",
	"admin_sections.html",
	"admin_statistics.html",
	"admin_spam.html",
	"admin_settings.html",
	"admin_cleanfeed.html",
	"admin_crons.html",
	"admin_postqueue.html",
}

// adminNewsgroupPageSizes are the page sizes the admin newsgroups list offers.
var adminNewsgroupPageSizes = []int{50, 100, 250, 500, 1000, 2500, 5000}

// adminNewsgroupPageSize is the ng_size of the request, else the one remembered in the ng_size
// cookie, else 50; a size from the request is remembered for the forms that redirect back.
func adminNewsgroupPageSize(c *Context) int {
	v, fromQuery := c.Query("ng_size"), true
	if v == "" {
		v, _ = c.Cookie("ng_size")
		fromQuery = false
	}
	n, _ := strconv.Atoi(v)
	if !slices.Contains(adminNewsgroupPageSizes, n) {
		return 50
	}
	if fromQuery {
		http.SetCookie(c.Writer, &http.Cookie{Name: "ng_size", Value: v, Path: "/admin", MaxAge: 365 * 24 * 3600, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	}
	return n
}
