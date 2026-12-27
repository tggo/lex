package importer

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tggo/lex/internal/schema"
	"github.com/tggo/lex/internal/store"
)

// fixtureServer serves the akn package's committed fixtures at the real Finlex
// API paths, so the importer runs end-to-end without the network. The list
// returns both fixture acts; the full-expression endpoints serve the
// single-act documents (which carry the body sections).
func fixtureServer(t *testing.T) *httptest.Server {
	t.Helper()
	fxDir := filepath.Join("..", "akn", "testdata")
	serve := func(file string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			b, err := os.ReadFile(filepath.Join(fxDir, file))
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write(b)
		}
	}
	base := "/finlex/avoindata/v1/" + collection
	mux := http.NewServeMux()
	mux.HandleFunc(base, serve("list.sample.xml"))
	mux.HandleFunc(base+"/2019/469/fin@", serve("act.sample.xml"))
	mux.HandleFunc(base+"/2025/51/fin@", serve("act_decree.sample.xml"))
	return httptest.NewServer(mux)
}

func baseCfg(t *testing.T, srv *httptest.Server) Config {
	return Config{
		BaseURL:    srv.URL + "/finlex/avoindata/v1",
		OutDir:     filepath.Join(t.TempDir(), "graph"),
		UA:         "lex-test",
		Client:     srv.Client(),
		Now:        time.Date(2026, 5, 27, 0, 0, 0, 0, time.UTC),
		RatePerSec: 0, // no throttling in tests
	}
}

func TestRun_endToEnd(t *testing.T) {
	srv := fixtureServer(t)
	defer srv.Close()

	cfg := baseCfg(t, srv)
	cfg.WithArticles = true

	n, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if n != 2 {
		t.Fatalf("imported %d acts, want 2", n)
	}

	st, err := store.Open(cfg.OutDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	a, err := st.GetAct(schema.ResourceURI("fi", "laki", 2019, "2019/469"))
	if err != nil {
		t.Fatalf("GetAct: %v", err)
	}
	if a.IDLocal != "http://data.finlex.fi/eli/sd/2019/469/ajantasa" {
		t.Errorf("idLocal = %q", a.IDLocal)
	}
	if a.Expression.Status != schema.StatusInForce {
		t.Errorf("status = %v, want InForce", a.Expression.Status)
	}
	if len(a.Expression.Articles) != 15 {
		t.Errorf("articles = %d, want 15", len(a.Expression.Articles))
	}
	wantAmend := schema.ResourceURI("fi", "statute", 2022, "2022/1099")
	if len(a.Expression.AmendedBy) != 1 || a.Expression.AmendedBy[0] != wantAmend {
		t.Errorf("amendedBy = %v, want [%s]", a.Expression.AmendedBy, wantAmend)
	}
}

func TestRun_withoutArticles(t *testing.T) {
	srv := fixtureServer(t)
	defer srv.Close()

	cfg := baseCfg(t, srv) // WithArticles defaults false
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatalf("Run: %v", err)
	}
	st, err := store.Open(cfg.OutDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	a, err := st.GetAct(schema.ResourceURI("fi", "laki", 2019, "2019/469"))
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Expression.Articles) != 0 {
		t.Errorf("articles = %d, want 0 (articles disabled)", len(a.Expression.Articles))
	}
}

// listDoc renders one minimal list-envelope <akomaNtoso> document with a
// distinct work identity, enough for ParseList/ToAct to accept it.
func listDoc(year int, number string) string {
	return fmt.Sprintf(`<akomaNtoso xmlns="http://docs.oasis-open.org/legaldocml/ns/akn/3.0" xmlns:finlex="http://data.finlex.fi/schema/finlex">
<act contains="multipleVersions" name="main"><meta>
<identification source="#org"><FRBRWork>
<FRBRuri value="/akn/fi/act/statute-consolidated/%d/%s"/>
<FRBRalias name="eli" value="http://data.finlex.fi/eli/sd/%d/%s/ajantasa"/>
<FRBRcountry value="fi"/><FRBRsubtype value="statute-consolidated"/><FRBRnumber value="%s"/>
</FRBRWork><FRBRExpression>
<FRBRuri value="/akn/fi/act/statute-consolidated/%d/%s/fin@"/>
<FRBRdate date="%d-01-01" name="dateConsolidated"/><FRBRlanguage language="fin"/>
</FRBRExpression></identification>
<proprietary source="#org"><finlex:documentYear>%d</finlex:documentYear>
<finlex:isInForce value="true"/></proprietary></meta>
<preface><p><docNumber>%s/%d</docNumber><docTitle>Test act %d/%s</docTitle></p></preface>
</act></akomaNtoso>`, year, number, year, number, number, year, number, year, year, number, year, year, number)
}

func listPage(docs ...string) string {
	return "<AknXmlList><Results>" + strings.Join(docs, "") + "</Results></AknXmlList>"
}

// cursorServer mimics the live list endpoint: it serves docs (one per number,
// 1..total) after the "lastSeen" expression URI and rejects the removed "page"
// parameter. It returns the cursors it was asked for.
func cursorServer(t *testing.T, total int) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var cursors []string
	mux := http.NewServeMux()
	mux.HandleFunc("/finlex/avoindata/v1/"+collection, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Has("page") || q.Has("offset") {
			http.Error(w, "unsupported request parameters", http.StatusBadRequest)
			return
		}
		mu.Lock()
		cursors = append(cursors, q.Get("lastSeen"))
		mu.Unlock()
		start := 0
		if ls := q.Get("lastSeen"); ls != "" {
			if _, err := fmt.Sscanf(ls, "/akn/fi/act/statute-consolidated/2000/%d/fin@", &start); err != nil {
				t.Errorf("bad cursor %q", ls)
			}
		}
		var ds []string
		for n := start + 1; n <= total && len(ds) < pageLimit; n++ {
			ds = append(ds, listDoc(2000, strconv.Itoa(n)))
		}
		_, _ = w.Write([]byte(listPage(ds...)))
	})
	return httptest.NewServer(mux), func() []string { return cursors }
}

// The paging loop must follow the cursor, import every statute once and stop,
// both when the last page is short and when it is exactly full.
func TestRun_followsCursor(t *testing.T) {
	for _, tc := range []struct{ total, requests int }{
		{3*pageLimit + 1, 4},
		{2 * pageLimit, 3}, // a full last page needs one more, empty, page
	} {
		srv, cursors := cursorServer(t, tc.total)
		got, err := Run(context.Background(), baseCfg(t, srv))
		srv.Close()
		if err != nil || got != tc.total {
			t.Errorf("Run = %d, %v; want %d", got, err, tc.total)
		}
		if n := len(cursors()); n != tc.requests {
			t.Errorf("total %d: %d list requests, want %d", tc.total, n, tc.requests)
		}
	}
}

// A server that ignores the cursor must produce an error, not an endless loop.
func TestRun_stuckCursorFails(t *testing.T) {
	var ds []string
	for i := 1; i <= pageLimit; i++ {
		ds = append(ds, listDoc(2000, strconv.Itoa(i)))
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(listPage(ds...)))
	}))
	defer srv.Close()
	if _, err := Run(context.Background(), baseCfg(t, srv)); err == nil {
		t.Error("expected an error for a cursor that does not advance")
	}
}

// Finlex lists each statute once per language; it is one act for us.
func TestRun_languageDuplicatesImportedOnce(t *testing.T) {
	swe := strings.Replace(listDoc(2000, "1"), "/fin@", "/swe@", 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(listPage(listDoc(2000, "1"), swe)))
	}))
	defer srv.Close()
	if n, err := Run(context.Background(), baseCfg(t, srv)); err != nil || n != 1 {
		t.Errorf("Run = %d, %v; want 1", n, err)
	}
}

// Finlex lists every consolidated version, oldest first, even across pages; the
// current one must be stored.
func TestRun_storesLatestVersion(t *testing.T) {
	version := func(v string) string {
		return strings.Replace(strings.Replace(listDoc(2000, "1"), "/fin@", "/fin@"+v, 1), "2000-01-01", v[:4]+"-06-01", 1)
	}
	var ds []string
	for y := 2001; y < 2001+pageLimit; y++ {
		ds = append(ds, version(strconv.Itoa(y)+"0007"))
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("lastSeen") == "" {
			_, _ = w.Write([]byte(listPage(ds...)))
			return
		}
		_, _ = w.Write([]byte(listPage(version("20260380"), listDoc(2000, "2"))))
	}))
	defer srv.Close()
	cfg := baseCfg(t, srv)
	if n, err := Run(context.Background(), cfg); err != nil || n != 2 {
		t.Fatalf("Run = %d, %v; want 2", n, err)
	}
	st, err := store.Open(cfg.OutDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var got string
	_ = st.EachAct(func(a *schema.Act) error {
		if a.Number == "2000/1" {
			got = a.Expression.VersionDate.Format("2006-01-02")
		}
		return nil
	})
	if got != "2026-06-01" {
		t.Errorf("stored version %q, want 2026-06-01", got)
	}
}

func TestRun_limit(t *testing.T) {
	srv := fixtureServer(t)
	defer srv.Close()
	cfg := baseCfg(t, srv)
	cfg.Limit = 1
	n, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if n != 1 {
		t.Errorf("imported %d acts, want 1 (limit)", n)
	}
}

func TestRun_defaultsClientAndNow(t *testing.T) {
	srv := fixtureServer(t)
	defer srv.Close()
	cfg := baseCfg(t, srv)
	cfg.Client = nil // exercise default client
	cfg.Now = time.Time{}
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatalf("Run with defaults: %v", err)
	}
}

func TestRun_listFetchError(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	cfg := baseCfg(t, srv)
	if _, err := Run(context.Background(), cfg); err == nil {
		t.Error("expected error when list fetch 404s")
	}
}

// A full-expression document that 404s is a per-act source quirk: the act is
// logged and skipped, not fatal. Mirrors ie's TestImportYear_actFetchSkipped.
func TestRun_fullFetchSkipped(t *testing.T) {
	fxDir := filepath.Join("..", "akn", "testdata")
	base := "/finlex/avoindata/v1/" + collection
	mux := http.NewServeMux()
	mux.HandleFunc(base, func(w http.ResponseWriter, r *http.Request) {
		b, _ := os.ReadFile(filepath.Join(fxDir, "list.sample.xml"))
		_, _ = w.Write(b)
	})
	// full-expression endpoints intentionally 404.
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cfg := baseCfg(t, srv)
	cfg.WithArticles = true
	n, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run should tolerate a 404 full-expression fetch, got: %v", err)
	}
	if n != 0 {
		t.Errorf("imported %d acts, want 0 (every full-expression fetch 404s)", n)
	}
}

// A mix of one healthy act and one 404 act: the healthy act is stored and the
// 404 act is skipped, so the run completes with a partial count.
func TestRun_partialFullFetchSkipped(t *testing.T) {
	fxDir := filepath.Join("..", "akn", "testdata")
	base := "/finlex/avoindata/v1/" + collection
	serve := func(file string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			b, _ := os.ReadFile(filepath.Join(fxDir, file))
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write(b)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc(base, serve("list.sample.xml"))
	mux.HandleFunc(base+"/2019/469/fin@", serve("act.sample.xml"))
	// /2025/51/fin@ intentionally left to 404 (NotFound default).
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cfg := baseCfg(t, srv)
	cfg.WithArticles = true
	n, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run should skip the 404 act and continue, got: %v", err)
	}
	if n != 1 {
		t.Errorf("imported %d acts, want 1 (one healthy, one 404)", n)
	}
	st, err := store.Open(cfg.OutDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.GetAct(schema.ResourceURI("fi", "laki", 2019, "2019/469")); err != nil {
		t.Errorf("healthy act not stored: %v", err)
	}
}
