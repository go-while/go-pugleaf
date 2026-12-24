package inpaths

import "strings"

const (
	maxPathBytes = 1023
	maxSites     = 16384
	maxLinks     = 65536
	daySeconds   = 24 * 60 * 60
)

type adjacency struct {
	from string
	to   string
}

type siteTally struct {
	name  string
	count uint64
}

// A counter belongs to the Recorder until it is detached for publishing. It is
// never changed after detachment.
type counter struct {
	start, end int64
	articles   uint64
	seconds    float64
	sites      map[string]*siteTally
	links      map[adjacency]uint64
	limited    bool
}

func newCounter(start int64) *counter {
	return &counter{
		start: start,
		end:   start,
		sites: make(map[string]*siteTally),
		links: make(map[adjacency]uint64),
	}
}

// add counts the relay identities and adjacent hops, dropping the final Path
// element as ninpaths does. A rejected hop must never create a link across it.
func (c *counter) add(path string, at int64) (counted, newlyLimited bool) {
	if len(path) > maxPathBytes {
		return false, false
	}
	tail := strings.LastIndexByte(path, '!')
	if tail <= 0 {
		return false, false
	}
	path = path[:tail]
	hops := strings.Split(path, "!")
	valid := false
	for i, hop := range hops {
		// Header parsing unfolds continuation lines to spaces. RFC 5536
		// permits folding whitespace before a Path delimiter.
		hop = strings.Trim(hop, " \t")
		hops[i] = hop
		if hop == "" {
			continue
		}
		if !ValidSite(hop) {
			return false, false
		}
		valid = true
	}
	if !valid {
		return false, false
	}

	wasLimited := c.limited
	var previous string
	for _, hop := range hops {
		if hop == "" {
			continue
		}
		tally := c.sites[hop]
		if tally == nil {
			if len(c.sites) == maxSites {
				c.limited = true
				previous = ""
				continue
			}
			name := strings.Clone(hop)
			tally = &siteTally{name: name}
			c.sites[name] = tally
		}
		tally.count++
		if previous != "" && previous != tally.name {
			link := adjacency{previous, tally.name}
			if value := c.links[link]; value != 0 || len(c.links) < maxLinks {
				c.links[link] = value + 1
			} else {
				c.limited = true
			}
		}
		previous = tally.name
	}
	at = max(at, c.start)
	c.end = max(c.end, at)
	c.articles++
	c.seconds += float64(at - c.start)
	return true, c.limited && !wasLimited
}

func (c *counter) snapshot() Snapshot {
	s := Snapshot{
		Start:    c.start,
		End:      c.end,
		Articles: c.articles,
		Sites:    make([]Site, 0, len(c.sites)),
		Links:    make([]Link, 0, len(c.links)),
	}
	if c.articles > 0 {
		s.Average = c.start + int64(c.seconds/float64(c.articles))
	}
	for _, site := range c.sites {
		s.Sites = append(s.Sites, Site{Name: site.name, Count: site.count})
	}
	for link, count := range c.links {
		s.Links = append(s.Links, Link{From: link.from, To: link.to, Count: count})
	}
	return s
}
