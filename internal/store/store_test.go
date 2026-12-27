package store

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/tggo/lex/internal/schema"
)

var update = flag.Bool("update", false, "update golden files")

func sampleAct() *schema.Act {
	return &schema.Act{
		Country:  "ua",
		TypeSlug: "kodeks",
		Year:     2003,
		Number:   "435-15",
		IDLocal:  "435-15",
		Expression: &schema.Expression{
			Title:            "Цивільний кодекс України",
			LangTag:          "uk",
			LangAlpha3:       "UKR",
			VersionDate:      time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
			FirstInForceDate: time.Date(2004, 1, 1, 0, 0, 0, 0, time.UTC),
			Status:           schema.StatusInForce,
			SourceURL:        "https://zakon.rada.gov.ua/laws/show/435-15",
			RetrievedAt:      time.Date(2026, 5, 27, 10, 0, 0, 0, time.UTC),
			Articles: []schema.Article{
				{Number: "1", Label: "Стаття 1", Text: "Цивільним законодавством регулюються відносини."},
				{Number: "2", Label: "Стаття 2", Text: "Учасниками цивільних відносин є фізичні та юридичні особи."},
			},
			Cites: []string{schema.ResourceURI("ua", "konstytutsiya", 1996, "254к/96-вр")},
		},
	}
}

func TestRoundTrip_memory(t *testing.T) {
	s, err := OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	in := sampleAct()
	if err := s.AddAct(in); err != nil {
		t.Fatalf("AddAct: %v", err)
	}

	got, err := s.GetAct(in.ResourceURI())
	if err != nil {
		t.Fatalf("GetAct: %v", err)
	}
	assertActEqual(t, in, got)
}

func TestRoundTrip_file(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "graph") // Badger uses a directory
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	in := sampleAct()
	if err := s.AddAct(in); err != nil {
		t.Fatalf("AddAct: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen the same directory: data must persist.
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	got, err := s2.GetAct(in.ResourceURI())
	if err != nil {
		t.Fatalf("GetAct after reopen: %v", err)
	}
	assertActEqual(t, in, got)
}

func TestListAndEachAct(t *testing.T) {
	s, _ := OpenMemory()
	defer s.Close()
	if err := s.AddAct(sampleAct()); err != nil {
		t.Fatal(err)
	}
	// A second act to confirm listing/ordering.
	second := sampleAct()
	second.Number = "100-1"
	second.Expression.Articles = nil
	second.Expression.Cites = nil
	if err := s.AddAct(second); err != nil {
		t.Fatal(err)
	}

	uris, err := s.ListResourceURIs()
	if err != nil {
		t.Fatal(err)
	}
	if len(uris) != 2 {
		t.Fatalf("got %d resource URIs, want 2", len(uris))
	}

	var seen []string
	if err := s.EachAct(func(a *schema.Act) error {
		seen = append(seen, a.Number)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 {
		t.Errorf("EachAct visited %d acts, want 2", len(seen))
	}
}

func TestEachAct_propagatesError(t *testing.T) {
	s, _ := OpenMemory()
	defer s.Close()
	_ = s.AddAct(sampleAct())
	wantErr := fmt.Errorf("boom")
	if err := s.EachAct(func(*schema.Act) error { return wantErr }); err != wantErr {
		t.Errorf("EachAct error = %v, want %v", err, wantErr)
	}
}

func TestRoundTrip_amendedAndRepealedBy(t *testing.T) {
	s, _ := OpenMemory()
	defer s.Close()

	amending := schema.ResourceURI("jp", "act", 2024, "506AC0000000033")
	repealing := schema.ResourceURI("jp", "act", 1907, "140AC0000000045")
	in := sampleAct()
	in.Expression.AmendedBy = []string{amending}
	in.Expression.RepealedBy = []string{repealing}
	if err := s.AddAct(in); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetAct(in.ResourceURI())
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Expression.AmendedBy) != 1 || got.Expression.AmendedBy[0] != amending {
		t.Errorf("amendedBy = %v, want [%s]", got.Expression.AmendedBy, amending)
	}
	if len(got.Expression.RepealedBy) != 1 || got.Expression.RepealedBy[0] != repealing {
		t.Errorf("repealedBy = %v, want [%s]", got.Expression.RepealedBy, repealing)
	}
}

func TestRoundTrip_revisions(t *testing.T) {
	s, _ := OpenMemory()
	defer s.Close()

	amending := schema.ResourceURI("jp", "act", 2024, "506AC0000000033")
	in := sampleAct() // current expression is 2026-01-01
	in.Revisions = []schema.Revision{
		// Out of order on input; must come back sorted by version date.
		{VersionDate: time.Date(2020, 4, 1, 0, 0, 0, 0, time.UTC), Status: schema.StatusInForce, AmendedBy: []string{amending}},
		{VersionDate: time.Date(2005, 1, 1, 0, 0, 0, 0, time.UTC), Status: schema.StatusInForce},
	}
	if err := s.AddAct(in); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetAct(in.ResourceURI())
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Revisions) != 2 {
		t.Fatalf("revisions = %d, want 2", len(got.Revisions))
	}
	if !got.Revisions[0].VersionDate.Equal(time.Date(2005, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("revisions not sorted: first = %v", got.Revisions[0].VersionDate)
	}
	if len(got.Revisions[1].AmendedBy) != 1 || got.Revisions[1].AmendedBy[0] != amending {
		t.Errorf("revision amendedBy = %v, want [%s]", got.Revisions[1].AmendedBy, amending)
	}
	// The current expression must be unaffected: still one titled version.
	if got.Expression.Title != in.Expression.Title {
		t.Errorf("current expression title = %q, want %q", got.Expression.Title, in.Expression.Title)
	}
}

func TestGetAct_notFound(t *testing.T) {
	s, _ := OpenMemory()
	defer s.Close()
	if _, err := s.GetAct(schema.ResourceURI("ua", "zakon", 1999, "nope")); err == nil {
		t.Error("expected error for missing act, got nil")
	}
}

func TestDumpSorted_golden(t *testing.T) {
	s, _ := OpenMemory()
	defer s.Close()
	if err := s.AddAct(sampleAct()); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := s.DumpSorted(&buf); err != nil {
		t.Fatal(err)
	}

	golden := filepath.Join("testdata", "civil_code.nt.golden")
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(golden, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("read golden (run with -update first): %v", err)
	}
	if !bytes.Equal(buf.Bytes(), want) {
		t.Errorf("triples mismatch with golden.\n--- got ---\n%s\n--- want ---\n%s", buf.Bytes(), want)
	}
}

func assertActEqual(t *testing.T, want, got *schema.Act) {
	t.Helper()
	if got.Country != want.Country || got.TypeSlug != want.TypeSlug ||
		got.Year != want.Year || got.Number != want.Number {
		t.Errorf("identity mismatch: got (%s,%s,%d,%s)", got.Country, got.TypeSlug, got.Year, got.Number)
	}
	w, g := want.Expression, got.Expression
	if g == nil {
		t.Fatal("got nil expression")
	}
	if g.Title != w.Title {
		t.Errorf("title = %q, want %q", g.Title, w.Title)
	}
	if g.LangTag != w.LangTag {
		t.Errorf("langTag = %q, want %q", g.LangTag, w.LangTag)
	}
	if g.LangAlpha3 != w.LangAlpha3 {
		t.Errorf("langAlpha3 = %q, want %q", g.LangAlpha3, w.LangAlpha3)
	}
	if !g.VersionDate.Equal(w.VersionDate) {
		t.Errorf("versionDate = %v, want %v", g.VersionDate, w.VersionDate)
	}
	if !g.FirstInForceDate.Equal(w.FirstInForceDate) {
		t.Errorf("firstInForce = %v, want %v", g.FirstInForceDate, w.FirstInForceDate)
	}
	if g.Status != w.Status {
		t.Errorf("status = %v, want %v", g.Status, w.Status)
	}
	if g.SourceURL != w.SourceURL {
		t.Errorf("sourceURL = %q, want %q", g.SourceURL, w.SourceURL)
	}
	if !g.RetrievedAt.Equal(w.RetrievedAt) {
		t.Errorf("retrievedAt = %v, want %v", g.RetrievedAt, w.RetrievedAt)
	}
	if len(g.Articles) != len(w.Articles) {
		t.Fatalf("articles = %d, want %d", len(g.Articles), len(w.Articles))
	}
	for i := range w.Articles {
		if g.Articles[i] != w.Articles[i] {
			t.Errorf("article[%d] = %+v, want %+v", i, g.Articles[i], w.Articles[i])
		}
	}
	if len(g.Cites) != len(w.Cites) {
		t.Fatalf("cites = %d, want %d", len(g.Cites), len(w.Cites))
	}
	for i := range w.Cites {
		if g.Cites[i] != w.Cites[i] {
			t.Errorf("cites[%d] = %q, want %q", i, g.Cites[i], w.Cites[i])
		}
	}
}

// Badger refuses keys over 65000 bytes and object values are part of the key,
// so a long article (a big definitions clause, a schedule) needs splitting.
// Text with characters that are escaped in keys is the worst case.
func TestRoundTrip_veryLongArticle(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "graph"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	in := sampleAct()
	in.Expression.Articles[0].Text = strings.Repeat("Довга \"стаття\"\n\\ закону. ", 20000)
	if err := s.AddAct(in); err != nil {
		t.Fatalf("AddAct: %v", err)
	}
	got, err := s.GetAct(in.ResourceURI())
	if err != nil {
		t.Fatalf("GetAct: %v", err)
	}
	assertActEqual(t, in, got)
}

func TestSplitText(t *testing.T) {
	if got := splitText("abc", 3); len(got) != 1 || got[0] != "abc" {
		t.Errorf("short text split: %q", got)
	}
	got := splitText("aїїїb", 4) // ї is 2 bytes: never cut inside it
	if strings.Join(got, "") != "aїїїb" || len(got) != 3 {
		t.Errorf("splitText = %q", got)
	}
	for _, p := range got {
		if !utf8.ValidString(p) {
			t.Errorf("part %q is not valid UTF-8", p)
		}
	}
}

// Importing an act again replaces it: no old article, text part or older
// expression may survive.
func TestAddAct_replaces(t *testing.T) {
	st, err := OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	put := func(day int, texts ...string) {
		t.Helper()
		a := &schema.Act{Country: "ua", TypeSlug: "zakon", Year: 2020, Number: "1", Expression: &schema.Expression{
			Title: "Act", LangTag: "uk", VersionDate: time.Date(2020, 1, day, 0, 0, 0, 0, time.UTC),
		}}
		for i, s := range texts {
			a.Expression.Articles = append(a.Expression.Articles, schema.Article{Number: strconv.Itoa(i + 1), Text: s})
		}
		if err := st.AddAct(a); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetAct(a.ResourceURI())
		if err != nil {
			t.Fatal(err)
		}
		if !got.Expression.VersionDate.Equal(a.Expression.VersionDate) || len(got.Expression.Articles) != len(texts) {
			t.Fatalf("as of %v, %d articles; want day %d, %d", got.Expression.VersionDate, len(got.Expression.Articles), day, len(texts))
		}
		for i, s := range texts {
			if got.Expression.Articles[i].Text != s {
				t.Errorf("article %d: %d bytes, want %d", i+1, len(got.Expression.Articles[i].Text), len(s))
			}
		}
	}
	put(1, strings.Repeat("a", 80000), "second")
	put(1, strings.Repeat("b", 70000))
	put(1, "short")
	put(1, strings.Repeat("c", 70000))
	put(2, "amended")
}
