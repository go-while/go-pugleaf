package web

import (
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

// FlashMessage represents a temporary success/error message
type FlashMessage struct {
	Type    string // "success" or "error"
	Message string
}

// SpamArticleInfo wraps Overview with group name for admin spam management
type SpamArticleInfo struct {
	*models.Overview
	GroupName string
}

// AdminPageData represents data for admin page
type AdminPageData struct {
	HistoryServer, HistoryState string
	TemplateData
	Maintenance                   MaintenanceStatus // global FNA/FTA job of the CFG tab
	Users                         []*models.User
	UserSearch                    string                     // Added for user search functionality
	Nonce                         string                     // Added for nonce input in hash search
	UserNNTPMap                   map[int64]*models.NNTPUser // Added for NNTP user mapping
	Newsgroups                    []*models.Newsgroup
	NewsgroupPagination           *models.PaginationInfo
	NewsgroupSearch               string
	SearchDescription             bool // Added for description search option
	Providers                     []*models.Provider
	GroupRoutes                   []*GroupRouteView // global routing pins (providers tab only)
	ProviderPresets               []ProviderPreset  // preset menu of the provider create form
	APITokens                     []*database.APIToken
	AIModels                      []*models.AIModel
	NNTPUsers                     []*models.NNTPUser
	NNTPUserSearch                string                 // Added for NNTP user search functionality
	CronJobs                      []*models.CronJob      // Added for cron job management
	CronEdit                      bool                   // -edit-cronjobs: show the create form and the enable buttons
	SiteNews                      []*models.SiteNews     // Added for site news management
	Sections                      []*models.Section      // Added for section management
	SectionGroups                 []*models.SectionGroup // Added for section-newsgroup assignments
	SpamArticles                  []*SpamArticleInfo     // Added for spam management
	SpamPagination                *models.PaginationInfo // Added for spam pagination
	CurrentUser                   *models.User
	TotalUsersCount               int64 // Total count of all users (for statistics)
	AdminCount                    int64
	TotalAdminCount               int64 // Total count of all admin users (for statistics)
	EnabledTokensCount            int64
	ActiveSessions                int64
	ActiveNNTPUsers               int64
	PostingNNTPUsers              int64
	Uptime                        string
	CacheStats                    map[string]interface{}                // Added for cache monitoring
	NewsgroupCacheStats           map[string]interface{}                // Added for newsgroup cache monitoring
	ArticleCacheStats             map[string]interface{}                // Added for article cache monitoring
	NNTPAuthCacheStats            map[string]interface{}                // Added for NNTP auth cache monitoring
	MessageIdCacheStats           map[string]interface{}                // Added for message ID cache monitoring
	RegistrationEnabled           bool                                  // Added for registration control
	APIEnabled                    bool                                  // Added for api_enabled control
	CurrentHostname               string                                // Added for NNTP hostname configuration
	WebPostMaxArticleSize         string                                // Added for web post size configuration
	MaxCrossPosts                 int                                   // MaxCrossPosts config key (newsgroups per article)
	MaxCrossPostsLimit            int                                   // Largest accepted MaxCrossPosts (config.MaxCrossPostsLimit)
	PeerDateMaxAgeHours           int                                   // PeerArticleMaxAgeHours config key (peer intake past cutoff, 0 = off)
	PeerDateMaxFutureHours        int                                   // PeerArticleMaxFutureHours config key (peer intake future limit, 0 = off)
	PeerDateHoursLimit            int                                   // Largest accepted peer Date limit (config.PeerDateHoursLimit)
	GroupSearchCacheSize          int                                   // GroupSearchCacheSize config key (cached /groups?q= terms, 0 = off)
	GroupSearchCacheTTLMinutes    int                                   // GroupSearchCacheTTLMinutes config key
	GroupSearchCacheStats         groupSearchCacheStats                 // entries and hit/miss counters of the group search cache
	PathCluster                   string                                // PathCluster config key (INN pathcluster, "" = off)
	AbuseMail                     string                                // Added for abuse email configuration
	WebLocalNNTPServerAddrInfo    string                                // Added for NNTP server address info configuration
	ReverseProxyAddr              string                                // Added for reverse proxy address configuration
	ReverseProxyIPHeader          string                                // Header the client IP is taken from ("" = X-Forwarded-For)
	BadBots                       string                                // Added for bad bots list configuration
	BlockBadBots                  bool                                  // Added for bot blocking control
	BadIPs                        string                                // Added for bad IPs list configuration
	BlockBadIPs                   bool                                  // Added for IP blocking control
	FormFieldHostname             string                                // NNTP hostname form field name
	FormFieldWebPostSize          string                                // Web post size form field name
	FormFieldMaxCrossPosts        string                                // MaxCrossPosts form field name
	FormFieldPeerDateMaxAge       string                                // PeerArticleMaxAgeHours form field name
	FormFieldPeerDateMaxFuture    string                                // PeerArticleMaxFutureHours form field name
	FormFieldGroupSearchCacheSize string                                // GroupSearchCacheSize form field name
	FormFieldGroupSearchCacheTTL  string                                // GroupSearchCacheTTLMinutes form field name
	FormFieldPathCluster          string                                // PathCluster form field name
	FormFieldAbuseMail            string                                // Abuse email form field name
	FormFieldWebLocalNNTP         string                                // Web local NNTP server form field name
	FormFieldReverseProxy         string                                // Reverse proxy form field name
	FormFieldReverseProxyIPHeader string                                // Reverse proxy client IP header form field name
	FormFieldRegistration         string                                // Registration toggle form field name
	FormFieldBadBots              string                                // Bad bots list form field name
	FormFieldBlockBadBots         string                                // Block bad bots toggle form field name
	FormFieldBadIPs               string                                // Bad IPs list form field name
	FormFieldBlockBadIPs          string                                // Block Bad IPs toggle form field name
	FormFieldAPIEnabled           string                                // API Enabled toggle form field name
	FromSearchPublic              bool                                  // FromSearchPublic config key (From search for everyone)
	FromSearchGroups              int                                   // groups with an author filter; -1 = no bloom file (From search off)
	FormFieldFromSearchPublic     string                                // FromSearchPublic form field name
	LazyThreading                 bool                                  // LazyThreading config key (lazy threading on, read at process start)
	FormFieldLazyThreading        string                                // LazyThreading form field name
	RecordInpaths                 bool                                  // RecordInpaths config key (inpaths recorder, read at process start)
	FormFieldInpaths              string                                // RecordInpaths form field name
	PostQueue                     []*database.PostQueueEntryWithDetails // Added for post queue management
	QueueStats                    map[string]int                        // Added for post queue statistics
	StatusFilter                  string                                // Added for post queue status filtering
	QueueSearch                   string                                // Added for post queue search functionality
	Success                       string
	Error                         string
	ActiveTab                     string // Added for tab state

	Cleanfeed *cleanfeedEditor
}

// getUptime returns server uptime (placeholder)
func (s *WebServer) getUptime() string {
	// TODO: Implement actual uptime calculation
	uptime := time.Since(s.StartTime) // Assuming StartTime is set when the server starts
	return uptime.String()
}
