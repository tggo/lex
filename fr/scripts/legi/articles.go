package legi

import (
	"encoding/xml"
	"sort"
	"strings"
	"time"

	"github.com/tggo/lex/internal/schema"
)

// inline lists the markup inside running text; every other element (p, br, td,
// …) separates words.
var inline = map[string]bool{"a": true, "b": true, "i": true, "em": true, "strong": true, "sup": true, "sub": true, "u": true, "font": true, "span": true, "acronym": true}

// articleText turns the HTML-like content of <CONTENU> into plain text.
func articleText(inner string) string {
	dec := xml.NewDecoder(strings.NewReader("<x>" + inner + "</x>"))
	dec.Strict = false
	dec.Entity = xml.HTMLEntity
	var b strings.Builder
	separate := func(n xml.Name) {
		if !inline[strings.ToLower(n.Local)] {
			b.WriteByte(' ')
		}
	}
	for {
		tok, err := dec.Token()
		if err != nil {
			return strings.Join(strings.Fields(b.String()), " ")
		}
		switch t := tok.(type) {
		case xml.StartElement:
			separate(t.Name)
		case xml.EndElement:
			separate(t.Name)
		case xml.CharData:
			b.Write(t)
		}
	}
}

// label builds a human article label, e.g. "Article 1".
func label(num string) string {
	num = strings.TrimSpace(num)
	if num == "" {
		return "Article"
	}
	return "Article " + num
}

// ToArticle maps one parsed LEGI ARTICLE into a schema.Article.
func ToArticle(a *Article) schema.Article {
	return schema.Article{
		Number: strings.TrimSpace(a.Meta.Num),
		Label:  label(a.Meta.Num),
		Text:   articleText(a.Contenu.Inner),
	}
}

// notInForce lists article states that never apply, whatever their dates say.
var notInForce = map[string]bool{"MODIFIE_MORT_NE": true, "ANNULE": true, "DISJOINT": true, "TRANSFERE": true}

// BuildArticles picks, for each article number, the one version that applies on
// asOf. LEGI ships every historical and future version of an article as its own
// file, so taking them all would mix superseded wording with the current law.
//
// A version applies when DATE_DEBUT <= asOf < DATE_FIN. If several articles with
// one number apply (say, article 1 of a decree and of its annex), all are kept:
// the latest one has the plain number, the others "1 (LEGIARTI…)". For a repealed text (repealed = true) nothing applies any
// more, and the last version of each article is kept instead.
//
// It also returns the outgoing <LIENS> of the chosen versions. Order is by
// article id, for determinism.
func BuildArticles(versions map[string]*Article, repealed bool, asOf time.Time) ([]schema.Article, []Lien) {
	ids := make([]string, 0, len(versions))
	for id := range versions {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	chosen := map[string]string{} // article number → version id
	var applicable []string
	for _, id := range ids {
		a := versions[id]
		num := articleNumber(id, a)
		start, end := parseDate(a.Meta.DateDebut), parseDate(a.Meta.DateFin)
		if notInForce[strings.TrimSpace(a.Meta.Etat)] || start.After(asOf) || strings.HasPrefix(strings.TrimSpace(a.Meta.DateDebut), "2999") {
			// 2999-01-01 as the start: enters into force on a date not yet set
			continue
		}
		if !repealed && !end.IsZero() && !end.After(asOf) {
			continue
		}
		applicable = append(applicable, id)
		if prev, ok := chosen[num]; ok && parseDate(versions[prev].Meta.DateDebut).After(start) {
			continue
		}
		chosen[num] = id
	}

	var arts []schema.Article
	var liens []Lien
	for _, id := range applicable {
		a := versions[id]
		num := articleNumber(id, a)
		if chosen[num] != id {
			if repealed {
				continue
			}
			num += " (" + id + ")"
		}
		art := ToArticle(a)
		art.Number = num
		arts = append(arts, art)
		liens = append(liens, a.Liens...)
	}
	return arts, liens
}

// articleNumber is the article's number, or its LEGIARTI id when it has none
// (annexes), so that two unnumbered articles never share a URI.
func articleNumber(id string, a *Article) string {
	if n := strings.TrimSpace(a.Meta.Num); n != "" {
		return n
	}
	return id
}
