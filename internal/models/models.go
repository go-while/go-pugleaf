// Package models defines core data structures for go-pugleaf
package models

import (
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/go-while/go-pugleaf/internal/history"
)

// Hierarchy represents a Usenet hierarchy (e.g., comp, alt, rec)
type Hierarchy struct {
	ID          int64     `json:"id" db:"id"`
	Name        string    `json:"name" db:"name"`
	Description string    `json:"description" db:"description"`
	GroupCount  int       `json:"group_count" db:"group_count"`
	LastUpdated time.Time `json:"last_updated" db:"last_updated"`
	CreatedAt   time.Time `json:"created_at" db:"created_at"`
}

// Provider represents an NNTP provider configuration
type Provider struct {
	ID         int64  `json:"id" db:"id"`
	Enabled    bool   `json:"enabled" db:"enabled"`   // Whether this provider is enabled
	Priority   int    `json:"priority" db:"priority"` // Priority for load balancing
	Grp        string `json:"grp" db:"grp"`
	Name       string `json:"name" db:"name"`
	Host       string `json:"host" db:"host"`
	Port       int    `json:"port" db:"port"`
	SSL        bool   `json:"ssl" db:"ssl"`
	Username   string `json:"username" db:"username"`
	Password   string `json:"password" db:"password"`
	MaxConns   int    `json:"max_conns" db:"max_conns"`       // Maximum concurrent connections
	MaxArtSize int    `json:"max_art_size" db:"max_art_size"` // Maximum article size in bytes
	Posting    bool   `json:"posting" db:"posting"`           // Whether posting is enabled for this provider
	Compress   bool   `json:"compress" db:"compress"`         // Send COMPRESS DEFLATE (RFC 8054) after login; off: plain
	// Routing: newsgroup patterns nntp-fetcher uses this provider for (peers.in_patterns syntax,
	// last match wins, "!" excludes); empty = no restriction (migration 0039).
	Routing string `json:"routing" db:"routing"`
	// Proxy configuration fields
	ProxyEnabled  bool      `json:"proxy_enabled" db:"proxy_enabled"`   // Whether to use proxy for this provider
	ProxyType     string    `json:"proxy_type" db:"proxy_type"`         // Proxy type: socks5
	ProxyHost     string    `json:"proxy_host" db:"proxy_host"`         // Proxy server hostname/IP
	ProxyPort     int       `json:"proxy_port" db:"proxy_port"`         // Proxy server port
	ProxyUsername string    `json:"proxy_username" db:"proxy_username"` // Proxy authentication username
	ProxyPassword string    `json:"proxy_password" db:"proxy_password"` // Proxy authentication password
	CreatedAt     time.Time `json:"created_at" db:"created_at"`
}

// GroupRoute is a global routing pin (table group_routes, migration 0039): the groups its
// patterns want are fetched only from ProviderID, never from any other provider.
type GroupRoute struct {
	ID         int64     `json:"id" db:"id"`
	Patterns   string    `json:"patterns" db:"patterns"`       // same syntax as Provider.Routing
	ProviderID int64     `json:"provider_id" db:"provider_id"` // providers.id (no cascade)
	Priority   int       `json:"priority" db:"priority"`       // lower first among the pins of one group
	Enabled    bool      `json:"enabled" db:"enabled"`
	Notes      string    `json:"notes" db:"notes"`
	CreatedAt  time.Time `json:"created_at" db:"created_at"`
}

// Newsgroup represents a subscribed newsgroup
type Newsgroup struct {
	ID           int64  `json:"id" db:"id"`
	Name         string `json:"name" db:"name"`
	Active       bool   `json:"active" db:"active"`
	Description  string `json:"description" db:"description"`
	LastArticle  int64  `json:"last_article" db:"last_article"`
	MessageCount int64  `json:"message_count" db:"message_count"`
	ExpiryDays   int    `json:"expiry_days" db:"expiry_days"`
	MaxArticles  int    `json:"max_articles" db:"max_articles"`
	MaxArtSize   int    `json:"max_art_size" db:"max_art_size"`
	Hierarchy    string `json:"hierarchy" db:"hierarchy"` // Extracted hierarchy for efficient queries
	// NNTP-specific fields
	HighWater int       `json:"high_water" db:"high_water"`
	LowWater  int       `json:"low_water" db:"low_water"`
	Status    string    `json:"status" db:"status"`
	CreatedAt time.Time `json:"created_at" db:"created_at"`
	UpdatedAt time.Time `json:"updated_at" db:"updated_at"`
}

// Overview represents XOVER data for fast group listing
// downloaded: 0 = not downloaded, 1 = downloaded
// Add 'Downloaded' field for tracking download status
// Add Sanitized flag for consistent sanitization
type Overview struct {
	ArticleNum  int64             `json:"article_num" db:"article_num"`
	Subject     string            `json:"subject" db:"subject"`
	FromHeader  string            `json:"from_header" db:"from_header"`
	DateSent    time.Time         `json:"date_sent" db:"date_sent"`
	DateString  string            `json:"date_string" db:"date_string"`
	MessageID   string            `json:"message_id" db:"message_id"`
	References  string            `json:"references" db:"references"`
	Bytes       int               `json:"bytes" db:"bytes"`
	Lines       int               `json:"lines" db:"lines"`
	ReplyCount  int               `json:"reply_count" db:"reply_count"`
	Downloaded  int               `json:"downloaded" db:"downloaded"` // 0 = not downloaded, 1 = downloaded
	Spam        int               `json:"spam" db:"spam"`             // Spam flag counter
	Hide        int               `json:"hide" db:"hide"`             // Hide flag counter
	Sanitized   bool              `json:"-" db:"-"`
	ArticleNums map[*string]int64 `json:"-" db:"-"` // key is newsgroup pointer, value is article number
}

// User represents a web user account
type User struct {
	ID               int64      `json:"id" db:"id"`
	Username         string     `json:"username" db:"username"`
	Email            string     `json:"email" db:"email"`
	PasswordHash     string     `json:"password_hash" db:"password_hash"`
	DisplayName      string     `json:"display_name" db:"display_name"`
	SessionID        string     `json:"session_id" db:"session_id"`                 // hex(sha256) of the active session token - see database.HashSessionToken; never the cookie value
	LastLoginIP      string     `json:"last_login_ip" db:"last_login_ip"`           // IP of last login (for logging only)
	SessionExpiresAt *time.Time `json:"session_expires_at" db:"session_expires_at"` // Session expiration (sliding)
	LoginAttempts    int        `json:"login_attempts" db:"login_attempts"`         // Failed login attempts counter
	Verified         int        `json:"verified" db:"verified"`                     // User verification status (0|1)
	Disabled         int        `json:"disabled" db:"disabled"`                     // User disabled status (0|1)
	NoPosting        int        `json:"no_posting" db:"no_posting"`                 // Posting restriction (0|1)
	PostCount        int        `json:"post_count" db:"post_count"`                 // User's post count
	LastPostUnix     int64      `json:"lastpost_unix" db:"lastpost_unix"`           // Last post timestamp (Unix)
	CreatedAt        time.Time  `json:"created_at" db:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at" db:"updated_at"`
}

// Session represents a user session
type Session struct {
	ID        string    `json:"id" db:"id"`
	UserID    int64     `json:"user_id" db:"user_id"`
	CreatedAt time.Time `json:"created_at" db:"created_at"`
	ExpiresAt time.Time `json:"expires_at" db:"expires_at"`
}

// UserPermission represents a permission granted to a user
type UserPermission struct {
	ID         int64     `json:"id" db:"id"`
	UserID     int64     `json:"user_id" db:"user_id"`
	Permission string    `json:"permission" db:"permission"`
	GrantedAt  time.Time `json:"granted_at" db:"granted_at"`
}

// Article represents a newsgroup article (per-group DB)
type Article struct {
	GetDataFunc func(what string, group string) string `json:"-" db:"-"`
	Mux         sync.RWMutex                           `json:"-" db:"-"`
	DBArtNum    int64                                  `json:"dbarticle_num" db:"article_num"`
	MessageID   string                                 `json:"message_id" db:"message_id"`
	Subject     string                                 `json:"subject" db:"subject"`
	FromHeader  string                                 `json:"from_header" db:"from_header"`
	DateSent    time.Time                              `json:"date_sent" db:"date_sent"`
	DateString  string                                 `json:"date_string" db:"date_string"`
	References  string                                 `json:"references" db:"references"`
	Bytes       int                                    `json:"bytes" db:"bytes"`
	Lines       int                                    `json:"lines" db:"lines"`
	ReplyCount  int                                    `json:"reply_count" db:"reply_count"`
	HeadersJSON string                                 `json:"headers_json" db:"headers_json"`
	BodyText    string                                 `json:"body_text" db:"body_text"`
	Path        string                                 `json:"path" db:"path"` // headers network path
	ImportedAt  time.Time                              `json:"imported_at" db:"imported_at"`
	Spam        int                                    `json:"spam" db:"spam"` // Simple spam counter
	Hide        int                                    `json:"hide" db:"hide"` // Simple hide counter
	Sanitized   bool                                   `json:"-" db:"-"`
	BodyMissing bool                                   `json:"-" db:"-"` // NNTP reader saw a NULL body_text
	MsgIdItem   *history.MessageIdItem                 `json:"-" db:"-"` // Cached MessageIdItem for history lookups

	// Temporary fields for parsing - not stored in database
	Headers       map[string][]string `json:"-" db:"-"` // Raw headers during parsing
	ArticleNums   map[*string]int64   `json:"-" db:"-"` // key is newsgroup pointer, value is article number
	NNTPhead      []string            `json:"-" db:"-"` // used for peering
	TransitBody   *TransitBody        `json:"-" db:"-"` // only for pure NNTP relay, immutable after intake
	NNTPbody      []string            `json:"-" db:"-"` // used for peering
	IsThrRoot     bool                `json:"-" db:"-"` // used in db_batch
	IsReply       bool                `json:"-" db:"-"` // used in db_batch
	RefSlice      []string            `json:"-" db:"-"` // Parsed references for threading
	NewsgroupsPtr []*string           `json:"-" db:"-"` // Parsed newsgroup for threading
	ProcessQueue  chan *string        `json:"-" db:"-"` // newsgroup ptr for batching
	Posted        bool                `json:"-" db:"-"` // set by the NNTP POST handler: injected here (proto-article)
	// IntakeHeaderCheck is the header_check of the peer that fed this article
	// ("relay" or "strict", plan e2e-gap-tests D1/D4); "" and every POST are strict.
	IntakeHeaderCheck string `json:"-" db:"-"`
	// IntakeWireSize is the size of the article as it arrived (common.WireArticleSize of the
	// un-stuffed lines, taken before the server prepended its Path identity or injected the
	// headers of a POST); 0 = unknown, the intake then measures the stored block.
	IntakeWireSize int  `json:"-" db:"-"`
	FeedOut        bool `json:"-" db:"-"` // plan nntp-peering: queue this article for the peers once it is committed (set by Processor.ProcessArticle for a non-bulk intake: IHAVE/TAKETHIS/POST, and for web posts (Posted); never for fetched or imported articles)
	FeedStored     bool `json:"-" db:"-"` // plan nntp-peering: some group's batch really inserted this article's row (db_batch.go); an article every group ignored as a stored duplicate is new to none of them and is not fed
	// PathFromLocalCopy marks fetcher crossposts copied from another local group.
	PathFromLocalCopy bool `json:"-" db:"-"`
	// PathCrossposted marks bulk intake with multiple groups in the source header.
	PathCrossposted bool `json:"-" db:"-"`

	IntakePath string `json:"-" db:"-"` // peer Path before this server prepends its identity

	// HistoryReservation belongs to the single group batch of an mbox import.
	HistoryReservation *history.ArticleReservation `json:"-" db:"-"`
}

var ArticlePool = make(chan *Article, 128*1024)

func NewArticle() *Article {
	select {
	case art := <-ArticlePool:
		return art
	default:
		return &Article{}
	}
}

func RecycleArticles(arts []*Article) {
	for _, art := range arts {
		RecycleArticle(art)
	}
}

func RecycleArticle(art *Article) {
	// Clear fields to avoid memory leaks
	art.GetDataFunc = nil
	art.DBArtNum = 0
	art.MessageID = ""
	art.Subject = ""
	art.FromHeader = ""
	art.DateSent = time.Time{}
	art.DateString = ""
	art.References = ""
	art.Bytes = 0
	art.Lines = 0
	art.ReplyCount = 0
	art.HeadersJSON = ""
	art.BodyText = ""
	art.BodyMissing = false
	art.Path = ""
	art.ImportedAt = time.Time{}
	art.Spam = 0
	art.Hide = 0
	art.Sanitized = false
	art.MsgIdItem = nil
	art.Headers = nil
	art.ArticleNums = nil
	art.NNTPhead = nil
	art.NNTPbody = nil
	art.TransitBody = nil
	art.IsThrRoot = false
	art.IsReply = false
	art.RefSlice = nil
	art.NewsgroupsPtr = nil
	art.ProcessQueue = nil
	art.Posted = false
	art.IntakeHeaderCheck = ""
	art.IntakeWireSize = 0
	art.IntakePath = ""
	art.FeedOut = false
	art.FeedStored = false
	art.PathFromLocalCopy = false
	art.PathCrossposted = false
	art.HistoryReservation = nil

	select {
	case ArticlePool <- art:
		// Successfully recycled
	default:
		// Pool is full, let it be garbage collected
		//log.Printf("Warning: ArticlePool is full, discarding article to be garbage collected")
	}
}

// GetData returns derived article data for templates. "parent_URL" and "references_URLs"
// link to the message-id page of the last (most immediate) reference; group and message-id
// are path-escaped, so '?', '#', '%', ' ' and '/' in an RFC 5536 message-id stay inside the
// {messageId} segment (A-web-18; '/' stays inside the segment because ServeMux unescapes path values). '+' is escaped as %2B
// too, so the link does not depend on how the router treats a literal '+'.
func (a *Article) GetData(what string, group string) string {
	if a == nil {
		return ""
	}
	switch what {
	case "path":
		return a.Path
	case "references_URLs", "parent_URL":
		// Get the last (most immediate) parent reference
		refs := strings.Fields(a.References)
		if len(refs) == 0 {
			return ""
		}
		parentRef := refs[len(refs)-1]
		escapePathSegment := func(s string) string { return strings.ReplaceAll(url.PathEscape(s), "+", "%2B") }
		return fmt.Sprintf("/groups/%s/message/%s", escapePathSegment(group), escapePathSegment(parentRef))
	}

	return ""
}

// Thread represents a parent/child relationship for threading
type Thread struct {
	ID            int    `json:"id" db:"id"`
	RootArticle   int64  `json:"root_article" db:"root_article"`
	ParentArticle *int64 `json:"parent_article" db:"parent_article"` // Pointer for NULL values
	ChildArticle  int64  `json:"child_article" db:"child_article"`
	Depth         int    `json:"depth" db:"depth"`
	ThreadOrder   int    `json:"thread_order" db:"thread_order"`
}

// ForumThread represents a complete thread with root article and replies
type ForumThread struct {
	RootArticle  *Overview   `json:"thread_root"`   // The original post
	Replies      []*Overview `json:"replies"`       // All replies in flat list
	MessageCount int         `json:"message_count"` // Total messages in thread
	LastActivity time.Time   `json:"last_activity"` // Most recent activity
}

func (f *ForumThread) PrintLastActivity() string {
	// This function returns a human-readable time difference from now
	if f.LastActivity.IsZero() {
		return "never"
	}

	diff := time.Since(f.LastActivity)
	totalDays := int(diff.Hours() / 24)

	if diff < time.Minute {
		return fmt.Sprintf("%d seconds ago", int(diff.Seconds()))
	} else if diff < time.Hour {
		return fmt.Sprintf("%d minutes ago", int(diff.Minutes()))
	} else if diff < 24*time.Hour {
		return fmt.Sprintf("%d hours ago", int(diff.Hours()))
	} else if totalDays < 30 {
		return fmt.Sprintf("%d days ago", totalDays)
	} else if totalDays < 365 {
		months := totalDays / 30
		remainingDays := totalDays % 30
		if remainingDays > 0 {
			if months == 1 {
				return fmt.Sprintf("1 Month %d Days ago", remainingDays)
			}
			return fmt.Sprintf("%d Months %d Days ago", months, remainingDays)
		} else {
			if months == 1 {
				return "1 Month ago"
			}
			return fmt.Sprintf("%d Months ago", months)
		}
	} else {
		years := totalDays / 365
		remainingDays := totalDays % 365
		months := remainingDays / 30
		if months > 0 {
			if years == 1 && months == 1 {
				return "1 Year 1 Month ago"
			} else if years == 1 {
				return fmt.Sprintf("1 Year %d Months ago", months)
			} else if months == 1 {
				return fmt.Sprintf("%d Years 1 Month ago", years)
			} else {
				return fmt.Sprintf("%d Years %d Months ago", years, months)
			}
		} else {
			if years == 1 {
				return "1 Year ago"
			}
			return fmt.Sprintf("%d Years ago", years)
		}
	}
}

// printLastActivityFromTime returns a human-readable time difference from now
// This helper function consolidates the common logic used by all PrintLastActivity methods
func printLastActivityFromTime(timestamp time.Time) string {
	if timestamp.IsZero() {
		return "never"
	}

	// Ensure we're working with UTC times for consistent calculation
	now := time.Now().UTC()
	timestampUTC := timestamp.UTC()
	diff := now.Sub(timestampUTC)
	totalDays := int(diff.Hours() / 24)

	if diff < time.Minute {
		return fmt.Sprintf("%d seconds ago", int(diff.Seconds()))
	} else if diff < time.Hour*2 {
		return fmt.Sprintf("%d minutes ago", int(diff.Minutes()))
	} else if diff < 48*time.Hour {
		return fmt.Sprintf("%d hours ago", int(diff.Hours()))
	} else if totalDays < 365 {
		return fmt.Sprintf("%d days ago", totalDays)
	} else {
		years := totalDays / 365
		remainingDays := totalDays % 365
		months := remainingDays / 30
		if months > 0 {
			if years == 1 && months == 1 {
				return "1 Year 1 Month ago"
			} else if years == 1 {
				return fmt.Sprintf("1 Year %d Months ago", months)
			} else if months == 1 {
				return fmt.Sprintf("%d Years 1 Month ago", years)
			} else {
				return fmt.Sprintf("%d Years %d Months ago", years, months)
			}
		} else {
			if years == 1 {
				return "1 Year ago"
			}
			return fmt.Sprintf("%d Years ago", years)
		}
	}
}

// PrintLastActivity returns a human-readable time difference from now for newsgroups
func (n *Newsgroup) PrintLastActivity() string {
	return printLastActivityFromTime(n.UpdatedAt)
}

// PrintLastActivity returns a human-readable time difference from now for hierarchies
func (h *Hierarchy) PrintLastActivity() string {
	return printLastActivityFromTime(h.LastUpdated)
}

// PrintLastActivity returns a human-readable time difference from now for section groups
func (sg *SectionGroup) PrintLastActivity() string {
	return printLastActivityFromTime(sg.UpdatedAt)
}

// PaginatedResponse represents a paginated API response
type PaginatedResponse struct {
	Data       interface{} `json:"data"`
	Page       int         `json:"page"`
	PageSize   int         `json:"page_size"`
	TotalCount int         `json:"total_count"`
	TotalPages int         `json:"total_pages"`
	HasNext    bool        `json:"has_next"`
	HasPrev    bool        `json:"has_prev"`
}

// PaginationInfo represents pagination information for templates
type PaginationInfo struct {
	CurrentPage int
	PageSize    int
	TotalCount  int
	TotalPages  int
	// LinkablePages is the highest page the server will actually serve, for listings whose
	// ?page= is clamped to a maximum OFFSET (article listings cap it, because turning a page
	// number into a cursor is a deep OFFSET scan). Zero means "not clamped": templates then
	// link up to TotalPages. Templates must use LastLinkablePage()/IsClamped() rather than
	// TotalPages, or a "Last" link promises a page the handler silently serves as another
	// one (D1).
	LinkablePages int
	HasNext       bool
	HasPrev       bool
	NextPage      int
	PrevPage      int
	Sort          string // ?sort= of the page links; empty for the listing's default order
}

// LastLinkablePage returns the highest page number a template may link to.
func (p *PaginationInfo) LastLinkablePage() int {
	if p == nil {
		return 1
	}
	if p.LinkablePages > 0 && p.LinkablePages < p.TotalPages {
		return p.LinkablePages
	}
	return p.TotalPages
}

// IsClamped reports whether the listing has more pages than the server will serve by page
// number, so the info text can say so instead of the links promising them.
func (p *PaginationInfo) IsClamped() bool {
	return p != nil && p.LinkablePages > 0 && p.TotalPages > p.LinkablePages
}

// NewPaginationInfo creates pagination info.
// maxOffset is optional: a caller whose ?page= is clamped to a maximum OFFSET passes that
// maximum (the same value it gives the clamp), and the pages above maxOffset/pageSize+1 are
// then not linkable. Callers that pass nothing behave exactly as before.
func NewPaginationInfo(page, pageSize, totalCount int, maxOffset ...int) *PaginationInfo {
	// Callers pass a page size from a package var, so guard the division: pageSize 0 would
	// panic here rather than in the caller's slice, which is easy to miss.
	if pageSize < 1 {
		pageSize = 1
	}
	totalPages := (totalCount + pageSize - 1) / pageSize
	if totalPages == 0 {
		totalPages = 1
	}

	// Mirror internal/web.clampOffsetPage: it allows 1..maxOffset/pageSize+1.
	linkablePages := 0
	if len(maxOffset) > 0 && maxOffset[0] > 0 {
		linkablePages = maxOffset[0]/pageSize + 1
	}
	lastLinkable := totalPages
	if linkablePages > 0 && linkablePages < totalPages {
		lastLinkable = linkablePages
	}

	return &PaginationInfo{
		CurrentPage:   page,
		PageSize:      pageSize,
		TotalCount:    totalCount,
		TotalPages:    totalPages,
		LinkablePages: linkablePages,
		// Not page < totalPages: beyond the clamp the next page number comes back as the
		// current one, so there is nothing to link.
		HasNext:  page < lastLinkable,
		HasPrev:  page > 1,
		NextPage: page + 1,
		PrevPage: page - 1,
	}
}

// ReferenceCount returns the number of references in the References field
// This represents how many articles this one is replying to, not how many replies it has
func (o *Overview) ReferenceCount() int {
	if o.References == "" {
		return 0
	}

	// Split by whitespace and count non-empty Message-IDs
	refs := strings.Fields(o.References)
	return len(refs)
}

// Section represents a RockSolid Light section (from menu.conf)
type Section struct {
	ID               int       `json:"id" db:"id"`
	Name             string    `json:"name" db:"name"`
	DisplayName      string    `json:"display_name" db:"display_name"`
	Description      string    `json:"description" db:"description"`
	ShowInHeader     bool      `json:"show_in_header" db:"show_in_header"`
	EnableLocalSpool bool      `json:"enable_local_spool" db:"enable_local_spool"`
	SortOrder        int       `json:"sort_order" db:"sort_order"`
	CreatedAt        time.Time `json:"created_at" db:"created_at"`
	GroupCount       int       `json:"group_count" db:"group_count"` // Number of newsgroups assigned to this section
}

// SectionGroup represents a newsgroup assigned to a section
type SectionGroup struct {
	ID               int       `json:"id" db:"id"`
	SectionID        int       `json:"section_id" db:"section_id"`
	NewsgroupName    string    `json:"newsgroup_name" db:"newsgroup_name"`
	GroupDescription string    `json:"group_description" db:"group_description"`
	SortOrder        int       `json:"sort_order" db:"sort_order"`
	IsCategoryHeader bool      `json:"is_category_header" db:"is_category_header"`
	CreatedAt        time.Time `json:"created_at" db:"created_at"`

	// Activity fields (populated when joining with newsgroups table)
	UpdatedAt    time.Time `json:"updated_at" db:"updated_at"`
	MessageCount int       `json:"message_count" db:"message_count"`
	LastArticle  int       `json:"last_article" db:"last_article"`
}

// ActiveNewsgroup represents a newsgroup in the active.db
type ActiveNewsgroup struct {
	GroupID      int       `db:"group_id" json:"group_id"`
	GroupName    string    `db:"group_name" json:"group_name"`
	Description  string    `db:"description" json:"description"`
	HighWater    int       `db:"high_water" json:"high_water"`
	LowWater     int       `db:"low_water" json:"low_water"`
	MessageCount int       `db:"message_count" json:"message_count"`
	Status       string    `db:"status" json:"status"`
	CreatedAt    time.Time `db:"created_at" json:"created_at"`
	UpdatedAt    time.Time `db:"updated_at" json:"updated_at"`
}

// GroupStatus constants for ActiveNewsgroup
const (
	StatusActive    = "y" // Active - posting allowed
	StatusNoPost    = "n" // No posting allowed
	StatusModerated = "m" // Moderated
	StatusDisabled  = "x" // Disabled
)

type APIToken struct {
	ID         int       `json:"id" db:"id"`
	APIToken   string    `json:"apitoken" db:"apitoken"`   // Unique token string
	OwnerName  string    `json:"ownername" db:"ownername"` // Name of the owner (system or user)
	OwnerID    int       `json:"ownerid" db:"ownerid"`     // 0 for system tokens, >0 for user IDs
	CreatedAt  time.Time `json:"created_at" db:"created_at"`
	LastUsedAt time.Time `json:"last_used_at" db:"last_used_at"`
	ExpiresAt  time.Time `json:"expires_at" db:"expires_at"`
	IsEnabled  bool      `json:"is_enabled" db:"is_enabled"`   // Administrative control
	UsageCount int       `json:"usage_count" db:"usage_count"` // Number of times used
}

// AIModel represents an AI model configuration for chat functionality
type AIModel struct {
	ID              int       `json:"id" db:"id"`
	PostKey         string    `json:"post_key" db:"post_key"`                   // Key used in frontend forms (e.g. "gemma3_12b")
	OllamaModelName string    `json:"ollama_model_name" db:"ollama_model_name"` // Real Ollama model name (e.g. "gemma3:12b")
	DisplayName     string    `json:"display_name" db:"display_name"`           // User-friendly name (e.g. "Gemma 3 12B")
	Description     string    `json:"description" db:"description"`             // Short description for users
	IsActive        bool      `json:"is_active" db:"is_active"`                 // Admin can enable/disable
	IsDefault       bool      `json:"is_default" db:"is_default"`               // Default selection for new chats
	SortOrder       int       `json:"sort_order" db:"sort_order"`               // Display order in UI
	CreatedAt       time.Time `json:"created_at" db:"created_at"`
	UpdatedAt       time.Time `json:"updated_at" db:"updated_at"`
}

// NNTPUser represents an NNTP-specific user account for newsreader clients
type NNTPUser struct {
	ID        int        `json:"id" db:"id"`
	Username  string     `json:"username" db:"username"`
	Password  string     `json:"password" db:"password"` // Plain text or hashed, depending on implementation
	MaxConns  int        `json:"maxconns" db:"maxconns"`
	Posting   bool       `json:"posting" db:"posting"`
	WebUserID int64      `json:"web_user_id" db:"web_user_id"` // Optional mapping to web user (0 = no mapping)
	CreatedAt time.Time  `json:"created_at" db:"created_at"`
	UpdatedAt time.Time  `json:"updated_at" db:"updated_at"`
	LastLogin *time.Time `json:"last_login" db:"last_login"`
	IsActive  bool       `json:"is_active" db:"is_active"`
}

// Peer is a news server that may feed us and that we may feed (table peers, plan nntp-peering).
// InPasswordHash is a bcrypt hash and never shown back; OutPassword is sent to the remote and
// stored as given.
type Peer struct {
	ID             int64     `json:"id" db:"id"`
	Name           string    `json:"name" db:"name"`
	PathToken      string    `json:"path_token" db:"path_token"`     // the peer's Path identity
	Hosts          string    `json:"hosts" db:"hosts"`               // comma list: hostname, IP, CIDR; empty = AUTHINFO only
	InUsername     string    `json:"in_username" db:"in_username"`   // optional AUTHINFO login of the peer
	InPasswordHash string    `json:"-" db:"in_password_hash"`        // bcrypt
	InPatterns     string    `json:"in_patterns" db:"in_patterns"`   // wildmat list the peer may send us
	InMaxSize      int64     `json:"in_max_size" db:"in_max_size"`   // largest article we take from the peer (bytes, 0 = server limit)
	HeaderCheck    string    `json:"header_check" db:"header_check"` // header rules of IHAVE/TAKETHIS from this peer: "relay" (innd, default) or "strict" (nnrpd)
	OutEnabled     bool      `json:"out_enabled" db:"out_enabled"`   // we feed this peer
	OutHost        string    `json:"out_host" db:"out_host"`
	OutPort        int       `json:"out_port" db:"out_port"`
	OutTLS         bool      `json:"out_tls" db:"out_tls"`
	OutUsername    string    `json:"out_username" db:"out_username"`
	OutPassword    string    `json:"-" db:"out_password"`
	OutPatterns    string    `json:"out_patterns" db:"out_patterns"` // wildmat list we send
	OutFlags       string    `json:"out_flags" db:"out_flags"`       // INN newsfeeds flag subset
	OutExcludes    string    `json:"out_excludes" db:"out_excludes"` // comma list of Path identities: a Path naming one is not fed (INN newsfeeds exclude)
	MaxConns       int       `json:"max_conns" db:"max_conns"`       // outgoing connections
	MaxConnsIn     int       `json:"max_conns_in" db:"max_conns_in"` // inbound connections (0 = unlimited)
	StandbyFor     int64     `json:"standby_for" db:"standby_for"`   // id of the peer whose queue we send while it is down (0 = none)
	Enabled        bool      `json:"enabled" db:"enabled"`
	Notes          string    `json:"notes" db:"notes"`
	CreatedAt      time.Time `json:"created_at" db:"created_at"`
	UpdatedAt      time.Time `json:"updated_at" db:"updated_at"`
}

// NNTPSession represents an active NNTP connection session
type NNTPSession struct {
	ID           int       `json:"id" db:"id"`
	UserID       int       `json:"user_id" db:"user_id"`
	ConnectionID string    `json:"connection_id" db:"connection_id"`
	RemoteAddr   string    `json:"remote_addr" db:"remote_addr"`
	StartedAt    time.Time `json:"started_at" db:"started_at"`
	LastActivity time.Time `json:"last_activity" db:"last_activity"`
	IsActive     bool      `json:"is_active" db:"is_active"`
}

// Setting represents a system configuration setting
type Setting struct {
	Key   string `json:"key" db:"key"`
	Value string `json:"value" db:"value"`
}

// SiteNews represents a site news item
type SiteNews struct {
	ID            int       `json:"id" db:"id"`
	Subject       string    `json:"subject" db:"subject"`
	Content       string    `json:"content" db:"content"`
	DatePublished time.Time `json:"date_published" db:"date_published"`
	IsVisible     bool      `json:"is_visible" db:"is_visible"`
	CreatedAt     time.Time `json:"created_at" db:"created_at"`
	UpdatedAt     time.Time `json:"updated_at" db:"updated_at"`
}

// SpamTracking represents spam tracking for an article in the main database
type SpamTracking struct {
	ID          int   `json:"id" db:"id"`
	NewsgroupID int   `json:"newsgroup_id" db:"newsgroup_id"`
	ArticleNum  int64 `json:"article_num" db:"article_num"`
}

// CronJob represents a scheduled job configuration
type CronJob struct {
	ID              int64      `json:"id" db:"id"`
	Name            string     `json:"name" db:"name"`
	Command         string     `json:"command" db:"command"`
	IntervalMinutes int        `json:"interval_minutes" db:"interval_minutes"`
	StartHourMinute string     `json:"start_hour_minute" db:"start_hour_minute"`
	Enabled         bool       `json:"enabled" db:"enabled"`
	LastRun         *time.Time `json:"last_run" db:"last_run"`
	RunCount        int        `json:"run_count" db:"run_count"`
	CreatedAt       time.Time  `json:"created_at" db:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at" db:"updated_at"`
}
