// Package store wraps a goRDFlib graph as the lex triplestore. The persistent
// backend is Badger (a directory-based KV store); an in-memory variant backs
// tests. Acts are written as ELI/RDF triples (see internal/schema and
// docs/ontology.md) and read back with SPARQL. Full-text/vector search is a
// separate concern (a sibling index), not this package.
package store

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	rdf "github.com/tggo/goRDFlib"
	"github.com/tggo/goRDFlib/sparql"
	"github.com/tggo/goRDFlib/store/badgerstore"

	"github.com/tggo/lex/internal/schema"
)

const (
	nsRDF   = "http://www.w3.org/1999/02/22-rdf-syntax-ns#"
	rdfType = nsRDF + "type"
)

// Store is a lex triplestore over a goRDFlib graph.
type Store struct {
	g      *rdf.Graph
	closer io.Closer // backend; nil for the in-memory store
}

// OpenMemory returns an ephemeral in-memory store, for tests and tooling.
func OpenMemory() (*Store, error) {
	return &Store{g: rdf.NewGraph()}, nil
}

// Open opens (creating if needed) a Badger-backed store rooted at dir.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("store: mkdir %q: %w", dir, err)
	}
	bs, err := badgerstore.New(badgerstore.WithDir(dir))
	if err != nil {
		return nil, fmt.Errorf("store: open badger %q: %w", dir, err)
	}
	return &Store{g: rdf.NewGraph(rdf.WithStore(bs)), closer: bs}, nil
}

// Close releases the backend. Safe to call on an in-memory store.
func (s *Store) Close() error {
	if s.closer != nil {
		return s.closer.Close()
	}
	return nil
}

// Len reports the number of triples held.
func (s *Store) Len() (int, error) { return s.g.Len(context.Background()) }

// term constructors ---------------------------------------------------------

func uri(s string) rdf.URIRef         { return rdf.NewURIRefUnsafe(s) }
func langLit(s, l string) rdf.Literal { return rdf.NewLiteral(s, rdf.WithLang(l)) }
func dateLit(t time.Time) rdf.Literal {
	return rdf.NewLiteral(t.Format("2006-01-02"), rdf.WithDatatype(rdf.XSDDate))
}
func dtLit(t time.Time) rdf.Literal {
	return rdf.NewLiteral(t.UTC().Format(time.RFC3339), rdf.WithDatatype(rdf.XSDDateTime))
}
func plainLit(s string) rdf.Literal { return rdf.NewLiteral(s) }

func typeDocURI(a *schema.Act) string {
	return schema.NSid + url.PathEscape(string(a.Country)) + "/type/" + url.PathEscape(a.TypeSlug)
}

// maxTextPart bounds one stored text literal, in bytes. Badger keys (which embed
// the literal) are limited to 65000 bytes; escaping can double the text and the
// URIs take the rest.
const maxTextPart = 30000

// splitText cuts s into parts of at most max bytes without breaking a UTF-8
// character. Text that fits is returned as the only part.
func splitText(s string, max int) []string {
	var parts []string
	for len(s) > max {
		cut := max
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		parts = append(parts, s[:cut])
		s = s[cut:]
	}
	return append(parts, s)
}

// AddAct writes an act and its current expression as triples, in one batch. A
// storage failure is returned, never dropped.
// Everything stored for the act before is replaced, so importing into an existing
// dataset never mixes old and new text.
func (s *Store) AddAct(a *schema.Act) error {
	if a == nil || a.Expression == nil {
		return fmt.Errorf("store: nil act or expression")
	}
	e := a.Expression
	if e.VersionDate.IsZero() {
		return fmt.Errorf("store: expression missing version_date (ontology invariant)")
	}
	e.UniqueArticleNumbers()
	res, expr := a.ResourceURI(), a.ExpressionURI()
	if err := s.removeAct(res); err != nil {
		return fmt.Errorf("store: replace %s: %w", res, err)
	}

	var quads []rdf.Quad // Graph left nil: the default graph
	add := func(subj rdf.Subject, pred rdf.URIRef, obj rdf.Term) {
		quads = append(quads, rdf.Quad{Triple: rdf.Triple{Subject: subj, Predicate: pred, Object: obj}})
	}

	// Resource (work).
	add(uri(res), uri(rdfType), uri(schema.ClassLegalResource))
	add(uri(res), uri(schema.PredTypeDocument), uri(typeDocURI(a)))
	idLocal := a.IDLocal
	if idLocal == "" {
		idLocal = a.Number
	}
	add(uri(res), uri(schema.PredIdLocal), plainLit(idLocal))
	add(uri(res), uri(schema.PredIsRealizedBy), uri(expr))

	// Expression (current consolidated version).
	add(uri(expr), uri(rdfType), uri(schema.ClassLegalExpression))
	add(uri(expr), uri(schema.PredRealizes), uri(res))
	add(uri(expr), uri(schema.PredTitle), langLit(e.Title, e.LangTag))
	if e.LangAlpha3 != "" {
		add(uri(expr), uri(schema.PredLanguage), uri(schema.LanguageURI(e.LangAlpha3)))
	}
	add(uri(expr), uri(schema.PredVersionDate), dateLit(e.VersionDate))
	if !e.FirstInForceDate.IsZero() {
		add(uri(expr), uri(schema.PredFirstDateEntryInForce), dateLit(e.FirstInForceDate))
	}
	if u := e.Status.InForceURI(); u != "" {
		add(uri(expr), uri(schema.PredInForce), uri(u))
	}
	if e.Status == schema.StatusRepealed && !e.NoLongerInForce.IsZero() {
		add(uri(expr), uri(schema.PredDateNoLongerInForce), dateLit(e.NoLongerInForce))
	}
	if e.SourceURL != "" {
		add(uri(expr), uri(schema.PredSourceURL), uri(e.SourceURL))
	}
	if !e.RetrievedAt.IsZero() {
		add(uri(expr), uri(schema.PredRetrievedAt), dtLit(e.RetrievedAt))
	}

	// Articles.
	for _, art := range e.Articles {
		au := schema.ArticleURI(expr, art.Number)
		add(uri(expr), uri(schema.PredHasArticle), uri(au))
		add(uri(au), uri(rdfType), uri(schema.ClassArticle))
		add(uri(au), uri(schema.PredArticleNum), plainLit(art.Number))
		if art.Label != "" {
			add(uri(au), uri(schema.PredPrefLabel), langLit(art.Label, e.LangTag))
		}
		if parts := splitText(art.Text, maxTextPart); len(parts) == 1 {
			add(uri(au), uri(schema.PredArticleText), langLit(art.Text, e.LangTag))
		} else {
			for i, part := range parts {
				add(uri(au), uri(schema.PredArticleTextPart), langLit(fmt.Sprintf("%06d:%s", i, part), e.LangTag))
			}
		}
	}

	// Relationships.
	addRel := func(pred string, targets []string) {
		for _, t := range targets {
			add(uri(expr), uri(pred), uri(t))
		}
	}
	addRel(schema.PredAmends, e.Amends)
	addRel(schema.PredAmendedBy, e.AmendedBy)
	addRel(schema.PredRepeals, e.Repeals)
	addRel(schema.PredRepealedBy, e.RepealedBy)
	addRel(schema.PredCites, e.Cites)
	addRel(schema.PredConsolidates, e.Consolidates)

	// Other revisions: lightweight expression nodes (no title/articles), so the
	// title-filtered GetAct query keeps selecting only the current expression.
	for _, rv := range a.Revisions {
		rexpr := schema.ExpressionURI(res, rv.VersionDate, e.LangTag)
		if rexpr == expr {
			continue // never shadow the current expression node
		}
		add(uri(res), uri(schema.PredIsRealizedBy), uri(rexpr))
		add(uri(rexpr), uri(rdfType), uri(schema.ClassLegalExpression))
		add(uri(rexpr), uri(schema.PredRealizes), uri(res))
		add(uri(rexpr), uri(schema.PredVersionDate), dateLit(rv.VersionDate))
		if in := rv.Status.InForceURI(); in != "" {
			add(uri(rexpr), uri(schema.PredInForce), uri(in))
		}
		for _, t := range rv.AmendedBy {
			add(uri(rexpr), uri(schema.PredAmendedBy), uri(t))
		}
		for _, t := range rv.RepealedBy {
			add(uri(rexpr), uri(schema.PredRepealedBy), uri(t))
		}
	}
	if err := s.g.Store().AddN(context.Background(), quads); err != nil {
		return fmt.Errorf("store: write %s: %w", res, err)
	}
	return nil
}

// removeAct deletes the act's own triples: the work, its expressions and their
// articles. Links from other acts stay.
func (s *Store) removeAct(res string) error {
	ctx := context.Background()
	objects := func(subj, pred string) ([]rdf.URIRef, error) {
		p := uri(pred)
		var out []rdf.URIRef
		for o, err := range s.g.Objects(ctx, uri(subj), &p) {
			if err != nil {
				return nil, err
			}
			if u, ok := o.(rdf.URIRef); ok {
				out = append(out, u)
			}
		}
		return out, nil
	}
	exprs, err := objects(res, schema.PredIsRealizedBy)
	if err != nil {
		return err
	}
	if len(exprs) == 0 {
		return nil // not stored yet
	}
	subjects := []rdf.URIRef{uri(res)}
	for _, e := range exprs {
		arts, err := objects(e.Value(), schema.PredHasArticle)
		if err != nil {
			return err
		}
		subjects = append(append(subjects, e), arts...)
	}
	for _, subj := range subjects {
		if err := s.g.Remove(ctx, subj, nil, nil); err != nil {
			return err
		}
	}
	return nil
}

const prefixes = `PREFIX eli: <` + schema.NSeli + `>
PREFIX dct: <` + schema.NSdct + `>
PREFIX skos: <` + schema.NSskos + `>
PREFIX lex: <` + schema.NSlex + `>
`

// ListResourceURIs returns the URIs of every act (LegalResource) in the store,
// sorted for determinism.
func (s *Store) ListResourceURIs() ([]string, error) {
	q := prefixes + `SELECT ?r WHERE { ?r a eli:LegalResource }`
	res, err := sparql.Query(s.g, q)
	if err != nil {
		return nil, fmt.Errorf("store: list resources: %w", err)
	}
	out := make([]string, 0, len(res.Bindings))
	for _, row := range res.Bindings {
		out = append(out, text(row["r"]))
	}
	sort.Strings(out)
	return out, nil
}

// EachAct calls fn for every act in the store, in URI order.
func (s *Store) EachAct(fn func(*schema.Act) error) error {
	uris, err := s.ListResourceURIs()
	if err != nil {
		return err
	}
	for _, u := range uris {
		a, err := s.GetAct(u)
		if err != nil {
			return err
		}
		if err := fn(a); err != nil {
			return err
		}
	}
	return nil
}

// GetAct reconstructs an act from its resource URI. Returns an error if no such
// act is stored.
func (s *Store) GetAct(resURI string) (*schema.Act, error) {
	cc, slug, year, number, err := schema.ParseResourceURI(resURI)
	if err != nil {
		return nil, err
	}

	core := prefixes + fmt.Sprintf(`SELECT ?expr ?idlocal ?title ?lang ?vdate ?first ?inforce ?nolonger ?src ?retrieved WHERE {
  <%s> eli:is_realized_by ?expr .
  OPTIONAL { <%[1]s> eli:id_local ?idlocal }
  ?expr dct:title ?title ; eli:version_date ?vdate .
  OPTIONAL { ?expr eli:language ?lang }
  OPTIONAL { ?expr eli:first_date_entry_in_force ?first }
  OPTIONAL { ?expr eli:in_force ?inforce }
  OPTIONAL { ?expr eli:date_no_longer_in_force ?nolonger }
  OPTIONAL { ?expr lex:sourceURL ?src }
  OPTIONAL { ?expr lex:retrievedAt ?retrieved }
}`, resURI)

	res, err := sparql.Query(s.g, core)
	if err != nil {
		return nil, fmt.Errorf("store: core query: %w", err)
	}
	if len(res.Bindings) == 0 {
		return nil, fmt.Errorf("store: act %q not found", resURI)
	}
	row := res.Bindings[0]

	exprURI := text(row["expr"])
	e := &schema.Expression{
		Title:      text(row["title"]),
		LangTag:    lastSegment(exprURI),
		LangAlpha3: lastSegment(text(row["lang"])),
		SourceURL:  text(row["src"]),
		Status:     statusFromURI(text(row["inforce"])),
	}
	if e.VersionDate, err = parseDate(text(row["vdate"])); err != nil {
		return nil, fmt.Errorf("store: version_date: %w", err)
	}
	if v := text(row["first"]); v != "" {
		if e.FirstInForceDate, err = parseDate(v); err != nil {
			return nil, fmt.Errorf("store: first_in_force: %w", err)
		}
	}
	if v := text(row["nolonger"]); v != "" {
		if e.NoLongerInForce, err = parseDate(v); err != nil {
			return nil, fmt.Errorf("store: no_longer_in_force: %w", err)
		}
	}
	if v := text(row["retrieved"]); v != "" {
		if e.RetrievedAt, err = time.Parse(time.RFC3339, v); err != nil {
			return nil, fmt.Errorf("store: retrievedAt: %w", err)
		}
	}

	if e.Articles, err = s.articles(exprURI); err != nil {
		return nil, err
	}
	e.Amends = s.relTargets(exprURI, schema.PredAmends)
	e.AmendedBy = s.relTargets(exprURI, schema.PredAmendedBy)
	e.Repeals = s.relTargets(exprURI, schema.PredRepeals)
	e.RepealedBy = s.relTargets(exprURI, schema.PredRepealedBy)
	e.Cites = s.relTargets(exprURI, schema.PredCites)
	e.Consolidates = s.relTargets(exprURI, schema.PredConsolidates)

	revs, err := s.revisions(resURI, exprURI)
	if err != nil {
		return nil, err
	}

	return &schema.Act{
		Country: cc, TypeSlug: slug, Year: year, Number: number,
		Revisions: revs,
		IDLocal:   text(row["idlocal"]), Expression: e,
	}, nil
}

func (s *Store) articles(exprURI string) ([]schema.Article, error) {
	q := prefixes + fmt.Sprintf(`SELECT ?a ?num ?label ?text WHERE {
  <%s> lex:hasArticle ?a .
  ?a lex:number ?num .
  OPTIONAL { ?a lex:text ?text }
  OPTIONAL { ?a skos:prefLabel ?label }
}`, exprURI)
	res, err := sparql.Query(s.g, q)
	if err != nil {
		return nil, fmt.Errorf("store: articles query: %w", err)
	}
	long, err := s.longTexts(exprURI)
	if err != nil {
		return nil, err
	}
	arts := make([]schema.Article, 0, len(res.Bindings))
	for _, row := range res.Bindings {
		body := text(row["text"])
		if body == "" {
			body = long[text(row["a"])]
		}
		arts = append(arts, schema.Article{
			Number: text(row["num"]),
			Label:  text(row["label"]),
			Text:   body,
		})
	}
	sort.Slice(arts, func(i, j int) bool { return numLess(arts[i].Number, arts[j].Number) })
	return arts, nil
}

// longTexts reassembles the texts stored as lex:textPart, keyed by article URI.
func (s *Store) longTexts(exprURI string) (map[string]string, error) {
	res, err := sparql.Query(s.g, prefixes+fmt.Sprintf(`SELECT ?a ?part WHERE {
  <%s> lex:hasArticle ?a .
  ?a lex:textPart ?part .
}`, exprURI))
	if err != nil {
		return nil, fmt.Errorf("store: long texts query: %w", err)
	}
	parts := map[string][]string{}
	for _, row := range res.Bindings {
		a := text(row["a"])
		parts[a] = append(parts[a], text(row["part"]))
	}
	out := make(map[string]string, len(parts))
	for a, ps := range parts {
		sort.Strings(ps) // the zero-padded "NNNNNN:" prefix gives the order
		var b strings.Builder
		for _, p := range ps {
			_, body, _ := strings.Cut(p, ":")
			b.WriteString(body)
		}
		out[a] = b.String()
	}
	return out, nil
}

// revisions returns the act's expressions other than the current one
// (currentExpr), i.e. the metadata-only revision nodes — those realizing the
// resource but carrying no title — sorted by version date.
func (s *Store) revisions(resURI, currentExpr string) ([]schema.Revision, error) {
	q := prefixes + fmt.Sprintf(`SELECT ?expr ?vdate ?inforce WHERE {
  <%s> eli:is_realized_by ?expr .
  ?expr eli:version_date ?vdate .
  OPTIONAL { ?expr eli:in_force ?inforce }
  FILTER NOT EXISTS { ?expr dct:title ?t }
}`, resURI)
	res, err := sparql.Query(s.g, q)
	if err != nil {
		return nil, fmt.Errorf("store: revisions query: %w", err)
	}
	var out []schema.Revision
	for _, row := range res.Bindings {
		expr := text(row["expr"])
		if expr == currentExpr {
			continue // defensive: the current expression is not a revision
		}
		vd, err := parseDate(text(row["vdate"]))
		if err != nil {
			return nil, fmt.Errorf("store: revision version_date: %w", err)
		}
		out = append(out, schema.Revision{
			VersionDate: vd,
			Status:      statusFromURI(text(row["inforce"])),
			AmendedBy:   s.relTargets(expr, schema.PredAmendedBy),
			RepealedBy:  s.relTargets(expr, schema.PredRepealedBy),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].VersionDate.Before(out[j].VersionDate) })
	return out, nil
}

func (s *Store) relTargets(exprURI, pred string) []string {
	q := fmt.Sprintf(`SELECT ?t WHERE { <%s> <%s> ?t }`, exprURI, pred)
	res, err := sparql.Query(s.g, q)
	if err != nil || len(res.Bindings) == 0 {
		return nil
	}
	out := make([]string, 0, len(res.Bindings))
	for _, row := range res.Bindings {
		out = append(out, text(row["t"]))
	}
	sort.Strings(out)
	return out
}

// DumpSorted writes all triples as sorted N-Triples — deterministic output for
// golden tests.
func (s *Store) DumpSorted(w io.Writer) error {
	var lines []string
	for tr, err := range s.g.Triples(context.Background(), nil, nil, nil) {
		if err != nil {
			return fmt.Errorf("store: dump: %w", err)
		}
		lines = append(lines, fmt.Sprintf("%s %s %s .", tr.Subject.N3(), tr.Predicate.N3(), tr.Object.N3()))
	}
	sort.Strings(lines)
	for _, l := range lines {
		if _, err := fmt.Fprintln(w, l); err != nil {
			return err
		}
	}
	return nil
}

// helpers -------------------------------------------------------------------

func text(t rdf.Term) string {
	switch v := t.(type) {
	case nil:
		return ""
	case rdf.Literal:
		return v.Lexical()
	case rdf.URIRef:
		return v.Value()
	default:
		return v.String()
	}
}

func lastSegment(s string) string {
	if s == "" {
		return ""
	}
	if i := strings.LastIndex(s, "/"); i >= 0 {
		return s[i+1:]
	}
	return s
}

func parseDate(s string) (time.Time, error) { return time.Parse("2006-01-02", s) }

func statusFromURI(u string) schema.Status {
	switch u {
	case schema.InForceInForce:
		return schema.StatusInForce
	case schema.InForceNotInForce:
		return schema.StatusRepealed
	default:
		return schema.StatusUnknown
	}
}

// numLess orders article numbers numerically when possible, lexically otherwise.
func numLess(a, b string) bool {
	ai, aerr := strconv.Atoi(a)
	bi, berr := strconv.Atoi(b)
	if aerr == nil && berr == nil {
		return ai < bi
	}
	return a < b
}
