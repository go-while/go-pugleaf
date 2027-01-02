package inpaths

import (
	"bytes"
	"maps"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestNinpathsGolden compares with INN's own ninpaths 3.1.1 (backends/ninpaths.c): the
// counter must count the Path lines of testdata/ninpaths-paths.txt as `ninpaths -p` did
// (testdata/ninpaths-golden.dump), and ReadDump plus WriteReport must print what
// `ninpaths -u ninpaths-golden.dump -r own.example` printed (testdata/ninpaths-golden.report).
func TestNinpathsGolden(t *testing.T) {
	list, err := os.ReadFile("testdata/ninpaths-paths.txt")
	if err != nil {
		t.Fatal(err)
	}
	c := newCounter(0)
	for _, line := range strings.Split(string(list), "\n") {
		count, path, ok := strings.Cut(line, " ")
		if !ok || strings.HasPrefix(line, "#") {
			continue
		}
		n, err := strconv.Atoi(count)
		if err != nil {
			t.Fatalf("bad line %q", line)
		}
		for range n {
			if counted, _ := c.add(path, 0); !counted {
				t.Fatalf("path %q not counted", path)
			}
		}
	}
	dump, err := os.Open("testdata/ninpaths-golden.dump")
	if err != nil {
		t.Fatal(err)
	}
	defer dump.Close()
	inn, err := ReadDump(dump)
	if err != nil {
		t.Fatal(err)
	}
	tallies := func(s Snapshot) (map[string]uint64, map[adjacency]uint64) {
		sites, links := map[string]uint64{}, map[adjacency]uint64{}
		for _, site := range s.Sites {
			sites[site.Name] = site.Count
		}
		for _, link := range s.Links {
			links[adjacency{link.From, link.To}] = link.Count
		}
		return sites, links
	}
	got := c.snapshot()
	gotSites, gotLinks := tallies(got)
	innSites, innLinks := tallies(inn)
	if got.Articles != inn.Articles || !maps.Equal(gotSites, innSites) || !maps.Equal(gotLinks, innLinks) {
		t.Fatalf("counter = %+v\nninpaths dump = %+v", got, inn)
	}

	want, err := os.ReadFile("testdata/ninpaths-golden.report")
	if err != nil {
		t.Fatal(err)
	}
	var report bytes.Buffer
	if err := WriteReport(&report, "own.example", time.Unix(inn.Average, 0), testSnapshots(inn)); err != nil {
		t.Fatal(err)
	}
	if report.String() != string(want) {
		t.Fatalf("report:\n%s\nninpaths -r:\n%s", report.String(), want)
	}
}
