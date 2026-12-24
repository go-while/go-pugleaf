package inpaths

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestCounterCountsRelayHops(t *testing.T) {
	c := newCounter(1_700_000_000)
	c.add("edge.example!relay.example!origin.example!not-for-mail", c.start+10)
	c.add("edge.example!!relay.example!other.example!injector", c.start+20)
	c.add("relay.example!relay.example!tail", c.start+30)
	c.add("tail-without-relays", c.start+40)
	c.add("edge.example!"+strings.Repeat("x", maxDumpName+1)+"!tail", c.start+40)

	got := c.snapshot()
	wantSites := map[string]uint64{
		"edge.example":   2,
		"origin.example": 1,
		"other.example":  1,
		"relay.example":  4,
	}
	wantLinks := map[adjacency]uint64{
		{"edge.example", "relay.example"}:   2,
		{"relay.example", "origin.example"}: 1,
		{"relay.example", "other.example"}:  1,
	}
	if got.Articles != 3 || got.Average != c.start+20 || got.End != c.start+30 {
		t.Fatalf("articles=%d time range=%d..%d average=%d", got.Articles, got.Start, got.End, got.Average)
	}
	siteCounts := make(map[string]uint64, len(got.Sites))
	for _, site := range got.Sites {
		siteCounts[site.Name] = site.Count
	}
	linkCounts := make(map[adjacency]uint64, len(got.Links))
	for _, link := range got.Links {
		linkCounts[adjacency{link.From, link.To}] = link.Count
	}
	if !maps.Equal(siteCounts, wantSites) || !maps.Equal(linkCounts, wantLinks) {
		t.Fatalf("sites=%v links=%v, want %v and %v", got.Sites, got.Links, wantSites, wantLinks)
	}
}

func TestCounterAcceptsPathFolding(t *testing.T) {
	c := newCounter(1_700_000_000)
	c.add("edge.example \t!relay.example !not-for-mail", c.start+1)
	c.add("edge.exa mple!relay.example!not-for-mail", c.start+2)
	if c.articles != 1 || len(c.sites) != 2 || c.links[adjacency{"edge.example", "relay.example"}] != 1 {
		t.Fatalf("folded Path stats: articles=%d sites=%v links=%v", c.articles, c.sites, c.links)
	}
}

func TestRecorderClosePublishesSeparateNonemptyDumps(t *testing.T) {
	dir := t.TempDir()
	dumps, err := Open(dir, "server")
	if err != nil {
		t.Fatal(err)
	}
	dumps.Add("edge.example!relay.example!not-for-mail", "")
	if err := dumps.Close(); err != nil {
		t.Fatal(err)
	}
	if err := dumps.Close(); err != nil {
		t.Fatal(err)
	}
	empty, err := Open(dir, "server")
	if err != nil {
		t.Fatal(err)
	}
	if err := empty.Close(); err != nil {
		t.Fatal(err)
	}
	fetcher, err := Open(dir, "fetcher")
	if err != nil {
		t.Fatal(err)
	}
	fetcher.Add("edge.example!provider.example!not-for-mail", "")
	if err := fetcher.Close(); err != nil {
		t.Fatal(err)
	}
	files := readDumpDirectory(t, filepath.Join(dir, "logs", "path"))
	if len(files) != 2 {
		t.Fatalf("published %d dumps, want only the two nonempty dumps", len(files))
	}
	for _, s := range files {
		if s.Articles != 1 {
			t.Fatalf("dump totals = %d, want one article", s.Articles)
		}
	}
}

func TestRecorderDeduplicatesFetchedCrossposts(t *testing.T) {
	dir := t.TempDir()
	recorder, err := Open(dir, "fetcher")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = recorder.Close() })
	recorder.Add("invalid-without-relays", "<shared@example.invalid>")
	recorder.Add("edge.example!first.example!tail", "<shared@example.invalid>")
	recorder.Add("edge.example!second.example!tail", "<shared@example.invalid>")
	recorder.Add("edge.example!third.example!tail", "<distinct@example.invalid>")
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}
	dumps := readDumpDirectory(t, filepath.Join(dir, "logs", "path"))
	if len(dumps) != 1 || dumps[0].Articles != 2 {
		t.Fatalf("reports = %+v, want one dump with two articles", dumps)
	}
	sites := dumps[0].Sites
	want := []Site{
		{Name: "edge.example", Count: 2},
		{Name: "first.example", Count: 1},
		{Name: "third.example", Count: 1},
	}
	if !slices.Equal(sites, want) {
		t.Fatalf("sites = %v, want %v", sites, want)
	}
}

func TestRecorderCountsNewCrosspostsAtCapacity(t *testing.T) {
	dir := t.TempDir()
	recorder, err := Open(dir, "fetcher")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = recorder.Close() })
	const path = "edge.example!relay.example!tail"
	for i := range maxCrosspostIDs + 1 {
		recorder.Add(path, strconv.Itoa(i))
	}
	recorder.Add(path, strconv.Itoa(maxCrosspostIDs)) // still remembered
	recorder.Add(path, "0")                           // evicted
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}
	var count uint64
	for _, dump := range readDumpDirectory(t, filepath.Join(dir, "logs", "path")) {
		count += dump.Articles
	}
	if count != maxCrosspostIDs+2 {
		t.Fatalf("counted %d crossposts, want %d", count, maxCrosspostIDs+2)
	}
}

func TestRecorderRetainsFailedUTCRollover(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	midnight := int64(20_000 * daySeconds)
	r := &Recorder{dir: dir, process: "test", active: newCounter(midnight - 60)}
	r.active.add("older.example!relay.example!tail", midnight-1)
	if err := r.flush(midnight, false); err == nil {
		t.Fatal("dump unexpectedly published into a missing directory")
	}
	r.active.add("newer.example!relay.example!tail", midnight+1)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := r.flush(midnight+2, true); err != nil {
		t.Fatal(err)
	}
	dumps := readDumpDirectory(t, dir)
	if len(dumps) != 2 || dumps[0].End != midnight || dumps[1].Start != midnight {
		t.Fatalf("dump windows after retry = %+v, want two UTC buckets at %d", dumps, midnight)
	}
}

func TestFinalFlushAttemptsActiveBucketAfterPendingError(t *testing.T) {
	dir := t.TempDir()
	at := int64(20_000 * daySeconds)
	r := &Recorder{
		dir:      dir,
		process:  "test",
		previous: newCounter(-1),
		active:   newCounter(at),
	}
	// Supply a detached bucket that cannot be serialized so that only the
	// pending publish fails.
	r.previous.add("older.example!relay.example!tail", at-1)
	r.active.add("newer.example!relay.example!tail", at+1)
	if err := r.flush(at+2, true); err == nil {
		t.Fatal("expected a pending dump error")
	}
	dumps := readDumpDirectory(t, dir)
	if len(dumps) != 1 || dumps[0].Start != at || dumps[0].Articles != 1 {
		t.Fatalf("published dumps = %+v, want the active bucket", dumps)
	}
}

func readDumpDirectory(t *testing.T, dir string) []Snapshot {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var snapshots []Snapshot
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "inpaths.") {
			t.Fatalf("unexpected path in the dump directory: %s", entry.Name())
		}
		file, err := os.Open(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		snapshot, err := ReadDump(file)
		file.Close()
		if err != nil {
			t.Fatal(err)
		}
		snapshots = append(snapshots, snapshot)
	}
	return snapshots
}
