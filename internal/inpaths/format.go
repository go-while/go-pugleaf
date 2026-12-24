package inpaths

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"io"
	"iter"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	dumpVersion    = "3.1.1"
	maxDumpName    = 127 // ninpaths uses a 128-byte buffer including the terminator.
	maxDumpSites   = 100_000
	maxDumpLinks   = 1_000_000
	maxDumpBytes   = 64 << 20
	maxNinpathsNum = math.MaxInt64 // Counts use a signed long in ninpaths.
)

// Snapshot is an interval of Path tallies. Its times are Unix seconds.
type Snapshot struct {
	Start, End, Average int64
	Articles            uint64
	Sites               []Site
	Links               []Link
}

// Site counts occurrences of a Path identity.
type Site struct {
	Name  string
	Count uint64
}

// Link counts a directed pair of adjacent Path identities.
type Link struct {
	From, To string
	Count    uint64
}

// ValidSite reports whether a Path identity can be represented in a dump or report.
func ValidSite(name string) bool {
	if len(name) == 0 || len(name) > maxDumpName {
		return false
	}
	for i := range len(name) {
		if ch := name[i]; ch <= '!' || ch > '~' {
			return false
		}
	}
	return true
}

func indexSnapshot(s Snapshot) (map[string]int, error) {
	if s.Start < 0 || s.End < 0 || s.Average < 0 || s.Articles > maxNinpathsNum {
		return nil, errors.New("inpaths dump times or article count out of range")
	}
	if len(s.Sites) == 0 || len(s.Sites) > maxDumpSites || len(s.Links) > maxDumpLinks {
		return nil, errors.New("inpaths dump site or link count out of range")
	}
	index := make(map[string]int, len(s.Sites))
	for i, site := range s.Sites {
		if !ValidSite(site.Name) || site.Count > maxNinpathsNum {
			return nil, fmt.Errorf("invalid inpaths site %q or count", site.Name)
		}
		if _, exists := index[site.Name]; exists {
			return nil, fmt.Errorf("duplicate inpaths site %q", site.Name)
		}
		index[site.Name] = i
	}
	for _, link := range s.Links {
		_, fromOK := index[link.From]
		_, toOK := index[link.To]
		if !fromOK || !toOK || link.Count == 0 || link.Count > maxNinpathsNum {
			return nil, fmt.Errorf("invalid inpaths link %q to %q or count", link.From, link.To)
		}
	}
	return index, nil
}

// WriteDump writes a ninpaths 3.1.1 dump with stable site numbers and grouped
// links. As with ninpaths, an interval with no traffic produces no output.
func WriteDump(w io.Writer, s Snapshot) error {
	if s.Articles == 0 {
		return nil
	}

	s.Sites = slices.Clone(s.Sites)
	s.Links = slices.Clone(s.Links)
	slices.SortFunc(s.Sites, func(a, b Site) int { return cmp.Compare(a.Name, b.Name) })
	index, err := indexSnapshot(s)
	if err != nil {
		return err
	}
	slices.SortFunc(s.Links, func(a, b Link) int {
		if a.From != b.From {
			return cmp.Compare(a.From, b.From)
		}
		if a.To != b.To {
			return cmp.Compare(a.To, b.To)
		}
		return cmp.Compare(a.Count, b.Count)
	})

	// bufio.Writer retains the first write error and returns it from Flush.
	out := bufio.NewWriter(w)
	fmt.Fprintf(out, "!!NINP %s %d %d %d %d %d\n", dumpVersion, s.Start, s.End, len(s.Sites), s.Articles, s.Average)
	const softLineLimit = 120
	column := 0
	for _, site := range s.Sites {
		field := fmt.Sprintf("%s %d", site.Name, site.Count)
		if column > 0 {
			if column+1+len(field) > softLineLimit {
				fmt.Fprintln(out)
				column = 0
			} else {
				fmt.Fprint(out, " ")
				column++
			}
		}
		fmt.Fprint(out, field)
		column += len(field)
	}
	fmt.Fprint(out, "\n!!NLREC\n")

	column = 0
	lastFrom := ""
	for _, link := range s.Links {
		if link.From != lastFrom {
			if column > softLineLimit {
				fmt.Fprintln(out)
				column = 0
			}
			n, _ := fmt.Fprintf(out, ":%d", index[link.From])
			column += n
			lastFrom = link.From
		}
		n, _ := fmt.Fprintf(out, "!%d", index[link.To])
		column += n
		if link.Count > 1 {
			n, _ := fmt.Fprintf(out, ",%d", link.Count)
			column += n
		}
	}
	if len(s.Links) > 0 {
		fmt.Fprintln(out)
	}
	fmt.Fprintf(out, "!!NLEND %d\n", len(s.Links))
	return out.Flush()
}

// ReadDump reads a ninpaths 3.0 or 3.1 dump with limits on bytes and records.
// It retains encounter order for INN-compatible ordering when reporting.
func ReadDump(r io.Reader) (Snapshot, error) {
	limited := &io.LimitedReader{R: r, N: maxDumpBytes + 1}
	d := dumpDecoder{r: bufio.NewReader(limited)}
	d.expect("!!NINP")
	version := d.field()
	legacy := version == "3.0" || strings.HasPrefix(version, "3.0.")
	if d.err == nil && !legacy && version != "3.1" && !strings.HasPrefix(version, "3.1.") {
		d.err = fmt.Errorf("unsupported version %q", version)
	}
	start, end, numSites, articles, average := d.number(), d.number(), d.number(), d.number(), d.number()
	if d.err != nil {
		return Snapshot{}, fmt.Errorf("inpaths dump header: %w", d.err)
	}
	if numSites == 0 || numSites > maxDumpSites {
		return Snapshot{}, fmt.Errorf("inpaths dump site count %d is out of range", numSites)
	}

	s := Snapshot{
		Start: int64(start), End: int64(end), Average: int64(average), Articles: articles,
		Sites: make([]Site, 0, min(int(numSites), 4096)),
	}
	seen := make(map[string]struct{}, cap(s.Sites))
	for i := uint64(0); i < numSites; i++ {
		name, count := d.field(), d.number()
		if d.err != nil {
			return Snapshot{}, fmt.Errorf("inpaths dump site %d: %w", i, d.err)
		}
		if !ValidSite(name) {
			return Snapshot{}, fmt.Errorf("invalid inpaths site %q", name)
		}
		if _, duplicate := seen[name]; duplicate {
			return Snapshot{}, fmt.Errorf("duplicate inpaths site %q", name)
		}
		seen[name] = struct{}{}
		s.Sites = append(s.Sites, Site{Name: name, Count: count})
	}
	d.expect("!!NLREC")
	d.inLinks = true
	d.readLinks(&s, legacy)
	if d.err != nil {
		return Snapshot{}, fmt.Errorf("inpaths dump links: %w", d.err)
	}
	n, err := readDumpField(d.r, false)
	if limited.N == 0 {
		return Snapshot{}, errors.New("inpaths dump exceeds the byte limit")
	}
	if err == nil {
		return Snapshot{}, fmt.Errorf("unexpected inpaths dump data after footer: %q", n)
	}
	if !errors.Is(err, io.EOF) {
		return Snapshot{}, fmt.Errorf("inpaths dump footer: %w", err)
	}
	return s, nil
}

type dumpDecoder struct {
	r       *bufio.Reader
	inLinks bool
	err     error
}

func (d *dumpDecoder) field() string {
	if d.err != nil {
		return ""
	}
	var field string
	field, d.err = readDumpField(d.r, d.inLinks)
	return field
}

func (d *dumpDecoder) expect(want string) {
	got := d.field()
	if d.err == nil && got != want {
		d.err = fmt.Errorf("expected %q, got %q", want, got)
	}
}

func (d *dumpDecoder) parseNumber(field string) uint64 {
	if d.err != nil {
		return 0
	}
	var n uint64
	n, d.err = strconv.ParseUint(field, 10, 63)
	return n
}

func (d *dumpDecoder) number() uint64 {
	return d.parseNumber(d.field())
}

func (d *dumpDecoder) addLink(s *Snapshot, from, to, count uint64) {
	if d.err != nil {
		return
	}
	if from >= uint64(len(s.Sites)) || to >= uint64(len(s.Sites)) || count == 0 {
		d.err = fmt.Errorf("invalid link %d to %d with count %d", from, to, count)
		return
	}
	if len(s.Links) == maxDumpLinks {
		d.err = errors.New("too many inpaths links")
		return
	}
	s.Links = append(s.Links, Link{From: s.Sites[from].Name, To: s.Sites[to].Name, Count: count})
}

func (d *dumpDecoder) readLinks(s *Snapshot, legacy bool) {
	field := d.field()
	for d.err == nil && field != "!!NLEND" {
		if legacy {
			from := d.parseNumber(field)
			d.expect("!")
			to := d.number()
			d.expect("!")
			count := d.number()
			d.addLink(s, from, to, count)
			field = d.field()
			continue
		}
		if field != ":" {
			d.err = fmt.Errorf("expected a grouped link or footer, got %q", field)
			return
		}
		from := d.number()
		field = d.field()
		if d.err == nil && field != "!" {
			d.err = errors.New("link group has no target")
		}
		for d.err == nil && field == "!" {
			to := d.number()
			count := uint64(1)
			field = d.field()
			if field == "," {
				count = d.number()
				field = d.field()
			}
			d.addLink(s, from, to, count)
		}
	}

	n := d.number()
	if d.err == nil && n != uint64(len(s.Links)) {
		d.err = fmt.Errorf("footer declares %d links, read %d", n, len(s.Links))
	}
}

func dumpSpace(b byte) bool {
	return b == ' ' || b >= '\t' && b <= '\r'
}

// Read one bounded field rather than a line. INN can put a source's entire
// fan-out on a single line, regardless of the line wrapping target.
func readDumpField(r *bufio.Reader, inLinks bool) (string, error) {
	var ch byte
	for {
		var err error
		ch, err = r.ReadByte()
		if err != nil {
			return "", err
		}
		if !dumpSpace(ch) {
			break
		}
	}
	if inLinks {
		switch ch {
		case ':', ',':
			return string(ch), nil
		case '!':
			next, err := r.Peek(1)
			if err != nil || next[0] != '!' {
				return "!", nil
			}
			inLinks = false // !!NLEND is a single token.
		}
	}

	var field [maxDumpName]byte
	for i := range field {
		field[i] = ch
		var err error
		ch, err = r.ReadByte()
		if errors.Is(err, io.EOF) || err == nil && dumpSpace(ch) {
			return string(field[:i+1]), nil
		}
		if err != nil {
			return "", err
		}
		if inLinks && (ch == ':' || ch == '!' || ch == ',') {
			if err := r.UnreadByte(); err != nil {
				return "", err
			}
			return string(field[:i+1]), nil
		}
	}
	return "", errors.New("oversized inpaths dump field")
}

type reportSite struct {
	Site
	hash    uint16
	order   int
	links   []Link
	targets map[string]int
}

// WriteReport merges dumps as they arrive and writes a default (verbosity 2)
// ninpaths report after the input is validated. No traffic produces no output.
func WriteReport(w io.Writer, host string, now time.Time, dumps iter.Seq2[Snapshot, error]) error {
	if !ValidSite(host) {
		return fmt.Errorf("invalid inpaths report host %q", host)
	}

	var total uint64
	var weightedAge float64
	var ordered []*reportSite
	sites := make(map[string]*reportSite)
	linkCount := 0
	for dump, err := range dumps {
		if err != nil {
			return err
		}
		if dump.Articles == 0 && len(dump.Sites) == 0 && len(dump.Links) == 0 {
			continue
		}
		if _, err := indexSnapshot(dump); err != nil {
			return err
		}
		if err := addReportCount(&total, dump.Articles); err != nil {
			return err
		}
		weightedAge += (float64(now.Unix()) - float64(dump.Average)) * float64(dump.Articles)
		for _, entry := range dump.Sites {
			site := sites[entry.Name]
			if site == nil {
				if len(ordered) == maxDumpSites {
					return errors.New("too many distinct inpaths report sites")
				}
				site = &reportSite{Site: Site{Name: entry.Name}, hash: ninpathsHash(entry.Name), order: len(ordered)}
				sites[entry.Name] = site
				ordered = append(ordered, site)
			}
			if err := addReportCount(&site.Count, entry.Count); err != nil {
				return fmt.Errorf("site %q: %w", entry.Name, err)
			}
		}
		for _, link := range dump.Links {
			site := sites[link.From]
			if i, known := site.targets[link.To]; known {
				if err := addReportCount(&site.links[i].Count, link.Count); err != nil {
					return fmt.Errorf("link %q to %q: %w", link.From, link.To, err)
				}
				continue
			}
			if linkCount == maxDumpLinks {
				return errors.New("too many distinct inpaths report links")
			}
			if site.targets == nil {
				site.targets = make(map[string]int)
			}
			site.targets[link.To] = len(site.links)
			site.links = append(site.links, link)
			linkCount++
		}
	}
	if total == 0 {
		return nil
	}

	// INN walks hash buckets in ascending order, prepending new hosts within
	// each bucket and new targets within each host.
	slices.SortFunc(ordered, func(a, b *reportSite) int {
		if a.hash != b.hash {
			return cmp.Compare(a.hash, b.hash)
		}
		return cmp.Compare(b.order, a.order)
	})

	age := weightedAge / float64(total) / 86400
	out := bufio.NewWriter(w)
	fmt.Fprintf(out, "ZCZC begin inhosts %s %s 2 %d %.1f\n", dumpVersion, host, total, age)
	for _, site := range ordered {
		if site.Name != host && len(site.links) > 0 {
			fmt.Fprintf(out, "%d\t%s\n", site.Count, site.Name)
		}
	}
	fmt.Fprintf(out, "ZCZC end inhosts %s\n", host)

	fmt.Fprintf(out, "ZCZC begin inpaths %s %s 2 %d %.1f\n", dumpVersion, host, total, age)
	for _, site := range ordered {
		if site.Name == host {
			continue
		}
		writeReportLinks(out, site, host, total/5000)
	}
	fmt.Fprintf(out, "ZCZC end inpaths %s\n", host)
	return out.Flush()
}

func addReportCount(total *uint64, add uint64) error {
	if maxNinpathsNum-*total < add {
		return errors.New("inpaths report count overflow")
	}
	*total += add
	return nil
}

func ninpathsHash(name string) uint16 {
	var hash uint32
	for i := range len(name) {
		hash = hash*16777619 ^ uint32(name[i])
	}
	return uint16(hash)
}

func writeReportLinks(w io.Writer, site *reportSite, ownHost string, minimum uint64) {
	const wrapColumns = 70
	started, columns := false, 0
	for i := len(site.links) - 1; i >= 0; i-- {
		link := site.links[i]
		if link.To == ownHost || link.Count <= minimum {
			continue
		}
		if !started || columns > wrapColumns {
			if started {
				fmt.Fprintln(w)
			}
			fmt.Fprintf(w, "%s H ", site.Name)
			columns = 3 + len(site.Name)
			started = true
		}
		fmt.Fprintf(w, "%d Z %s U ", link.Count, link.To)
		columns += 9 + len(link.To)
	}
	if started {
		fmt.Fprintln(w)
	}
}
