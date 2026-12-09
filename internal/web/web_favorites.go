package web

// Favorite newsgroups (plan web-redesign): GET /favorites (management page that works without
// JavaScript) and the POST /favorites/* forms. Logged-in users keep their favorites in the main
// DB (user_favorite_groups, internal/database/user_favorites.go); guests keep them in the
// browser (localStorage, static/js/favorites.js) and can import them after logging in.
//
// Every POST is application/x-www-form-urlencoded (multipart bodies get 415 from the router) and
// cross-site POSTs are refused with 403 by the CrossOriginProtection around the router
// (rootHandler). Without a session a POST redirects to the login page and writes nothing. A
// POST answers 303 to its "return" field (through safeRedirect); notes travel in the query of
// that redirect (?fav=full, ?fav_imported=1), never as a flash.

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"

	"github.com/go-while/go-pugleaf/internal/database"
)

const (
	// maxFavImportNames is the most group names one POST /favorites/import may carry.
	maxFavImportNames = 500
	// maxFavNameLen is the longest group name a favorites form accepts (bytes).
	maxFavNameLen = 255
	// ctxKeyFavorites memoizes the logged-in user's favorites for one request (favStarData).
	ctxKeyFavorites = "pugleaf.favorites"
)

// Query keys of the notes a favorites redirect carries.
const (
	favNoteKey     = "fav"          // "full": the list holds MaxFavoriteGroups, a group did not fit
	favImportedKey = "fav_imported" // "1": an import ran; favorites.js clears the browser's list
)

// FavStarData is the data of the "fav_star" template (fav_star.html): the star button of one
// group. Build it with favStarData.
type FavStarData struct {
	Group      string // newsgroup name
	IsFavorite bool   // the logged-in user has the group in their favorites
	LoggedIn   bool   // false: favorites.js toggles the group in localStorage
	ReturnTo   string // local URL the form returns to (and the guest login link's redirect)
}

// favoritesPageData is the data of favorites.html.
type favoritesPageData struct {
	TemplateData
	Rows     []favoritesRow // logged-in user's favorites in their order
	Count    int            // len(Rows)
	Max      int            // database.MaxFavoriteGroups
	Full     bool           // ?fav=full: a group did not fit
	Imported bool           // ?fav_imported=1: an import ran
	ReturnTo string         // where the page's forms return to
	LoginURL string         // guests: login link that comes back here
}

// favoritesRow is one favorite on the management page.
type favoritesRow struct {
	Pos          int // 1-based place in the list
	Name         string
	Description  string
	MessageCount int64
	Available    bool // the viewer may open the group (active, or any for admins)
	First, Last  bool // no "move up" / "move down" button
}

// setupFavoritesRoutes registers the favorites routes. It runs before the section fallback
// mux ("favorites" is in knownNonSectionPaths).
func (s *WebServer) setupFavoritesRoutes() {
	s.Router.GET("/favorites", s.favoritesPage)
	s.Router.POST("/favorites/add", s.favoritesAdd)
	s.Router.POST("/favorites/remove", s.favoritesRemove)
	s.Router.POST("/favorites/move", s.favoritesMove)
	s.Router.POST("/favorites/reorder", s.favoritesReorder)
	s.Router.POST("/favorites/import", s.favoritesImport)
}

// validFavGroupName reports whether name may be a newsgroup name: 1..maxFavNameLen bytes of
// [A-Za-z0-9.+-_&] (the charset of the shell and favorites.js). Others are never looked up.
func validFavGroupName(name string) bool {
	if name == "" || len(name) > maxFavNameLen {
		return false
	}
	for i := 0; i < len(name); i++ {
		b := name[i]
		if !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || strings.IndexByte(".+-_&", b) >= 0) {
			return false
		}
	}
	return true
}

// favUserFavorites returns the favorites of the request's user, read once per request.
func (s *WebServer) favUserFavorites(c *Context, userID int64) ([]*database.FavoriteGroup, error) {
	if v, ok := c.Get(ctxKeyFavorites); ok {
		if favs, ok := v.([]*database.FavoriteGroup); ok {
			return favs, nil
		}
	}
	favs, err := s.DB.GetFavoriteGroups(userID)
	if err != nil {
		return nil, err
	}
	if favs == nil {
		favs = []*database.FavoriteGroup{}
	}
	c.Set(ctxKeyFavorites, favs)
	return favs, nil
}

// favStarData builds the "fav_star" data of group for this request. The user's favorites are
// read at most once per request, however many stars a page shows.
func (s *WebServer) favStarData(c *Context, group string) FavStarData {
	d := FavStarData{Group: group, ReturnTo: safeRedirect(c.Request.URL.RequestURI())}
	session := s.getWebSession(c)
	if session == nil {
		return d
	}
	d.LoggedIn = true
	favs, err := s.favUserFavorites(c, session.UserID)
	if err != nil {
		log.Printf("[WEB]: favorites of user %d: %v", session.UserID, err)
		return d
	}
	for _, f := range favs {
		if f.Name == group {
			d.IsFavorite = true
			break
		}
	}
	return d
}

// favGroupID resolves name to its newsgroup id when the viewer may open the group: it exists
// and is active, or exists at all for admins (the rule of checkGroupAccess, without opening the
// group DB). ok is false when the name is invalid or no such group is visible (sql.ErrNoRows);
// any other database error is returned as err, so callers answer 500 instead of "not found".
func (s *WebServer) favGroupID(c *Context, name string) (id int64, ok bool, err error) {
	if !validFavGroupName(name) {
		return 0, false, nil
	}
	if s.isAdminRequest(c) {
		gid, err := s.DB.GetNewsgroupID(name)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, false, nil
		}
		if err != nil {
			return 0, false, fmt.Errorf("look up group %q: %w", name, err)
		}
		return int64(gid), true, nil
	}
	g, err := s.DB.GetActiveNewsgroupByName(name)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("look up active group %q: %w", name, err)
	}
	if g == nil {
		return 0, false, nil
	}
	return g.ID, true, nil
}

// favReturnURL is the redirect target of a favorites POST: the form's "return" field through
// safeRedirect, without old favorites notes, plus the given notes.
func favReturnURL(ret string, notes url.Values) string {
	target := safeRedirect(ret)
	u, err := url.Parse(target)
	if err != nil {
		return "/"
	}
	q := u.Query()
	if !q.Has(favNoteKey) && !q.Has(favImportedKey) && len(notes) == 0 {
		return target // keep the query exactly as given
	}
	q.Del(favNoteKey)
	q.Del(favImportedKey)
	for k, vs := range notes {
		q[k] = vs
	}
	u.RawQuery = q.Encode()
	return safeRedirect(u.String())
}

// favLoginURL is the login page that comes back to ret (a local URL) after logging in.
func favLoginURL(ret string) string {
	return "/login?redirect=" + url.QueryEscape(safeRedirect(ret))
}

// favSession returns the session of a favorites POST. Without one it answers 303 to the login
// page (coming back to the form's "return") and returns nil: nothing may be written then.
func (s *WebServer) favSession(c *Context) *SessionData {
	session := s.getWebSession(c)
	if session == nil {
		c.Redirect(http.StatusSeeOther, favLoginURL(c.PostForm("return")))
		return nil
	}
	return session
}

// favGroupNotFound answers a favorites form that names a group the viewer may not open.
func (s *WebServer) favGroupNotFound(c *Context) {
	s.renderError(c, http.StatusNotFound, "Group Not Found", "The requested newsgroup does not exist or is not active.")
}

// favWriteFailed answers a favorites form whose database write failed.
func (s *WebServer) favWriteFailed(c *Context, what string, userID int64, err error) {
	log.Printf("[WEB]: favorites: %s for user %d: %v", what, userID, err)
	s.renderError(c, http.StatusInternalServerError, "Could not update your favorites", publicErrorDetail)
}

// favOwnGroupID resolves name for remove and move: a group in the user's own favorites is found
// even when it became inactive (so it can still be removed). Any other name gets the access
// check, so the answer tells a non-admin nothing about inactive groups: ok false means
// "not found", isFav false with ok true means an accessible group that is not a favorite.
func (s *WebServer) favOwnGroupID(c *Context, userID int64, name string) (id int64, isFav, ok bool, err error) {
	favs, err := s.favUserFavorites(c, userID)
	if err != nil {
		return 0, false, false, err
	}
	for _, f := range favs {
		if f.Name == name {
			return f.NewsgroupID, true, true, nil
		}
	}
	id, ok, err = s.favGroupID(c, name)
	return id, false, ok, err
}

// favoritesPage serves GET /favorites: the user's favorites with move, remove and add forms,
// or for guests a page that favorites.js fills from the browser.
func (s *WebServer) favoritesPage(c *Context) {
	data := favoritesPageData{
		TemplateData: s.getBaseTemplateData(c, "Favorites"),
		Max:          database.MaxFavoriteGroups,
		Full:         c.Query(favNoteKey) == "full",
		Imported:     c.Query(favImportedKey) == "1",
		ReturnTo:     "/favorites",
		LoginURL:     favLoginURL("/favorites"),
	}
	if session := s.getWebSession(c); session != nil {
		favs, err := s.favUserFavorites(c, session.UserID)
		if err != nil {
			log.Printf("[WEB]: favorites page of user %d: %v", session.UserID, err)
			s.renderError(c, http.StatusInternalServerError, "Could not load your favorites", publicErrorDetail)
			return
		}
		admin := s.isAdminRequest(c)
		for i, f := range favs {
			row := favoritesRow{Pos: i + 1, Name: f.Name, Available: f.Active || admin, First: i == 0, Last: i == len(favs)-1}
			if row.Available {
				row.Description = f.Description
				row.MessageCount = f.MessageCount
			}
			data.Rows = append(data.Rows, row)
		}
		data.Count = len(data.Rows)
	}
	s.renderPage(c, http.StatusOK, data, "favorites.html")
}

// favoritesAdd serves POST /favorites/add (group, return).
func (s *WebServer) favoritesAdd(c *Context) {
	session := s.favSession(c)
	if session == nil {
		return
	}
	id, ok, err := s.favGroupID(c, c.PostForm("group"))
	if err != nil {
		s.favWriteFailed(c, "add", session.UserID, err)
		return
	}
	if !ok {
		s.favGroupNotFound(c)
		return
	}
	err = s.DB.AddFavoriteGroup(session.UserID, id)
	if errors.Is(err, database.ErrFavoritesFull) {
		c.Redirect(http.StatusSeeOther, favReturnURL(c.PostForm("return"), url.Values{favNoteKey: {"full"}}))
		return
	}
	if err != nil {
		s.favWriteFailed(c, "add", session.UserID, err)
		return
	}
	c.Redirect(http.StatusSeeOther, favReturnURL(c.PostForm("return"), nil))
}

// favoritesRemove serves POST /favorites/remove (group, return).
func (s *WebServer) favoritesRemove(c *Context) {
	session := s.favSession(c)
	if session == nil {
		return
	}
	id, isFav, ok, err := s.favOwnGroupID(c, session.UserID, c.PostForm("group"))
	if err != nil {
		s.favWriteFailed(c, "remove", session.UserID, err)
		return
	}
	if !ok {
		s.favGroupNotFound(c)
		return
	}
	if isFav {
		if err := s.DB.RemoveFavoriteGroup(session.UserID, id); err != nil {
			s.favWriteFailed(c, "remove", session.UserID, err)
			return
		}
	}
	c.Redirect(http.StatusSeeOther, favReturnURL(c.PostForm("return"), nil))
}

// favoritesMove serves POST /favorites/move (group, dir=up|down, return).
func (s *WebServer) favoritesMove(c *Context) {
	session := s.favSession(c)
	if session == nil {
		return
	}
	var delta int
	switch c.PostForm("dir") {
	case "up":
		delta = -1
	case "down":
		delta = 1
	default:
		s.renderError(c, http.StatusBadRequest, "Invalid request", "dir must be up or down")
		return
	}
	id, isFav, ok, err := s.favOwnGroupID(c, session.UserID, c.PostForm("group"))
	if err != nil {
		s.favWriteFailed(c, "move", session.UserID, err)
		return
	}
	if !ok {
		s.favGroupNotFound(c)
		return
	}
	if isFav {
		if err := s.DB.MoveFavoriteGroup(session.UserID, id, delta); err != nil {
			s.favWriteFailed(c, "move", session.UserID, err)
			return
		}
	}
	c.Redirect(http.StatusSeeOther, favReturnURL(c.PostForm("return"), nil))
}

// favSplitNames returns the group names of the form fields key: every value, split at commas
// and whitespace (names contain neither), empty parts dropped. It returns at most limit+1 names,
// so the caller can tell "too many"; each value is still split completely before that check
// (strings.FieldsFunc), which the router's 1 MiB body cap bounds.
func favSplitNames(values []string, limit int) []string {
	var names []string
	for _, v := range values {
		for _, n := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\r' || r == '\n' }) {
			names = append(names, n)
			if len(names) > limit {
				return names
			}
		}
	}
	return names
}

// favoritesReorder serves POST /favorites/reorder (order: group names in the new order, comma
// separated or repeated; return). Names that are not favorites are ignored, favorites not named
// keep their order after the named ones.
func (s *WebServer) favoritesReorder(c *Context) {
	session := s.favSession(c)
	if session == nil {
		return
	}
	names := favSplitNames(c.PostFormArray("order"), database.MaxFavoriteGroups)
	if len(names) > database.MaxFavoriteGroups {
		s.renderError(c, http.StatusBadRequest, "Invalid request", "too many groups in order")
		return
	}
	favs, err := s.favUserFavorites(c, session.UserID)
	if err != nil {
		s.favWriteFailed(c, "reorder", session.UserID, err)
		return
	}
	byName := make(map[string]int64, len(favs))
	for _, f := range favs {
		byName[f.Name] = f.NewsgroupID
	}
	ids := make([]int64, 0, len(names))
	for _, n := range names {
		if id, ok := byName[n]; ok {
			ids = append(ids, id)
		}
	}
	if len(ids) > 0 {
		if err := s.DB.SetFavoriteOrder(session.UserID, ids); err != nil {
			s.favWriteFailed(c, "reorder", session.UserID, err)
			return
		}
	}
	c.Redirect(http.StatusSeeOther, favReturnURL(c.PostForm("return"), nil))
}

// favoritesImport serves POST /favorites/import (groups: names, repeated or comma separated, at
// most maxFavImportNames; return). Invalid, unknown and (for non-admins) inactive groups and
// repeats are skipped; the rest are appended in their order while the list has room. The
// redirect carries fav_imported=1, and fav=full when some did not fit.
func (s *WebServer) favoritesImport(c *Context) {
	session := s.favSession(c)
	if session == nil {
		return
	}
	names := favSplitNames(c.PostFormArray("groups"), maxFavImportNames)
	if len(names) > maxFavImportNames {
		s.renderError(c, http.StatusBadRequest, "Invalid request", "too many groups to import")
		return
	}
	favs, err := s.favUserFavorites(c, session.UserID)
	if err != nil {
		s.favWriteFailed(c, "import", session.UserID, err)
		return
	}
	have := make(map[string]bool, len(favs)+len(names))
	for _, f := range favs {
		have[f.Name] = true
	}
	var ids []int64
	for _, n := range names {
		if have[n] {
			continue // already a favorite, or a repeat
		}
		have[n] = true
		id, ok, err := s.favGroupID(c, n)
		if err != nil {
			// Abort the whole import: no fav_imported redirect, so favorites.js keeps the
			// browser's list for another try.
			s.favWriteFailed(c, "import", session.UserID, err)
			return
		}
		if ok {
			ids = append(ids, id)
		}
	}
	notes := url.Values{favImportedKey: {"1"}}
	if len(ids) > 0 {
		added, err := s.DB.ImportFavoriteGroups(session.UserID, ids)
		if err != nil {
			s.favWriteFailed(c, "import", session.UserID, err)
			return
		}
		if added < len(ids) {
			notes.Set(favNoteKey, "full")
		}
	}
	c.Redirect(http.StatusSeeOther, favReturnURL(c.PostForm("return"), notes))
}
