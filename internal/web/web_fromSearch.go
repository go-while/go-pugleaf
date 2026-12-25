package web

import (
	"errors"
	"log"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/database"
)

// From search over the archive (plan archive-author-and-text-search): /search?from=<address>
// lists the posts whose From address is <address>, across groups, newest first. The groups to
// open come from the per-group author bloom filters (database.AuthorBloom), loaded from
// <data>/cfg/author-bloom.bin at start; without that file the search is off and nothing runs.

const (
	fromSearchPerPage   = 50
	fromSearchMaxPage   = 20  // deeper pages would read up to MaxPage*PerPage rows per group
	fromSearchMaxGroups = 100 // candidate groups opened per search
	// fromSearchUpdateEvery is how often the filters get the authors of new articles;
	// fromSearchSaveEvery how often a changed set is written back (and at shutdown).
	fromSearchUpdateEvery = 5 * time.Minute
	fromSearchSaveEvery   = time.Hour
)

// FromSearchPageData is the data of search_from.html.
type FromSearchPageData struct {
	TemplateData
	From       string // the address as typed
	Allowed    bool   // the visitor may search (public setting or logged in)
	Searched   bool   // a search ran (From given and allowed)
	Results    []database.AuthorHit
	MoreGroups bool // more candidate groups than fromSearchMaxGroups: only the first ones were searched
	Page       int
	PrevPage   int // 0 = none
	NextPage   int // 0 = none
}

// MessagePath returns a Message-ID as one segment of a URL path. html/template alone would leave
// '/', '?', '#' and '%41' in it as they are, and the link would miss the article.
func (FromSearchPageData) MessagePath(messageID string) string {
	return url.PathEscape(messageID)
}

// StartAuthorSearch loads the author bloom file and starts the goroutine that keeps the filters
// current. Without the file it only logs that the From search is off. The goroutine stops on
// Shutdown or when db.StopChan is closed and writes a changed set back before it returns.
func (s *WebServer) StartAuthorSearch() {
	path := database.AuthorBloomPath(s.DB.GetDataDir())
	b, err := database.LoadAuthorBloom(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			log.Printf("[WEB]: From search off: no %s", path)
		} else {
			log.Printf("[WEB]: From search off: %v", err)
		}
		return
	}
	log.Printf("[WEB]: From search on: %d groups, %d MB of author filters", b.Len(), b.Bytes()>>20)
	s.authorBloom.Store(b)
	s.DB.WG.Add(1)
	go func() {
		defer s.DB.WG.Done()
		lastSave := time.Now()
		for {
			t := time.Now()
			groups, keys, err := s.DB.UpdateAuthorBloom(b, s.stopCh)
			if err != nil {
				log.Printf("[WEB]: From search update: %v", err)
			} else if groups > 0 {
				log.Printf("[WEB]: From search update: %d groups, %d author keys added in %v", groups, keys, time.Since(t).Round(time.Millisecond))
			}
			stopping := false
			select {
			case <-s.stopCh:
				stopping = true
			case <-s.DB.StopChan:
				stopping = true
			case <-time.After(fromSearchUpdateEvery):
			}
			if b.Dirty() && (stopping || time.Since(lastSave) >= fromSearchSaveEvery) {
				if err := b.Save(path); err != nil {
					log.Printf("[WEB]: From search: save %s: %v", path, err)
				}
				lastSave = time.Now()
			}
			if stopping {
				return
			}
		}
	}()
}

// fromSearchAllowed reports whether the visitor may use the From search: everyone when the admin
// made it public, else logged-in users only.
func (s *WebServer) fromSearchAllowed(c *Context) bool {
	if public, _ := s.DB.GetConfigValue(config.CFG_KEY_FROMSEARCH_PUBLIC); public == "true" {
		return true
	}
	return s.getWebSession(c) != nil
}

// searchPage serves /search: with the From search on it shows the From field and its results;
// otherwise (and for ?q=) it redirects to the group name search like before.
func (s *WebServer) searchPage(c *Context) {
	b := s.authorBloom.Load()
	if b == nil || c.Query("q") != "" {
		s.searchRedirect(c)
		return
	}
	data := FromSearchPageData{
		TemplateData: s.getBaseTemplateData(c, "From search"),
		From:         strings.TrimSpace(c.Query("from")),
		Allowed:      s.fromSearchAllowed(c),
		Page:         1,
	}
	if p, err := strconv.Atoi(c.Query("page")); err == nil && p > 1 {
		data.Page = min(p, fromSearchMaxPage)
	}
	key := common.AuthorKey(data.From)
	if !data.Allowed || key == "" {
		status := http.StatusOK
		if !data.Allowed && data.From != "" {
			status = http.StatusForbidden
		}
		s.renderPage(c, status, data, "search_from.html")
		return
	}
	data.Searched = true

	var groups []string
	for _, name := range b.Candidates(key) {
		if len(groups) == fromSearchMaxGroups {
			data.MoreGroups = true
			break
		}
		// only active groups that still exist: the set may name deleted ones
		if _, err := s.DB.GetActiveNewsgroupByName(name); err == nil {
			groups = append(groups, name)
		}
	}
	want := data.Page*fromSearchPerPage + 1 // one more tells whether a next page exists
	var hits []database.AuthorHit
	for _, g := range groups {
		h, err := s.DB.SearchAuthorInGroup(g, key, want)
		if err != nil {
			log.Printf("[WEB]: From search in '%s': %v", g, err)
			continue
		}
		hits = append(hits, h...)
	}
	sort.Slice(hits, func(i, j int) bool { // the order of query_searchAuthor, then the group
		if hits[i].DateKey != hits[j].DateKey {
			return hits[i].DateKey > hits[j].DateKey
		}
		if hits[i].Group != hits[j].Group {
			return hits[i].Group < hits[j].Group
		}
		return hits[i].MessageID < hits[j].MessageID
	})
	from := (data.Page - 1) * fromSearchPerPage
	if from < len(hits) {
		data.Results = hits[from:min(len(hits), from+fromSearchPerPage)]
	}
	if data.Page > 1 {
		data.PrevPage = data.Page - 1
	}
	if len(hits) > data.Page*fromSearchPerPage && data.Page < fromSearchMaxPage {
		data.NextPage = data.Page + 1
	}
	s.renderPage(c, http.StatusOK, data, "search_from.html")
}
