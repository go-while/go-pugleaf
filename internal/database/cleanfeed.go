package database

import (
	"fmt"
	"log"
	"reflect"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-while/go-cleanfeed-ng"
	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/models"
)

const cleanfeedRefresh = 15 * time.Second

var cleanfeedBulkGroups = strings.NewReplacer(";", ",", ":", ",")

type cleanfeedRuntime struct {
	key      string
	current  atomic.Pointer[cleanfeedActivePolicy]
	done     chan struct{}
	audited  atomic.Uint64
	rejected atomic.Uint64

	// Only the refresh loop reads or writes these fields.
	revision string
	settings *CleanfeedSettings
}

// An intake sees the filter and its moderation lookup from the same snapshot.
type cleanfeedActivePolicy struct {
	filter    *cleanfeed.Filter
	moderated map[string]struct{}
}

func (db *Database) loadCleanfeed() (*cleanfeed.Filter, error) {
	cfg, err := cleanfeed.LoadLists(cleanfeed.DefaultConfig(), db.cleanfeedListDir())
	if err != nil {
		return nil, err
	}
	return cleanfeed.New(cfg)
}

// StartCleanfeed loads one executable's setting and refreshes it off the
// intake path. Call once after opening the DB and before starting intake.
func (db *Database) StartCleanfeed(key string) {
	run := &cleanfeedRuntime{key: key, done: make(chan struct{})}
	if !db.cleanfeed.CompareAndSwap(nil, run) {
		return
	}
	report := func() {
		audited, rejected := run.audited.Swap(0), run.rejected.Swap(0)
		if audited != 0 || rejected != 0 {
			log.Printf("[CLEANFEED] %s audited=%d rejected=%d", key, audited, rejected)
		}
	}
	db.refreshCleanfeed(run)
	go func() {
		defer close(run.done)
		defer report()
		tick := time.NewTicker(cleanfeedRefresh)
		defer tick.Stop()
		for {
			select {
			case <-db.backgroundStop():
				return
			case <-tick.C:
				report()
				db.refreshCleanfeed(run)
			}
		}
	}()
}

func (db *Database) refreshCleanfeed(run *cleanfeedRuntime) {
	key := run.key
	revision, err := db.readCleanfeedSetting(cleanfeedRevisionKey)
	if err != nil {
		log.Printf("[CLEANFEED] %s config read failed: %v", key, err)
		return
	}
	old := run.current.Load()
	if revision != "" && revision == run.revision {
		if old != nil && old.moderated != nil {
			moderated, err := db.cleanfeedModeratedGroups()
			if err != nil {
				log.Printf("[CLEANFEED] %s could not refresh moderation status: %v", key, err)
			} else {
				run.current.Store(&cleanfeedActivePolicy{filter: old.filter, moderated: moderated})
			}
		}
		return
	}
	var enabled bool
	var next *CleanfeedSettings
	if revision == "" {
		// Preserve the original DB switches and disk lists until the first admin save.
		value, err := db.readCleanfeedSetting(key)
		if err != nil {
			log.Printf("[CLEANFEED] %s config read failed: %v", key, err)
			return
		}
		enabled = value == "true"
	} else {
		settings, err := db.CleanfeedSettings()
		if err != nil {
			log.Printf("[CLEANFEED] %s config read failed: %v", key, err)
			return
		}
		next = &settings
		revision = settings.Revision
		enabled = settings.Enabled[key]
	}

	switch {
	case !enabled:
		if old != nil {
			run.current.Store(nil)
			log.Printf("[CLEANFEED] %s disabled", key)
		}
		run.settings = nil
	case old == nil || !sameCleanfeedPolicy(run.settings, next):
		var filter *cleanfeed.Filter
		var err error
		if next == nil {
			filter, err = db.loadCleanfeed()
		} else {
			filter, err = next.build()
		}
		if err != nil {
			log.Printf("[CLEANFEED] %s could not apply settings: %v", key, err)
			return
		}
		active := &cleanfeedActivePolicy{filter: filter}
		if (key == config.CleanfeedImporter || key == config.CleanfeedFetcher) && next != nil &&
			next.Policy.Legacy != nil && next.Policy.Legacy.SkipModeratedPHN {
			active.moderated, err = db.cleanfeedModeratedGroups()
			if err != nil {
				log.Printf("[CLEANFEED] %s could not load moderation status: %v", key, err)
				return
			}
		}
		run.current.Store(active)
		run.settings = next
		if old == nil {
			log.Printf("[CLEANFEED] %s enabled", key)
		} else {
			log.Printf("[CLEANFEED] %s policy reloaded", key)
		}
	}
	run.revision = revision
}

func sameCleanfeedPolicy(a, b *CleanfeedSettings) bool {
	if a == nil || b == nil {
		return a == b
	}
	return reflect.DeepEqual(a.Policy, b.Policy) && reflect.DeepEqual(a.Lists, b.Lists)
}

func (db *Database) cleanfeedFor(key string) *cleanfeedRuntime {
	if db == nil {
		return nil
	}
	run := db.cleanfeed.Load()
	if run == nil || run.key != key {
		return nil
	}
	return run
}

func (db *Database) CleanfeedEnabled(key string) bool {
	run := db.cleanfeedFor(key)
	return run != nil && run.current.Load() != nil
}

// CheckCleanfeed checks one article before it is handed to storage. The
// disabled path does not read config, parse headers or allocate a view.
func (db *Database) CheckCleanfeed(key string, article *models.Article, lines []string, intakeGroups ...*IntakeGroup) error {
	run := db.cleanfeedFor(key)
	if run == nil {
		return nil
	}
	active := run.current.Load()
	if active == nil {
		return nil
	}
	input := cleanfeedArticle(article, lines)
	if len(intakeGroups) > 0 && len(intakeGroups) == cleanfeedGroupCount(input.Newsgroups) {
		input.AllModerated = true
		for _, group := range intakeGroups {
			if group.Status != "m" {
				input.AllModerated = false
				break
			}
		}
	}
	if key == config.CleanfeedImporter || key == config.CleanfeedFetcher {
		// Bulk intake accepts semicolons and colons as legacy destination separators.
		input.Newsgroups = cleanfeedBulkGroups.Replace(input.Newsgroups)
		input.FollowupTo = cleanfeedBulkGroups.Replace(input.FollowupTo)
		input.AllModerated = allCleanfeedGroupsModerated(input.Newsgroups, active.moderated)
	}
	decision := active.filter.Check(input)
	if decision.Audit != "" {
		run.audited.Add(1)
	}
	if decision.Reject == "" {
		return nil
	}
	run.rejected.Add(1)
	return common.NotRemembered(fmt.Errorf("%w: %w %s", common.ErrIntakeRejected, common.ErrCleanfeed, decision.Reject))
}

// cleanfeedArticle fills the filter's view of an article from its header lines. A Control header
// gets here only from the fetcher's -accept-control; every other intake refused it before.
func cleanfeedArticle(a *models.Article, lines []string) cleanfeed.Article {
	if lines == nil {
		lines = a.NNTPhead
	}
	if lines == nil && a.HeadersJSON != "" {
		lines = strings.Split(a.HeadersJSON, "\n")
	}
	header := func(name string) string {
		if lines != nil {
			return common.HeaderValue(lines, name)
		}
		values := a.Headers[name]
		switch len(values) {
		case 0:
			return ""
		case 1:
			return values[0]
		default:
			return strings.Join(values, " ")
		}
	}
	path := a.IntakePath
	if path == "" {
		path = a.Path
	}
	return cleanfeed.Article{
		MessageID: a.MessageID, Path: path,
		From: a.FromHeader, Subject: a.Subject,
		Newsgroups: header("newsgroups"), FollowupTo: header("followup-to"),
		ContentType: header("content-type"), TransferEncoding: header("content-transfer-encoding"),
		Disposition: header("content-disposition"), InjectionInfo: header("injection-info"),
		PostingHost: header("nntp-posting-host"), Control: header("control"), References: a.References, Body: a.BodyText,
		Sender: header("sender"), ReplyTo: header("reply-to"), XTrace: header("x-trace"), Lines: a.Lines,
		// The posting program, one header per line (list bad_agents).
		UserAgent: header("user-agent") + "\n" + header("x-newsreader") + "\n" + header("x-newsposter") + "\n" + header("x-mailer"),
	}
}

func (db *Database) cleanfeedModeratedGroups() (map[string]struct{}, error) {
	rows, err := RetryableQuery(db.mainDB, "SELECT name FROM newsgroups WHERE status = 'm' AND active = 1")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	moderated := make(map[string]struct{})
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		moderated[name] = struct{}{}
	}
	return moderated, rows.Err()
}

func allCleanfeedGroupsModerated(groups string, moderated map[string]struct{}) bool {
	if len(moderated) == 0 {
		return false
	}
	found := false
	for group := range strings.FieldsFuncSeq(groups, cleanfeedGroupSeparator) {
		if _, ok := moderated[group]; !ok {
			return false
		}
		found = true
	}
	return found
}

func cleanfeedGroupSeparator(r rune) bool {
	return r == ',' || r == ' ' || r == '\t' || r == '\r' || r == '\n'
}

func cleanfeedGroupCount(groups string) int {
	n := 0
	for range strings.FieldsFuncSeq(groups, cleanfeedGroupSeparator) {
		n++
	}
	return n
}
