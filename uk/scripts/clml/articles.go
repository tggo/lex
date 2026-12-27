package clml

import (
	"encoding/xml"
	"fmt"
	"sort"
	"strings"

	"github.com/tggo/lex/internal/schema"
)

// inline lists the markup inside running text; every other element separates
// words.
var inline = map[string]bool{
	"Abbreviation": true, "Acronym": true, "Addition": true, "Character": true, "Citation": true,
	"CitationSubRef": true, "CommentaryRef": true, "Definition": true, "Emphasis": true, "Expanded": true,
	"ExternalLink": true, "FootnoteRef": true, "Inferior": true, "InlineAmendment": true, "InternalLink": true,
	"MarginNoteRef": true, "Repeal": true, "SmallCaps": true, "Span": true, "Strong": true,
	"Substitution": true, "Superior": true, "Term": true, "Underline": true,
}

// flattenText turns raw inner XML into whitespace-collapsed plain text. CLML
// bodies are deeply nested (P1para/P2/P3/Text…); all character data is kept.
func flattenText(inner string) string {
	dec := xml.NewDecoder(strings.NewReader("<x>" + inner + "</x>"))
	var b strings.Builder
	separate := func(n xml.Name) {
		if !inline[n.Local] {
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

// Articles extracts one lex Article per section, then one per schedule.
//
// A section is a <P1>, normally wrapped in a <P1group> that carries its title.
// Both sit directly in the body or under Part, Chapter and cross-heading blocks.
// Text the act inserts into other acts is inside its own section, so it never
// yields sections of its own.
func Articles(l *Legislation) []schema.Article {
	var out []schema.Article
	add := func(num, label, inner string) {
		if num == "" {
			num = label // an unnumbered provision is known by its title
		}
		if num != "" {
			out = append(out, schema.Article{Number: num, Label: label, Text: flattenText(inner)})
		}
	}
	dec := xml.NewDecoder(strings.NewReader("<x>" + l.Body.Inner + "</x>"))
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		se, ok := tok.(xml.StartElement)
		if !ok || (se.Name.Local != "P1group" && se.Name.Local != "P1") {
			continue
		}
		var g struct {
			Title   innerXML `xml:"Title"`
			Pnumber innerXML `xml:"Pnumber"` // of a bare P1; inserted numbers are marked up
			P1      []struct {
				Pnumber innerXML `xml:"Pnumber"`
				Inner   string   `xml:",innerxml"`
			} `xml:"P1"`
			Inner string `xml:",innerxml"`
		}
		if dec.DecodeElement(&g, &se) != nil {
			break
		}
		title := flattenText(g.Title.Inner)
		switch len(g.P1) {
		case 0:
			add(flattenText(g.Pnumber.Inner), title, g.Inner)
		case 1:
			add(flattenText(g.P1[0].Pnumber.Inner), title, g.Inner)
		default: // several sections under one title
			for _, p := range g.P1 {
				add(flattenText(p.Pnumber.Inner), title, p.Inner)
			}
		}
	}
	for i, s := range l.Schedules {
		num := flattenText(s.Number.Inner)
		if num == "" {
			num = fmt.Sprintf("Schedule %d", i+1)
		}
		add(num, flattenText(s.Title.Inner), s.Inner)
	}
	return out
}

type innerXML struct {
	Inner string `xml:",innerxml"`
}

func sortStrings(s []string) { sort.Strings(s) }
