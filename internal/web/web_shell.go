package web

// The page shell (plan web-redesign): header, sidebar and footer of base.html. buildShell fills
// ShellData once per page from the request; base.html reads only .Shell (and the TemplateData
// fields it always had), never the flash messages, so rendering the shell consumes nothing.

import (
	"log"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/database"
)

// shellHierarchyLimit is how many hierarchies the sidebar lists (the largest by group count,
// shown by name); the rest are one click away on /hierarchies.
const shellHierarchyLimit = 40

// shellHierTTL is how long the sidebar's hierarchy list is reused before it is read again.
const shellHierTTL = time.Minute

// shellHierEntry is the cached sidebar hierarchy list (WebServer.shellHier).
type shellHierEntry struct {
	at    time.Time
	items []ShellNavItem // shared by every page: never modified after it is stored
}

// maxShellGroupName bounds the group name taken from the URL for the sidebar's ancestor chain.
const maxShellGroupName = 255

// ShellData is what base.html needs besides TemplateData.
type ShellData struct {
	Mode         string                    // "reader" or "admin" (the path starts with /admin)
	AdminNav     []ShellNavItem            // admin mode: the admin sections, the current one Active
	Favorites    []*database.FavoriteGroup // logged-in user's favorites (inactive ones only for admins)
	GuestFavs    bool                      // no session: favorites.js fills the guest list from localStorage
	Hierarchies  []ShellNavItem            // reader mode: top-level hierarchies
	CurrentGroup string                    // group named in the URL (/groups/<name>/...), or ""
	GroupPath    []ShellNavItem            // ancestors of CurrentGroup that have a hierarchy page
	ReturnTo     string                    // this page as a local URL, for login and favorites forms ("" on the auth pages)
	AssetVersion string                    // ?v= of the shell's static files (cache busting)
}

// ShellNavItem is one link of the sidebar.
type ShellNavItem struct {
	Href   string
	Label  string
	Icon   string // Bootstrap Icons name without the "bi-" prefix
	Active bool
	Count  int // groups of a hierarchy; 0 hides it
}

// adminNavItems are the admin sections in sidebar order: tab (query value of /admin?tab=) or a
// path of its own.
var adminNavItems = []struct{ tab, href, label, icon string }{
	{"settings", "/admin?tab=settings", "Settings", "gear"},
	{"providers", "/admin?tab=providers", "Providers", "hdd-network"},
	{"newsgroups", "/admin?tab=newsgroups", "Newsgroups", "collection"},
	{"sections", "/admin?tab=sections", "Sections", "tags"},
	{"sitenews", "/admin?tab=sitenews", "Site news", "newspaper"},
	{"users", "/admin?tab=users", "Users", "people"},
	{"spam", "/admin?tab=spam", "Spam", "shield-exclamation"},
	{"cleanfeed", "/admin?tab=cleanfeed", "Cleanfeed", "funnel"},
	{"apitokens", "/admin?tab=apitokens", "API tokens", "key"},
	{"nntpusers", "/admin?tab=nntpusers", "NNTP users", "person-badge"},
	{"", "/admin/peers", "Peers", "diagram-3"},
	{"", "/admin/peers/stats", "Peer stats", "graph-up"},
	{"aimodels", "/admin?tab=aimodels", "AI models", "cpu"},
	{"stats", "/admin?tab=stats", "Statistics", "bar-chart"},
	{"crons", "/admin?tab=crons", "Cron jobs", "clock-history"},
	{"postqueue", "/admin?tab=postqueue", "Post queue", "send"},
}

// buildShell fills the shell for the current request. user is nil for guests.
func (s *WebServer) buildShell(c *Context, user *AuthUser, isAdmin bool) *ShellData {
	path := c.Request.URL.Path
	sh := &ShellData{
		Mode:         "reader",
		ReturnTo:     safeRedirect(c.Request.URL.RequestURI()),
		AssetVersion: config.AppVersion,
	}
	if isAuthPath(path) {
		// The login and register pages keep their own redirect handling; a link back to them
		// would only echo their query string into the page.
		sh.ReturnTo = ""
	}
	if path == "/admin" || strings.HasPrefix(path, "/admin/") {
		sh.Mode = "admin"
		sh.AdminNav = adminNav(path, c.Query("tab"))
	} else {
		sh.Hierarchies = s.shellHierarchies()
	}
	if user == nil {
		sh.GuestFavs = true
	} else if favs, err := s.DB.GetFavoriteGroups(user.ID); err != nil {
		log.Printf("[WEB]: shell: favorites of user %d: %v", user.ID, err)
	} else {
		for _, f := range favs {
			if f.Active || isAdmin {
				sh.Favorites = append(sh.Favorites, f)
			}
		}
	}
	if g := shellGroupFromPath(path); g != "" {
		sh.CurrentGroup = g
		sh.GroupPath = groupAncestors(g)
	}
	return sh
}

// isAuthPath reports whether path is the login, register or logout page.
func isAuthPath(path string) bool {
	switch strings.TrimSuffix(path, "/") {
	case "/login", "/register", "/logout":
		return true
	}
	return false
}

// adminNav marks the current admin section: the tab of /admin (default settings) or the page.
func adminNav(path, tab string) []ShellNavItem {
	if path == "/admin" && tab == "" {
		tab = "settings"
	}
	items := make([]ShellNavItem, 0, len(adminNavItems))
	for _, it := range adminNavItems {
		active := false
		if it.tab != "" {
			active = path == "/admin" && tab == it.tab
		} else {
			active = path == it.href
		}
		items = append(items, ShellNavItem{Href: it.href, Label: it.label, Icon: it.icon, Active: active})
	}
	return items
}

// shellHierarchies returns the largest hierarchies (from the hierarchy cache), sorted by name.
// The list is reused for shellHierTTL (requests racing at expiry may each read it once); a
// failed read keeps the last list.
func (s *WebServer) shellHierarchies() []ShellNavItem {
	now := time.Now()
	old := s.shellHier.Load()
	if old != nil && now.Sub(old.at) < shellHierTTL {
		return old.items
	}
	hs, _, err := s.DB.GetHierarchiesPaginated(1, shellHierarchyLimit, "groups")
	if err != nil {
		log.Printf("[WEB]: shell: hierarchies: %v", err)
		if old != nil {
			s.shellHier.Store(&shellHierEntry{at: now, items: old.items})
			return old.items
		}
		return nil
	}
	items := make([]ShellNavItem, 0, len(hs))
	for _, h := range hs {
		if h == nil || h.Name == "" {
			continue
		}
		items = append(items, ShellNavItem{Href: "/hierarchy/" + url.PathEscape(h.Name), Label: h.Name, Icon: "folder", Count: h.GroupCount})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Label < items[j].Label })
	s.shellHier.Store(&shellHierEntry{at: now, items: items})
	return items
}

// shellGroupFromPath returns the group of /groups/<name>[/...] when it looks like a newsgroup
// name, else "". The name is only shown (escaped) and linked; access checks stay with the page.
func shellGroupFromPath(path string) string {
	rest, ok := strings.CutPrefix(path, "/groups/")
	if !ok {
		return ""
	}
	name, _, _ := strings.Cut(rest, "/")
	if name == "" || len(name) > maxShellGroupName {
		return ""
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune(".+-_&", r)) {
			return ""
		}
	}
	return name
}

// groupAncestors returns the hierarchy pages above group: for a.b.c.d these are /hierarchy/a,
// /hierarchy/a/b and /hierarchy/a/b/c. The hierarchy routes go four levels deep, so deeper
// ancestors are not linked.
func groupAncestors(group string) []ShellNavItem {
	parts := strings.Split(group, ".")
	var items []ShellNavItem
	for i := 1; i < len(parts) && i <= 4; i++ {
		if parts[i-1] == "" {
			return items
		}
		segs := make([]string, i)
		for j := 0; j < i; j++ {
			segs[j] = url.PathEscape(parts[j])
		}
		items = append(items, ShellNavItem{Href: "/hierarchy/" + strings.Join(segs, "/"), Label: strings.Join(parts[:i], ".")})
	}
	return items
}
