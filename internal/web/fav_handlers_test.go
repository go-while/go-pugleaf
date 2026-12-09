package web

// Tests of the favorites handlers (plan web-redesign, favorites-ui): GET /favorites for users and
// guests, POST /favorites/add|remove|move|reorder|import (login redirect without a write,
// cross-site 403 through rootHandler, group access, safeRedirect of "return", import limits,
// multipart 415), the fav_star template and favorites.js.
//
// Identifiers use the fav / TestFav prefix.

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/go-while/go-pugleaf/internal/database"
)

// favRoutes are the five POST routes of the favorites forms.
var favRoutes = []string{"/favorites/add", "/favorites/remove", "/favorites/move", "/favorites/reorder", "/favorites/import"}

// favNames returns the names of the user's favorites in their order.
func favNames(t *testing.T, userID int64) []string {
	t.Helper()
	favs, err := w0DB(t).GetFavoriteGroups(userID)
	if err != nil {
		t.Fatalf("GetFavoriteGroups %d: %v", userID, err)
	}
	names := []string{}
	for _, f := range favs {
		names = append(names, f.Name)
	}
	return names
}

// favRowsOf counts the favorites rows of a newsgroup over all users.
func favRowsOf(t *testing.T, group string) int {
	t.Helper()
	var n int
	if err := database.RetryableQueryRowScan(w0DB(t).GetMainDB(), "SELECT COUNT(*) FROM user_favorite_groups WHERE newsgroup_id = ?",
		[]interface{}{shellGroupID(t, group)}, &n); err != nil {
		t.Fatalf("count favorites of %s: %v", group, err)
	}
	return n
}

// favSet makes groups the user's favorites, in this order.
func favSet(t *testing.T, userID int64, groups ...string) {
	t.Helper()
	ids := make([]int64, 0, len(groups))
	for _, g := range groups {
		ids = append(ids, shellGroupID(t, g))
	}
	if _, err := w0DB(t).ImportFavoriteGroups(userID, ids); err != nil {
		t.Fatalf("ImportFavoriteGroups: %v", err)
	}
}

// favSetActive switches a newsgroup's active flag.
func favSetActive(t *testing.T, group string, active bool) {
	t.Helper()
	if _, err := database.RetryableExec(w0DB(t).GetMainDB(), "UPDATE newsgroups SET active = ? WHERE name = ?", active, group); err != nil {
		t.Fatalf("set active of %s: %v", group, err)
	}
}

// favPost posts form to path through the router with cookie (nil: guest).
func favPost(t *testing.T, path string, form url.Values, cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	r := w0Req{Method: http.MethodPost, Path: path, Form: form}
	if cookie != nil {
		r.Cookies = []*http.Cookie{cookie}
	}
	return w0Do(t, r)
}

// favWant303 fails unless rec is a 303 to location.
func favWant303(t *testing.T, what string, rec *httptest.ResponseRecorder, location string) {
	t.Helper()
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != location {
		t.Errorf("%s = %d Location %q, want 303 to %q", what, rec.Code, rec.Header().Get("Location"), location)
	}
}

// favForms returns a valid form for each POST route, for a user whose favorites are fav1, fav2
// and who does not have extra.
func favForms(fav1, fav2, extra, ret string) map[string]url.Values {
	return map[string]url.Values{
		"/favorites/add":     {"group": {extra}, "return": {ret}},
		"/favorites/remove":  {"group": {fav1}, "return": {ret}},
		"/favorites/move":    {"group": {fav2}, "dir": {"up"}, "return": {ret}},
		"/favorites/reorder": {"order": {fav2 + "," + fav1}, "return": {ret}},
		"/favorites/import":  {"groups": {extra}, "return": {ret}},
	}
}

// TestFavGuestPostRedirectsToLogin: without a session every POST answers 303 to the login page
// that comes back to "return", and writes nothing.
func TestFavGuestPostRedirectsToLogin(t *testing.T) {
	a, b, c := w0NewGroup(t, true), w0NewGroup(t, true), w0NewGroup(t, true)
	forms := favForms(a, b, c, "/groups/"+a+"?page=2")
	for _, path := range favRoutes {
		rec := favPost(t, path, forms[path], nil)
		favWant303(t, "guest POST "+path, rec, "/login?redirect="+url.QueryEscape("/groups/"+a+"?page=2"))
	}
	rec := favPost(t, "/favorites/add", url.Values{"group": {c}, "return": {"https://evil.example/"}}, nil)
	favWant303(t, "guest POST with a foreign return", rec, "/login?redirect=%2F")
	for _, g := range []string{a, b, c} {
		if n := favRowsOf(t, g); n != 0 {
			t.Errorf("guest POSTs wrote %d favorites rows of %s", n, g)
		}
	}
}

// TestFavCrossSiteRejected: a cross-site POST through the server's handler chain is refused with
// 403 on every route, and the favorites stay as they were; a same-origin POST goes through.
func TestFavCrossSiteRejected(t *testing.T) {
	user, cookie := w0NewUser(t, false)
	a, b, c := w0NewGroup(t, true), w0NewGroup(t, true), w0NewGroup(t, true)
	favSet(t, user.ID, a, b)
	forms := favForms(a, b, c, "/favorites")
	serve := func(path string, form url.Values, site string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Sec-Fetch-Site", site)
		req.RemoteAddr = "192.0.2.10:1234"
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		w0Srv.rootHandler().ServeHTTP(rec, req)
		return rec
	}
	for _, path := range favRoutes {
		if rec := serve(path, forms[path], "cross-site"); rec.Code != http.StatusForbidden {
			t.Errorf("cross-site POST %s = %d, want 403", path, rec.Code)
		}
		if got := favNames(t, user.ID); !reflect.DeepEqual(got, []string{a, b}) {
			t.Fatalf("cross-site POST %s changed the favorites to %v", path, got)
		}
	}
	rec := serve("/favorites/add", forms["/favorites/add"], "same-origin")
	favWant303(t, "same-origin POST /favorites/add", rec, "/favorites")
	if got := favNames(t, user.ID); !reflect.DeepEqual(got, []string{a, b, c}) {
		t.Errorf("same-origin add: favorites %v, want %v", got, []string{a, b, c})
	}
}

// TestFavHappyPaths: add, move, remove and reorder change the list and return to "return".
func TestFavHappyPaths(t *testing.T) {
	user, cookie := w0NewUser(t, false)
	a, b, c := w0NewGroup(t, true), w0NewGroup(t, true), w0NewGroup(t, true)
	ret := "/groups/" + a + "?page=3"
	want := func(step string, names ...string) {
		t.Helper()
		if got := favNames(t, user.ID); !reflect.DeepEqual(got, names) {
			t.Errorf("after %s: favorites %v, want %v", step, got, names)
		}
	}
	for _, g := range []string{a, b, c, b} {
		favWant303(t, "add "+g, favPost(t, "/favorites/add", url.Values{"group": {g}, "return": {ret}}, cookie), ret)
	}
	want("add a, b, c, b", a, b, c)

	favWant303(t, "move up", favPost(t, "/favorites/move", url.Values{"group": {c}, "dir": {"up"}, "return": {ret}}, cookie), ret)
	want("move c up", a, c, b)
	favWant303(t, "move down", favPost(t, "/favorites/move", url.Values{"group": {a}, "dir": {"down"}, "return": {ret}}, cookie), ret)
	want("move a down", c, a, b)
	favWant303(t, "move last down", favPost(t, "/favorites/move", url.Values{"group": {b}, "dir": {"down"}, "return": {ret}}, cookie), ret)
	want("move b down (last)", c, a, b)
	if rec := favPost(t, "/favorites/move", url.Values{"group": {a}, "dir": {"sideways"}, "return": {ret}}, cookie); rec.Code != http.StatusBadRequest {
		t.Errorf("move dir=sideways = %d, want 400", rec.Code)
	}
	want("move sideways", c, a, b)

	favWant303(t, "reorder", favPost(t, "/favorites/reorder", url.Values{"order": {b + "," + c, "nosuch.group"}, "return": {ret}}, cookie), ret)
	want("reorder b,c", b, c, a)
	favWant303(t, "reorder repeated", favPost(t, "/favorites/reorder", url.Values{"order": {a, c}, "return": {ret}}, cookie), ret)
	want("reorder a c (repeated fields)", a, c, b)

	favWant303(t, "remove", favPost(t, "/favorites/remove", url.Values{"group": {c}, "return": {ret}}, cookie), ret)
	want("remove c", a, b)
	favWant303(t, "remove again", favPost(t, "/favorites/remove", url.Values{"group": {c}, "return": {ret}}, cookie), ret)
	want("remove c again", a, b)
}

// TestFavReturnRedirect: "return" goes through safeRedirect, and old favorites notes are dropped
// from it.
func TestFavReturnRedirect(t *testing.T) {
	_, cookie := w0NewUser(t, false)
	g := w0NewGroup(t, true)
	for ret, want := range map[string]string{
		"":                              "/",
		"https://evil.example/x":        "/",
		"//evil.example/x":              "/",
		"/\\evil.example":               "/",
		"/groups/" + g:                  "/groups/" + g,
		"/groups/" + g + "?page=2&x=1":  "/groups/" + g + "?page=2&x=1",
		"/favorites?fav=full":           "/favorites",
		"/favorites?fav_imported=1&a=b": "/favorites?a=b",
	} {
		favWant303(t, "add with return "+ret, favPost(t, "/favorites/add", url.Values{"group": {g}, "return": {ret}}, cookie), want)
	}
	for ret, want := range map[string]string{
		"/a?fav=full&b=2": "/a?b=2&fav_imported=1",
		"//evil.example":  "/?fav_imported=1",
	} {
		if got := favReturnURL(ret, url.Values{favImportedKey: {"1"}}); got != want {
			t.Errorf("favReturnURL(%q, imported) = %q, want %q", ret, got, want)
		}
	}
}

// TestFavGroupAccess: unknown and invalid names are 404 and write nothing; an inactive group can
// be added by an admin only; a favorite that became inactive can still be removed.
func TestFavGroupAccess(t *testing.T) {
	user, cookie := w0NewUser(t, false)
	admin, adminCookie := w0NewUser(t, true)
	active, inactive := w0NewGroup(t, true), w0NewGroup(t, false)
	for _, name := range []string{"no.such.group.fav", `a"b<c`, strings.Repeat("a", maxFavNameLen+1), "", inactive} {
		rec := favPost(t, "/favorites/add", url.Values{"group": {name}, "return": {"/"}}, cookie)
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "Group Not Found") {
			t.Errorf("non-admin add %.40q = %d, want the 404 page", name, rec.Code)
		}
		for _, path := range []string{"/favorites/remove", "/favorites/move"} {
			rec = favPost(t, path, url.Values{"group": {name}, "dir": {"up"}, "return": {"/"}}, cookie)
			if rec.Code != http.StatusNotFound {
				t.Errorf("non-admin %s %.40q = %d, want 404", path, name, rec.Code)
			}
		}
	}
	if got := favNames(t, user.ID); len(got) != 0 {
		t.Errorf("refused adds wrote favorites %v", got)
	}
	if n := favRowsOf(t, inactive); n != 0 {
		t.Errorf("inactive group has %d favorites rows after a non-admin add", n)
	}

	favWant303(t, "admin add inactive", favPost(t, "/favorites/add", url.Values{"group": {inactive}, "return": {"/"}}, adminCookie), "/")
	if got := favNames(t, admin.ID); !reflect.DeepEqual(got, []string{inactive}) {
		t.Errorf("admin favorites %v, want [%s]", got, inactive)
	}
	if rec := favPost(t, "/favorites/add", url.Values{"group": {"no.such.group.fav"}, "return": {"/"}}, adminCookie); rec.Code != http.StatusNotFound {
		t.Errorf("admin add unknown = %d, want 404", rec.Code)
	}

	// A favorite whose group was disabled afterwards: still listed for its owner, movable and removable.
	favSet(t, user.ID, active)
	gone := w0NewGroup(t, true)
	favSet(t, user.ID, gone)
	favSetActive(t, gone, false)
	favWant303(t, "move disabled favorite", favPost(t, "/favorites/move", url.Values{"group": {gone}, "dir": {"up"}, "return": {"/favorites"}}, cookie), "/favorites")
	if got := favNames(t, user.ID); !reflect.DeepEqual(got, []string{gone, active}) {
		t.Errorf("after moving the disabled favorite: %v", got)
	}
	favWant303(t, "remove disabled favorite", favPost(t, "/favorites/remove", url.Values{"group": {gone}, "return": {"/favorites"}}, cookie), "/favorites")
	if got := favNames(t, user.ID); !reflect.DeepEqual(got, []string{active}) {
		t.Errorf("after removing the disabled favorite: %v", got)
	}
}

// TestFavImport: unknown, inactive, invalid and repeated names are skipped, the rest appended in
// order; more than maxFavImportNames names are refused; a full list sets fav=full.
func TestFavImport(t *testing.T) {
	user, cookie := w0NewUser(t, false)
	have, a, b, c, d := w0NewGroup(t, true), w0NewGroup(t, true), w0NewGroup(t, true), w0NewGroup(t, true), w0NewGroup(t, true)
	inactive := w0NewGroup(t, false)
	favSet(t, user.ID, have)
	form := url.Values{
		"groups": {have, a, a, "no.such.group.fav", inactive, strings.Repeat("b", maxFavNameLen+1), `x"y`, b, c + "," + d + "," + a},
		"return": {"/groups/" + a + "?fav=full"},
	}
	favWant303(t, "import", favPost(t, "/favorites/import", form, cookie), "/groups/"+a+"?fav_imported=1")
	if got, want := favNames(t, user.ID), []string{have, a, b, c, d}; !reflect.DeepEqual(got, want) {
		t.Errorf("after import: %v, want %v", got, want)
	}
	if n := favRowsOf(t, inactive); n != 0 {
		t.Errorf("inactive group imported (%d rows)", n)
	}

	// An empty import still reports that it ran.
	favWant303(t, "empty import", favPost(t, "/favorites/import", url.Values{"return": {"/favorites"}}, cookie), "/favorites?fav_imported=1")

	// Limits: maxFavImportNames names pass, one more is refused without a write.
	extra := w0NewGroup(t, true)
	names := make([]string, 0, maxFavImportNames+1)
	for len(names) < maxFavImportNames-1 {
		names = append(names, "no.such.group.fav")
	}
	names = append(names, extra)
	favWant303(t, "import of the maximum", favPost(t, "/favorites/import", url.Values{"groups": names, "return": {"/"}}, cookie), "/?fav_imported=1")
	if n := favRowsOf(t, extra); n != 1 {
		t.Errorf("import of %d names: %d rows of the valid group, want 1", len(names), n)
	}
	extra2 := w0NewGroup(t, true)
	names = append(names[:maxFavImportNames-1], extra2, "no.such.group.fav")
	if rec := favPost(t, "/favorites/import", url.Values{"groups": names, "return": {"/"}}, cookie); rec.Code != http.StatusBadRequest {
		t.Errorf("import of %d names = %d, want 400", len(names), rec.Code)
	}
	joined := url.Values{"groups": {extra2 + strings.Repeat(",no.such.group.fav", maxFavImportNames)}, "return": {"/"}}
	if rec := favPost(t, "/favorites/import", joined, cookie); rec.Code != http.StatusBadRequest {
		t.Errorf("import of %d comma-joined names = %d, want 400", maxFavImportNames+1, rec.Code)
	}
	if n := favRowsOf(t, extra2); n != 0 {
		t.Errorf("refused import wrote %d rows", n)
	}
}

// TestFavFull: a full list answers add and import with fav=full and keeps MaxFavoriteGroups.
func TestFavFull(t *testing.T) {
	user, cookie := w0NewUser(t, false)
	groups := make([]string, database.MaxFavoriteGroups-1)
	for i := range groups {
		groups[i] = w0NewGroup(t, true)
	}
	favSet(t, user.ID, groups...)
	x, y := w0NewGroup(t, true), w0NewGroup(t, true)
	favWant303(t, "import over the cap", favPost(t, "/favorites/import", url.Values{"groups": {x, y}, "return": {"/favorites"}}, cookie),
		"/favorites?fav=full&fav_imported=1")
	if got := favNames(t, user.ID); len(got) != database.MaxFavoriteGroups || got[len(got)-1] != x {
		t.Errorf("after import over the cap: %d favorites, want %d ending in %s", len(got), database.MaxFavoriteGroups, x)
	}
	favWant303(t, "add to a full list", favPost(t, "/favorites/add", url.Values{"group": {y}, "return": {"/favorites?fav_imported=1"}}, cookie), "/favorites?fav=full")
	if n := favRowsOf(t, y); n != 0 {
		t.Errorf("add to a full list wrote %d rows", n)
	}
	rec := w0Do(t, w0Req{Path: "/favorites?fav=full", Cookies: []*http.Cookie{cookie}})
	if !strings.Contains(rec.Body.String(), `id="pl-fav-note-full"`) {
		t.Error("/favorites?fav=full does not show the full note")
	}
}

// TestFavMultipart415: a multipart POST is answered 415 and writes nothing.
func TestFavMultipart415(t *testing.T) {
	user, cookie := w0NewUser(t, false)
	g := w0NewGroup(t, true)
	for _, path := range favRoutes {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		for k, v := range map[string]string{"group": g, "groups": g, "order": g, "dir": "up", "return": "/"} {
			if err := mw.WriteField(k, v); err != nil {
				t.Fatal(err)
			}
		}
		if err := mw.Close(); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, path, &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.RemoteAddr = "192.0.2.10:1234"
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		w0Srv.Router.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnsupportedMediaType {
			t.Errorf("multipart POST %s = %d, want 415", path, rec.Code)
		}
	}
	if got := favNames(t, user.ID); len(got) != 0 {
		t.Errorf("multipart POSTs wrote favorites %v", got)
	}
}

// TestFavPage: GET /favorites lists a user's favorites with their forms (a disabled one without
// its link for non-admins) and shows the notes; guests get the browser list and a login link.
func TestFavPage(t *testing.T) {
	user, cookie := w0NewUser(t, false)
	a, b, gone := w0NewGroup(t, true), w0NewGroup(t, true), w0NewGroup(t, true)
	favSet(t, user.ID, b, a, gone)
	favSetActive(t, gone, false)

	rec := w0Do(t, w0Req{Path: "/favorites", Cookies: []*http.Cookie{cookie}})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /favorites = %d", rec.Code)
	}
	body := rec.Body.String()
	table := shellPart(body, `id="pl-fav-table"`, "</table>")
	if table == "" {
		t.Fatalf("user page lacks the favorites table: %.600q", body)
	}
	i, j := strings.Index(table, `href="/groups/`+b+`"`), strings.Index(table, `href="/groups/`+a+`"`)
	if i < 0 || j < 0 || i > j {
		t.Errorf("favorites not listed in their order (%d, %d)", i, j)
	}
	if !strings.Contains(table, gone) || strings.Contains(table, `href="/groups/`+gone+`"`) || !strings.Contains(table, "unavailable") {
		t.Error("disabled favorite not listed as unavailable without a link")
	}
	for _, want := range []string{`action="/favorites/move"`, `action="/favorites/remove"`, `name="dir" value="up"`, `name="return" value="/favorites"`} {
		if !strings.Contains(table, want) {
			t.Errorf("favorites table lacks %s", want)
		}
	}
	for _, want := range []string{`action="/favorites/add"`, `id="pl-fav-reorder"`, `name="order"`, "3 of 200"} {
		if !strings.Contains(body, want) {
			t.Errorf("user page lacks %s", want)
		}
	}
	if strings.Contains(body, `id="pl-fav-note-full"`) || strings.Contains(body, `id="pl-fav-note-imported"`) || strings.Contains(body, `id="pl-fav-guest-list"`) {
		t.Error("user page shows a note or the guest list it should not")
	}
	rec = w0Do(t, w0Req{Path: "/favorites?fav_imported=1", Cookies: []*http.Cookie{cookie}})
	if !strings.Contains(rec.Body.String(), `id="pl-fav-note-imported"`) {
		t.Error("/favorites?fav_imported=1 does not show the import note")
	}

	_, empty := w0NewUser(t, false)
	rec = w0Do(t, w0Req{Path: "/favorites", Cookies: []*http.Cookie{empty}})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "No favorites yet") {
		t.Errorf("user without favorites: %d, empty note missing", rec.Code)
	}

	rec = w0Do(t, w0Req{Path: "/favorites"})
	if rec.Code != http.StatusOK {
		t.Fatalf("guest GET /favorites = %d", rec.Code)
	}
	body = rec.Body.String()
	for _, want := range []string{`id="pl-fav-guest-list" hidden`, `id="pl-fav-guest-nojs"`, `id="pl-guest-favs" hidden`, `href="/login?redirect=%2ffavorites"`, "/static/js/favorites.js"} {
		if !strings.Contains(strings.ToLower(body), strings.ToLower(want)) {
			t.Errorf("guest page lacks %s", want)
		}
	}
	if strings.Contains(body, `id="pl-fav-table"`) || strings.Contains(body, `action="/favorites/`) {
		t.Error("guest page shows the user's forms")
	}
	if rec = w0Do(t, w0Req{Method: http.MethodHead, Path: "/favorites"}); rec.Code != http.StatusOK {
		t.Errorf("HEAD /favorites = %d", rec.Code)
	}
}

// TestFavStar: favStarData reflects the session and favorites, and the fav_star template renders
// a form for users and the localStorage toggle plus a login link for guests, escaped.
func TestFavStar(t *testing.T) {
	user, cookie := w0NewUser(t, false)
	fav, other := w0NewGroup(t, true), w0NewGroup(t, true)
	favSet(t, user.ID, fav)

	starData := func(cookie *http.Cookie, group string) FavStarData {
		req := httptest.NewRequest(http.MethodGet, "/groups/"+group+"?page=2", nil)
		if cookie != nil {
			req.AddCookie(cookie)
		}
		c := NewTestContext(httptest.NewRecorder(), req)
		return w0Srv.favStarData(c, group)
	}
	if d := starData(cookie, fav); !d.LoggedIn || !d.IsFavorite || d.ReturnTo != "/groups/"+fav+"?page=2" {
		t.Errorf("favStarData(user, favorite) = %+v", d)
	}
	if d := starData(cookie, other); !d.LoggedIn || d.IsFavorite {
		t.Errorf("favStarData(user, other) = %+v", d)
	}
	if d := starData(nil, fav); d.LoggedIn || d.IsFavorite {
		t.Errorf("favStarData(guest) = %+v", d)
	}

	tmpl, err := loadTemplates("favstar-test", nil, "fav_star.html")
	if err != nil {
		t.Fatalf("load fav_star.html: %v", err)
	}
	render := func(d FavStarData) string {
		t.Helper()
		var buf bytes.Buffer
		if err := tmpl.ExecuteTemplate(&buf, "fav_star", d); err != nil {
			t.Fatalf("execute fav_star: %v", err)
		}
		return buf.String()
	}
	out := render(FavStarData{Group: "comp.lang.go", IsFavorite: true, LoggedIn: true, ReturnTo: "/groups/comp.lang.go"})
	for _, want := range []string{`method="post"`, `action="/favorites/remove"`, `name="group" value="comp.lang.go"`, `name="return" value="/groups/comp.lang.go"`, "bi-star-fill"} {
		if !strings.Contains(out, want) {
			t.Errorf("favorite star lacks %s: %s", want, out)
		}
	}
	if out = render(FavStarData{Group: "comp.lang.go", LoggedIn: true, ReturnTo: "/"}); !strings.Contains(out, `action="/favorites/add"`) {
		t.Errorf("non-favorite star does not add: %s", out)
	}
	out = render(FavStarData{Group: `a"b<c`, ReturnTo: "/groups/x?page=2"})
	for _, want := range []string{"data-pl-fav-toggle", `aria-pressed="false"`, ` hidden>`, "data-pl-fav-login", `href="/login?redirect=%2fgroups%2fx%3fpage%3d2"`} {
		if !strings.Contains(out, want) {
			t.Errorf("guest star lacks %s: %s", want, out)
		}
	}
	if strings.Contains(out, `a"b<c`) || strings.Contains(out, "<form") {
		t.Errorf("guest star is unescaped or has a form: %s", out)
	}
}

// TestFavHelpers: name validation and the splitting of name lists.
func TestFavHelpers(t *testing.T) {
	for name, want := range map[string]bool{
		"comp.lang.go": true, "alt.c++": true, "a-b_c&d": true, "A1": true,
		"": false, "a b": false, `a"b`: false, "a<b": false, "a/b": false, "ä": false,
		strings.Repeat("a", maxFavNameLen): true, strings.Repeat("a", maxFavNameLen+1): false,
	} {
		if got := validFavGroupName(name); got != want {
			t.Errorf("validFavGroupName(%.20q) = %v, want %v", name, got, want)
		}
	}
	if got, want := favSplitNames([]string{"a,b", " c\n d ", "", ",,e"}, 10), []string{"a", "b", "c", "d", "e"}; !reflect.DeepEqual(got, want) {
		t.Errorf("favSplitNames = %v, want %v", got, want)
	}
	if got := favSplitNames([]string{"a,b,c,d,e"}, 2); len(got) != 3 {
		t.Errorf("favSplitNames over the limit returned %d names, want limit+1 = 3", len(got))
	}
}

// TestFavScript: favorites.js is served and builds its DOM without HTML strings.
func TestFavScript(t *testing.T) {
	rec := w0Do(t, w0Req{Path: "/static/js/favorites.js"})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET favorites.js = %d", rec.Code)
	}
	src, err := io.ReadAll(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	js := string(src)
	for _, want := range []string{"pugleaf.favorites.v1", "/favorites/import", "fav_imported", "encodeURIComponent", "pl-guest-favs", "#pl-user-favs", "data-pl-fav-group", "new Set(", "notOnServer()"} {
		if !strings.Contains(js, want) {
			t.Errorf("favorites.js lacks %q", want)
		}
	}
	for _, bad := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval(",
		"importPending", "ImportPending", "afterImport"} {
		if strings.Contains(js, bad) {
			t.Errorf("favorites.js contains %q", bad)
		}
	}
	// The browser list is cleared only by the "Forget them" button: one call of clearStored and
	// one removeItem (inside clearStored), no automatic removal after an import.
	if n := strings.Count(js, "clearStored();"); n != 1 {
		t.Errorf("favorites.js calls clearStored %d times, want 1 (Forget them)", n)
	}
	if n := strings.Count(js, "removeItem("); n != 1 {
		t.Errorf("favorites.js has %d removeItem calls, want 1 (in clearStored)", n)
	}
}
