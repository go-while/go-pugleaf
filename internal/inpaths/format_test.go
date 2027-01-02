package inpaths

import (
	"bytes"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"
)

// This fixture follows the example in INN's ninpaths.pod.
func TestReadDumpINNManualExample(t *testing.T) {
	const body = `!!NINP 3.1.1 1302944821 1302944838 5 2 1302944826
newsgate.cistron.nl 1 news.trigofacile.com 2 news.ecp.fr 2
    usenet.stanford.edu 1
bleachbot 1
!!NLREC
:3!2:2!1,2:4!0:0!2
!!NLEND 4
`
	want := Snapshot{
		Start: 1302944821, End: 1302944838, Average: 1302944826, Articles: 2,
		Sites: []Site{
			{"newsgate.cistron.nl", 1},
			{"news.trigofacile.com", 2},
			{"news.ecp.fr", 2},
			{"usenet.stanford.edu", 1},
			{"bleachbot", 1},
		},
		Links: []Link{
			{"usenet.stanford.edu", "news.ecp.fr", 1},
			{"news.ecp.fr", "news.trigofacile.com", 2},
			{"bleachbot", "newsgate.cistron.nl", 1},
			{"newsgate.cistron.nl", "news.ecp.fr", 1},
		},
	}
	got, err := ReadDump(strings.NewReader(body))
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("ReadDump = %+v, %v, want %+v", got, err, want)
	}
}

func TestWriteDumpGroupsTargetsAndAssignsStableIndices(t *testing.T) {
	s := Snapshot{
		Start: 10, End: 20, Average: 15, Articles: 2,
		Sites: []Site{{"c", 1}, {"b", 2}, {"a", 2}},
		Links: []Link{{"b", "c", 1}, {"a", "c", 1}, {"a", "b", 2}},
	}
	const want = "!!NINP 3.1.1 10 20 3 2 15\na 2 b 2 c 1\n!!NLREC\n:0!1,2!2:1!2\n!!NLEND 3\n"
	var out bytes.Buffer
	if err := WriteDump(&out, s); err != nil {
		t.Fatal(err)
	}
	if out.String() != want {
		t.Fatalf("WriteDump = %q, want %q", out.String(), want)
	}
	if s.Sites[0].Name != "c" || s.Links[0].From != "b" {
		t.Fatalf("WriteDump changed caller record order: %+v", s)
	}

	parsed, err := ReadDump(&out)
	if err != nil {
		t.Fatal(err)
	}
	var roundTrip bytes.Buffer
	if err := WriteDump(&roundTrip, parsed); err != nil {
		t.Fatal(err)
	}
	if roundTrip.String() != want {
		t.Fatalf("round-trip dump = %q, want %q", roundTrip.String(), want)
	}
}

func TestReadDumpLegacyAndLongGroupedRecord(t *testing.T) {
	const records = "\na 2 b 1 c 1\n!!NLREC\n"
	legacy := "!!NINP 3.0.0 1 2 3 2 1" + records + "0!1!2 0!2!1\n!!NLEND 2"
	got, err := ReadDump(strings.NewReader(legacy))
	want := []Link{{"a", "b", 2}, {"a", "c", 1}}
	if err != nil || !reflect.DeepEqual(got.Links, want) {
		t.Fatalf("legacy links = %+v, %v, want %+v", got.Links, err, want)
	}

	const links = 10000
	grouped := "!!NINP 3.1.1 1 2 3 2 1" + records + ":0" + strings.Repeat("!1,1000", links) + fmt.Sprintf("\n!!NLEND %d\n", links)
	got, err = ReadDump(strings.NewReader(grouped))
	if err != nil || len(got.Links) != links || got.Links[links-1] != (Link{"a", "b", 1000}) {
		t.Fatalf("long group links = %d, %v", len(got.Links), err)
	}
}

func TestReadDumpRejectsInvalidRecords(t *testing.T) {
	const header = "!!NINP 3.1.1 1 2 2 2 1\n"
	const sites = "a 2 b 1\n!!NLREC\n"
	cases := map[string]string{
		"site limit":          "!!NINP 3.1.1 1 2 100001 2 1",
		"article overflow":    "!!NINP 3.1.1 1 2 2 9223372036854775808 1",
		"negative count":      header + "a -2 b 1\n!!NLREC\n!!NLEND 0\n",
		"oversized site":      header + strings.Repeat("a", 128) + " 2 b 1\n!!NLREC\n!!NLEND 0\n",
		"unsupported version": strings.Replace(header, "3.1.1", "3.2.0", 1) + sites + "!!NLEND 0",
		"invalid source":      header + sites + ":2!0\n!!NLEND 1",
		"invalid target":      header + sites + ":0!2\n!!NLEND 1",
		"empty group":         header + sites + ":0\n!!NLEND 0",
		"missing tally":       header + sites + ":0!1,\n!!NLEND 1",
		"footer mismatch":     header + sites + ":0!1\n!!NLEND 2",
		"trailing data":       header + sites + "!!NLEND 0\nextra",
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ReadDump(strings.NewReader(body)); err == nil {
				t.Fatal("ReadDump accepted invalid input")
			}
		})
	}
}

func TestWriteReportWeightedAgeThresholdAndINNOrder(t *testing.T) {
	const day = 86400
	now := time.Unix(3*day, 0)
	first := Snapshot{
		Start: 0, End: day, Average: 0, Articles: 7500,
		Sites: []Site{{"a", 5}, {"b", 2}, {"c", 2}, {"d", 4}, {"x", 3}},
		Links: []Link{{"a", "b", 1}, {"a", "c", 2}, {"a", "d", 4}, {"a", "x", 3}, {"x", "a", 3}, {"b", "x", 3}, {"c", "d", 2}},
	}
	second := Snapshot{
		Start: day, End: 3 * day, Average: 2 * day, Articles: 2500,
		Sites: []Site{{"a", 4}, {"b", 2}, {"c", 1}, {"d", 1}},
		Links: []Link{{"a", "b", 2}},
	}
	const want = "ZCZC begin inhosts 3.1.1 x 2 10000 2.5\n" +
		"9\ta\n4\tb\n3\tc\n" +
		"ZCZC end inhosts x\n" +
		"ZCZC begin inpaths 3.1.1 x 2 10000 2.5\n" +
		"a H 4 Z d U 3 Z b U \n" +
		"ZCZC end inpaths x\n"
	var out bytes.Buffer
	if err := WriteReport(&out, "x", now, testSnapshots(first, second)); err != nil {
		t.Fatal(err)
	}
	if out.String() != want {
		t.Fatalf("report = %q, want %q", out.String(), want)
	}
}

func TestWriteReportOrdersSourcesByINNHashBucket(t *testing.T) {
	s := Snapshot{
		Articles: 1,
		Sites:    []Site{{"aa", 1}, {"z", 1}, {"t", 1}},
		Links:    []Link{{"aa", "t", 1}, {"z", "t", 1}},
	}
	var out bytes.Buffer
	if err := WriteReport(&out, "x", time.Unix(0, 0), testSnapshots(s)); err != nil {
		t.Fatal(err)
	}
	// INN visits the bucket for z before the bucket for aa.
	if got := out.String(); !strings.Contains(got, "1\tz\n1\taa\n") ||
		!strings.Contains(got, "z H 1 Z t U \naa H 1 Z t U \n") {
		t.Fatalf("sources out of INN bucket order: %q", got)
	}
}

func TestWriteReportRepeatsSourceWhenWrapping(t *testing.T) {
	s := Snapshot{Start: 1, End: 2, Average: 1, Articles: 1, Sites: []Site{{"a", 1}}}
	for _, target := range []string{"b", "c", "d", "e", "f", "g", "h", "i"} {
		s.Sites = append(s.Sites, Site{target, 1})
		s.Links = append(s.Links, Link{"a", target, 1})
	}
	var out bytes.Buffer
	if err := WriteReport(&out, "x", time.Unix(1, 0), testSnapshots(s)); err != nil {
		t.Fatal(err)
	}
	const want = "a H 1 Z i U 1 Z h U 1 Z g U 1 Z f U 1 Z e U 1 Z d U 1 Z c U \na H 1 Z b U \n"
	if !strings.Contains(out.String(), want) {
		t.Fatalf("report = %q, want wrapped lines %q", out.String(), want)
	}
}

func TestWriteReportChecksCountOverflow(t *testing.T) {
	s := Snapshot{
		Articles: math.MaxInt64,
		Sites:    []Site{{"a", math.MaxInt64}, {"b", math.MaxInt64}},
		Links:    []Link{{"a", "b", math.MaxInt64}},
	}
	var out bytes.Buffer
	if err := WriteReport(&out, "x", time.Unix(0, 0), testSnapshots(s)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "a H 9223372036854775807 Z b U \n") {
		t.Fatalf("overflow-safe threshold dropped a large link: %q", out.String())
	}
	out.Reset()
	if err := WriteReport(&out, "x", time.Unix(0, 0), testSnapshots(s, s)); err == nil || out.Len() != 0 {
		t.Fatalf("count overflow rendered a report: %q, %v", out.String(), err)
	}
}

func testSnapshots(dumps ...Snapshot) func(func(Snapshot, error) bool) {
	return func(yield func(Snapshot, error) bool) {
		for _, dump := range dumps {
			if !yield(dump, nil) {
				return
			}
		}
	}
}
