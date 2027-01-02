// cfjudge judges articles stored in a go-pugleaf data root with go-cleanfeed-ng, for the
// shadow comparison against Perl cleanfeed-ng (plan cleanfeed-shadow-compare). It opens every
// database read-only and writes nothing below the data root.
//
// Range mode: the articles of the selected groups that arrived (imported_at) or were posted
// (date_sent) in [-from, -to). Lookup mode (-lookup): the message-ids of a list, each looked up
// in the groups named next to it. Output (TSV, one line per article, a "#" header first):
//
//	message_id decision reject audit group imported date_sent source usec
//
// decision is accept, audit, reject, missing (lookup: not stored) or parse-error; source is
// feeder (the Path shows -feeder right after our own identity), other, or "" for missing.
// -export writes the selected articles as a stream for cfperl-judge.pl instead
// ("ART <len> <epoch> <seq> <group>\n" + header lines, an empty line and body lines, all
// CRLF-terminated, dot-unstuffed), with the Path as the feeder saw it (see stripPath).
package main

import (
	"bufio"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	cleanfeed "github.com/go-while/go-cleanfeed-ng"
	_ "github.com/mattn/go-sqlite3"
)

type options struct {
	data, profile, groups, groupsFile, lookup, active string
	from, to, by, self, feeder, export, out           string
	allSources                                        bool
	repeatBody, repeatPoster                          int
	slack                                             time.Duration
}

// row is one stored article copy.
type row struct {
	num                      int64
	msgid, head, body, group string
	imported, sent           time.Time
}

func main() {
	var o options
	flag.StringVar(&o.data, "data", "", "go-pugleaf data root (read-only; cfg/pugleaf.sq3 and db/)")
	flag.StringVar(&o.profile, "profile", "", "policy profile JSON {\"Policy\": Config, \"Lists\": {...}} (the admin page format); empty = cleanfeed.DefaultConfig()")
	flag.IntVar(&o.repeatBody, "repeat-body", -1, "override Thresholds.RepeatBody (-1 keeps the profile)")
	flag.IntVar(&o.repeatPoster, "repeat-poster", -1, "override Thresholds.RepeatPoster (-1 keeps the profile; 0 = PHN off, as cleanfeed.local do_phn 0)")
	flag.StringVar(&o.groups, "groups", "", "comma list of group names or wildmats (* ? [..]; !pat excludes, the last match wins), matched against the main DB")
	flag.StringVar(&o.groupsFile, "groups-file", "", "file with one group name per line (# comments)")
	flag.StringVar(&o.from, "from", "", "range start, RFC 3339 or YYYY-MM-DD (UTC)")
	flag.StringVar(&o.to, "to", "", "range end (exclusive), RFC 3339 or YYYY-MM-DD; default now")
	flag.StringVar(&o.by, "by", "imported", "range on imported (arrival here) or sent (Date)")
	flag.DurationVar(&o.slack, "slack", time.Hour, "range on imported: keep scanning a group this far below -from (imported_at is not strictly ordered by article number)")
	flag.StringVar(&o.lookup, "lookup", "", "lookup mode: TSV file 'message-id<TAB>group,group,...' (cfreport.py lookup-list)")
	flag.StringVar(&o.self, "self", "", "comma list of this server's own Path identities (PathCluster included), stripped from the front of the Path")
	flag.StringVar(&o.feeder, "feeder", "", "comma list of the feeding server's Path identities (web-can1); stripped after -self, so the Path is the one its filter saw")
	flag.BoolVar(&o.allSources, "all-sources", false, "range mode: keep articles that did not come through -feeder")
	flag.StringVar(&o.active, "active", "", "INN active file for the moderated test (the feeder's own active is best); default: the main DB's newsgroups.status")
	flag.StringVar(&o.export, "export", "", "write the selected articles as a cfperl-judge.pl stream to this file instead of judging ('-' = stdout)")
	flag.StringVar(&o.out, "out", "-", "decision TSV file ('-' = stdout)")
	flag.Parse()
	if err := run(o); err != nil {
		log.Fatalf("[CFJUDGE] %v", err)
	}
}

func run(o options) error {
	if o.data == "" {
		return errors.New("-data is required")
	}
	if (o.lookup == "") == (o.groups == "" && o.groupsFile == "") {
		return errors.New("give either -lookup or -groups/-groups-file")
	}
	mainDB, err := openRO(filepath.Join(o.data, "cfg", "pugleaf.sq3"))
	if err != nil {
		return err
	}
	defer mainDB.Close()

	var w *bufio.Writer
	var sink func(r row) error
	stats := map[string]int{}
	selfSet, feederSet := tokenSet(o.self), tokenSet(o.feeder)
	if o.export != "" {
		f, err := create(o.export)
		if err != nil {
			return err
		}
		defer f.Close()
		w = bufio.NewWriterSize(f, 1<<20)
		seq := 0
		sink = func(r row) error {
			head, _, _ := rebuildHead(r.head, selfSet, feederSet)
			art := joinCRLF(head) + "\r\n" + joinCRLF(bodyLines(r.body))
			seq++
			stats["exported"]++
			_, err := fmt.Fprintf(w, "ART %d %d %d %s\n%s", len(art), r.imported.Unix(), seq, r.group, art)
			return err
		}
	} else {
		filter, err := loadFilter(o.profile, o.repeatBody, o.repeatPoster)
		if err != nil {
			return err
		}
		moderated, err := loadModerated(mainDB, o.active)
		if err != nil {
			return err
		}
		f, err := create(o.out)
		if err != nil {
			return err
		}
		defer f.Close()
		w = bufio.NewWriterSize(f, 1<<20)
		fmt.Fprintln(w, "#message_id\tdecision\treject\taudit\tgroup\timported\tdate_sent\tsource\tusec")
		sink = func(r row) error {
			line := judge(filter, r, selfSet, feederSet, moderated)
			stats[strings.SplitN(line, "\t", 3)[1]]++
			_, err := io.WriteString(w, line)
			return err
		}
	}

	if o.lookup != "" {
		err = runLookup(o, mainDB, sink, w)
	} else {
		err = runRange(o, mainDB, selfSet, feederSet, sink, stats)
	}
	if ferr := w.Flush(); err == nil {
		err = ferr
	}
	log.Printf("[CFJUDGE] done: %v", stats)
	return err
}

func create(name string) (*os.File, error) {
	if name == "-" {
		return os.Stdout, nil
	}
	return os.Create(name)
}

// openRO opens an SQLite file read-only; a missing file is an error (mode=ro never creates).
// The path is URI-escaped (cmd/mbox-importer iafetchDSN): the driver hands a "file:" DSN to
// SQLite's URI parser, so a '?' or '#' in a concatenated path would cut it short, drop mode=ro
// and open (or create) another file read-write.
func openRO(file string) (*sql.DB, error) {
	if _, err := os.Stat(file); err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(file)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite3", roDSN(abs))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func roDSN(path string) string {
	return "file:" + (&url.URL{Path: path}).EscapedPath() + "?mode=ro&_busy_timeout=10000"
}

func loadFilter(profile string, repeatBody, repeatPoster int) (*cleanfeed.Filter, error) {
	cfg := cleanfeed.DefaultConfig()
	if profile != "" {
		raw, err := os.ReadFile(profile)
		if err != nil {
			return nil, err
		}
		var p struct {
			Policy cleanfeed.Config
			Lists  map[string]string
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, fmt.Errorf("profile %s: %w", profile, err)
		}
		if cfg, err = cleanfeed.ApplyLists(p.Policy, p.Lists); err != nil {
			return nil, fmt.Errorf("profile %s: %w", profile, err)
		}
		sum := md5.Sum(raw)
		log.Printf("[CFJUDGE] profile %s md5 %s", profile, hex.EncodeToString(sum[:])[:12])
	} else {
		log.Printf("[CFJUDGE] no -profile: go-cleanfeed-ng defaults")
	}
	if repeatBody >= 0 || repeatPoster >= 0 {
		t := cleanfeed.Thresholds{RawBase64Lines: 150, RepeatBody: 5, RepeatPoster: 150}
		if cfg.Thresholds != nil {
			t = *cfg.Thresholds
		}
		if repeatBody >= 0 {
			t.RepeatBody = repeatBody
		}
		if repeatPoster >= 0 {
			t.RepeatPoster = repeatPoster
		}
		cfg.Thresholds = &t
		log.Printf("[CFJUDGE] thresholds %+v", t)
	}
	return cleanfeed.New(cfg)
}

// loadModerated returns the moderated groups: status m in an INN active file, else in the
// main DB's newsgroups table.
func loadModerated(mainDB *sql.DB, active string) (map[string]bool, error) {
	m := map[string]bool{}
	if active != "" {
		f, err := os.Open(active)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		s := bufio.NewScanner(f)
		for s.Scan() {
			if x := strings.Fields(s.Text()); len(x) >= 4 && strings.HasPrefix(x[3], "m") {
				m[x[0]] = true
			}
		}
		return m, s.Err()
	}
	rows, err := mainDB.Query(`SELECT name FROM newsgroups WHERE status = 'm'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		m[n] = true
	}
	return m, rows.Err()
}

// selectGroups returns the group names of -groups/-groups-file. Plain names are taken as
// given; wildmats are matched against the main DB's newsgroups.
func selectGroups(o options, mainDB *sql.DB) ([]string, error) {
	var pats []string
	for _, p := range strings.Split(o.groups, ",") {
		if p = strings.TrimSpace(p); p != "" {
			pats = append(pats, p)
		}
	}
	if o.groupsFile != "" {
		raw, err := os.ReadFile(o.groupsFile)
		if err != nil {
			return nil, err
		}
		for _, l := range strings.Split(string(raw), "\n") {
			if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
				pats = append(pats, l)
			}
		}
	}
	wild := false
	for _, p := range pats {
		if strings.ContainsAny(p, "*?[!") {
			wild = true
		}
		if _, err := path.Match(strings.TrimPrefix(p, "!"), ""); err != nil {
			return nil, fmt.Errorf("bad wildmat %q", p)
		}
	}
	if !wild {
		return pats, nil
	}
	rows, err := mainDB.Query(`SELECT name FROM newsgroups ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		if wildmat(pats, n) {
			out = append(out, n)
		}
	}
	return out, rows.Err()
}

// wildmat applies an INN-style pattern list: the last matching pattern decides, "!" negates.
func wildmat(pats []string, name string) bool {
	ok := false
	for _, p := range pats {
		neg := strings.HasPrefix(p, "!")
		if m, _ := path.Match(strings.TrimPrefix(p, "!"), name); m {
			ok = !neg
		}
	}
	return ok
}

var regexSanitize1 = regexp.MustCompile(`[^a-zA-Z0-9_-]`)
var regexSanitize2 = regexp.MustCompile(`_+`)

// groupDBFile is go-pugleaf's group database layout: <data>/db/<md5(name)>/<sanitized>.db
// (internal/database SanitizeGroupName and MD5Hash).
func groupDBFile(data, name string) string {
	s := strings.Trim(regexSanitize2.ReplaceAllString(regexSanitize1.ReplaceAllString(name, "_"), "_"), "_")
	if s == "" {
		s = "junk"
	}
	sum := md5.Sum([]byte(name))
	return filepath.Join(data, "db", hex.EncodeToString(sum[:]), s+".db")
}

const selectCols = `SELECT article_num, message_id, COALESCE(headers_json, ''), COALESCE(body_text, ''),
	COALESCE(CAST(imported_at AS TEXT), ''), COALESCE(CAST(date_sent AS TEXT), '') FROM articles `

func scanRows(rows *sql.Rows, group string, fn func(r row) (bool, error)) error {
	defer rows.Close()
	for rows.Next() {
		var r row
		var imp, sent string
		if err := rows.Scan(&r.num, &r.msgid, &r.head, &r.body, &imp, &sent); err != nil {
			return err
		}
		r.group, r.imported, r.sent = group, parseTime(imp), parseTime(sent)
		more, err := fn(r)
		if err != nil || !more {
			return err
		}
	}
	return rows.Err()
}

func runRange(o options, mainDB *sql.DB, selfSet, feederSet map[string]bool, sink func(row) error, stats map[string]int) error {
	from, err := parseArg(o.from, time.Time{})
	if err != nil || from.IsZero() {
		return fmt.Errorf("-from: %v", err)
	}
	to, err := parseArg(o.to, time.Now().UTC())
	if err != nil {
		return fmt.Errorf("-to: %v", err)
	}
	if o.by != "imported" && o.by != "sent" {
		return fmt.Errorf("-by %q: imported or sent", o.by)
	}
	if len(feederSet) == 0 && !o.allSources {
		return errors.New("range mode needs -feeder (or -all-sources)")
	}
	groups, err := selectGroups(o, mainDB)
	if err != nil {
		return err
	}
	log.Printf("[CFJUDGE] %d groups, %s in [%s, %s)", len(groups), o.by, from.Format(time.RFC3339), to.Format(time.RFC3339))
	// One md5 key per message-id judged in this run (about 50 bytes each with the map's
	// overhead: 1 M articles ~ 50 MB), so a crossposted article is judged once.
	seen := map[[16]byte]struct{}{}
	for _, g := range groups {
		file := groupDBFile(o.data, g)
		db, err := openRO(file)
		if err != nil {
			stats["group-db-missing"]++
			continue
		}
		emit := func(r row) (bool, error) {
			if o.by == "imported" && (r.imported.Before(from) || !r.imported.Before(to)) {
				return true, nil
			}
			key := md5.Sum([]byte(r.msgid))
			if _, dup := seen[key]; dup {
				stats["crosspost-copy"]++
				return true, nil
			}
			seen[key] = struct{}{}
			if _, _, via := rebuildHead(r.head, selfSet, feederSet); !via && !o.allSources {
				stats["not-via-feeder"]++
				return true, nil
			}
			return true, sink(r)
		}
		var rows *sql.Rows
		if o.by == "sent" {
			rows, err = db.Query(selectCols+`WHERE date_sent >= ? AND date_sent < ? ORDER BY date_sent`,
				from.Format("2006-01-02 15:04:05"), to.Format("2006-01-02 15:04:05"))
		} else {
			var first int64
			if first, err = firstInWindow(db, from, o.slack); err == nil && first > 0 {
				rows, err = db.Query(selectCols+`WHERE article_num >= ? ORDER BY article_num`, first)
			}
		}
		if err == nil && rows != nil {
			err = scanRows(rows, g, emit) // streams: one article in memory at a time
		}
		if cerr := db.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
	}
	return nil
}

// firstInWindow returns the lowest article number of the group that arrived at or after from,
// 0 when none did. There is no index on imported_at: it reads only (article_num, imported_at)
// from the newest article down and stops slack below from (imported_at follows the article
// number only roughly: batches).
func firstInWindow(db *sql.DB, from time.Time, slack time.Duration) (int64, error) {
	rows, err := db.Query(`SELECT article_num, COALESCE(CAST(imported_at AS TEXT), '') FROM articles ORDER BY article_num DESC`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var first int64
	for rows.Next() {
		var num int64
		var imp string
		if err := rows.Scan(&num, &imp); err != nil {
			return 0, err
		}
		t := parseTime(imp)
		if t.Before(from.Add(-slack)) {
			break
		}
		if !t.Before(from) {
			first = num
		}
	}
	return first, rows.Err()
}

func runLookup(o options, mainDB *sql.DB, sink func(row) error, w *bufio.Writer) error {
	f, err := os.Open(o.lookup)
	if err != nil {
		return err
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	s.Buffer(make([]byte, 64*1024), 1<<20)
	dbs := map[string]*sql.DB{} // nil value: no database for that group here
	closeAll := func() {
		for g, db := range dbs {
			if db != nil {
				db.Close()
			}
			delete(dbs, g)
		}
	}
	defer closeAll()
	for s.Scan() {
		x := strings.Split(s.Text(), "\t")
		if len(x) < 2 || strings.HasPrefix(x[0], "#") {
			continue
		}
		found := false
		for _, g := range strings.Split(x[1], ",") {
			if g = strings.TrimSpace(g); g == "" {
				continue
			}
			db, ok := dbs[g]
			if !ok {
				if len(dbs) >= 256 { // bound the open files
					closeAll()
				}
				db, _ = openRO(groupDBFile(o.data, g))
				dbs[g] = db
			}
			if db == nil {
				continue
			}
			rows, err := db.Query(selectCols+`WHERE message_id = ?`, x[0])
			if err != nil {
				return fmt.Errorf("%s: %w", g, err)
			}
			if err := scanRows(rows, g, func(r row) (bool, error) {
				found = true
				return false, sink(r)
			}); err != nil {
				return err
			}
			if found {
				break
			}
		}
		if !found && o.export == "" {
			fmt.Fprintf(w, "%s\tmissing\t\t\t%s\t\t\t\t\n", x[0], x[1])
		}
	}
	return s.Err()
}

// judge runs the filter on one stored article and returns its TSV line.
func judge(filter *cleanfeed.Filter, r row, selfSet, feederSet, moderated map[string]bool) string {
	head, p, via := rebuildHead(r.head, selfSet, feederSet)
	source := "other"
	if via {
		source = "feeder"
	}
	if len(head) == 0 {
		return fmt.Sprintf("%s\tparse-error\t\t\t%s\t%d\t%d\t%s\t0\n", r.msgid, r.group, r.imported.Unix(), r.sent.Unix(), source)
	}
	h := func(name string) string { return headerValue(head, name) }
	a := cleanfeed.Article{
		MessageID: r.msgid, From: h("From"), Subject: h("Subject"), Path: p,
		Newsgroups: h("Newsgroups"), FollowupTo: h("Followup-To"), Control: h("Control"),
		ContentType: h("Content-Type"), TransferEncoding: h("Content-Transfer-Encoding"),
		Disposition: h("Content-Disposition"), InjectionInfo: h("Injection-Info"),
		PostingHost: h("NNTP-Posting-Host"), References: h("References"), Body: r.body,
		Sender: h("Sender"), ReplyTo: h("Reply-To"), XTrace: h("X-Trace"), Lines: len(bodyLines(r.body)),
	}
	a.AllModerated = allModerated(a.Newsgroups, moderated)
	start := time.Now()
	d := filter.Check(a)
	us := time.Since(start).Microseconds()
	decision := "accept"
	switch {
	case d.Reject != "":
		decision = "reject"
	case d.Audit != "":
		decision = "audit"
	}
	return fmt.Sprintf("%s\t%s\t%s\t%s\t%s\t%d\t%d\t%s\t%d\n", r.msgid, decision, d.Reject, d.Audit,
		r.group, r.imported.Unix(), r.sent.Unix(), source, us)
}

func allModerated(newsgroups string, moderated map[string]bool) bool {
	names := strings.FieldsFunc(newsgroups, func(c rune) bool { return c == ',' || c == ' ' || c == '\t' })
	for _, n := range names {
		if !moderated[n] {
			return false
		}
	}
	return len(names) > 0
}

func tokenSet(list string) map[string]bool {
	m := map[string]bool{}
	for _, t := range strings.Split(list, ",") {
		if t = strings.ToLower(strings.TrimSpace(t)); t != "" {
			m[t] = true
		}
	}
	return m
}

// stripPath removes what the hops after the feeder added: our own identities (-self), the
// "<token>.MISMATCH" diagnostic go-pugleaf adds when the peer's path_token does not match,
// then the feeder's identities. via reports whether a feeder identity was found there.
func stripPath(p string, self, feeder map[string]bool) (string, bool) {
	hops := strings.Split(p, "!")
	i := 0
	for i < len(hops) && self[strings.ToLower(strings.TrimSpace(hops[i]))] {
		i++
	}
	if i < len(hops) && strings.HasSuffix(strings.ToLower(hops[i]), ".mismatch") {
		i++
	}
	via := false
	for i < len(hops) && feeder[strings.ToLower(strings.TrimSpace(hops[i]))] {
		i++
		via = true
	}
	return strings.Join(hops[i:], "!"), via
}

// rebuildHead splits the stored header block (headers_json: the header lines joined with LF)
// and replaces the first Path line by the stripped Path. It returns the lines, the stripped
// Path and whether the article came through the feeder.
func rebuildHead(stored string, self, feeder map[string]bool) ([]string, string, bool) {
	var lines []string
	for _, l := range strings.Split(stored, "\n") {
		if l = strings.TrimSuffix(l, "\r"); l != "" {
			lines = append(lines, l)
		}
	}
	for i, l := range lines {
		c := strings.IndexByte(l, ':')
		if c <= 0 || l[0] == ' ' || l[0] == '\t' || !strings.EqualFold(l[:c], "Path") {
			continue
		}
		end := i + 1
		for end < len(lines) && (lines[end][0] == ' ' || lines[end][0] == '\t') {
			end++
		}
		p, via := stripPath(headerValue(lines, "Path"), self, feeder)
		out := append(append(append([]string{}, lines[:i]...), "Path: "+p), lines[end:]...)
		return out, p, via
	}
	return lines, "", false
}

// headerValue is the first header named name, continuation lines joined with one space,
// trimmed (internal/database HeaderValueFromJSON).
func headerValue(lines []string, name string) string {
	var b strings.Builder
	found := false
	for _, l := range lines {
		if found {
			if l != "" && (l[0] == ' ' || l[0] == '\t') {
				if part := strings.TrimSpace(l); part != "" {
					if b.Len() > 0 {
						b.WriteByte(' ')
					}
					b.WriteString(part)
				}
				continue
			}
			break
		}
		if c := strings.IndexByte(l, ':'); c > 0 && strings.EqualFold(l[:c], name) {
			found = true
			b.WriteString(strings.TrimSpace(l[c+1:]))
		}
	}
	return strings.TrimSpace(b.String())
}

// bodyLines splits the stored body (lines joined with LF); an empty body has no lines.
func bodyLines(body string) []string {
	if body == "" {
		return nil
	}
	return strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
}

func joinCRLF(lines []string) string {
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(l)
		b.WriteString("\r\n")
	}
	return b.String()
}

// parseTime reads the time formats go-pugleaf's group DBs hold (mattn/go-sqlite3 writes
// time.Time with its zone; CURRENT_TIMESTAMP and date_sent are UTC without one). Zero on failure.
func parseTime(s string) time.Time {
	for _, layout := range []string{"2006-01-02 15:04:05.999999999-07:00", "2006-01-02T15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999Z07:00", time.RFC3339Nano, "2006-01-02 15:04:05.999999999", "2006-01-02T15:04:05.999999999"} {
		if t, err := time.Parse(layout, strings.TrimSpace(s)); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func parseArg(s string, def time.Time) (time.Time, error) {
	if s == "" {
		return def, nil
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t, nil
	}
	t, err := time.Parse(time.RFC3339, s)
	return t.UTC(), err
}
