// Package uslm parses United States Code USLM (United States Legislative
// Markup) XML — the official per-title bulk format published by the Office of
// the Law Revision Counsel (uscode.house.gov) — into lex schema.Act values. It
// is pure and offline: HTTP fetching lives in the importer CLI, parsing/mapping
// lives here so it can be golden-tested without the network. See ADR-0020 and
// us/README.md for the format and the legal basis (US Government edicts are in
// the public domain).
//
// Each USC title is modeled as one lex Act (the "work"); its USLM <section>
// elements become lex:Article nodes. Title/chapter context is preserved in the
// article label so search keeps the structural breadcrumb.
package uslm

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/tggo/lex/internal/schema"
)

// Country is the ISO code for the United States (federal).
const Country schema.CountryCode = "us"

// ELI language metadata for US English.
const (
	langTag    = "en"
	langAlpha3 = "ENG"
)

// Document is the root element of a US Code title file: <uscDoc> in the OLRC
// bulk files (USLM 1.0).
type Document struct {
	XMLName xml.Name
	Meta    Meta `xml:"meta"`
	Main    Main `xml:"main"`
}

// Meta is the <meta> block carrying publication metadata.
type Meta struct {
	DocNumber          string `xml:"docNumber"`
	DocPublicationName string `xml:"docPublicationName"`
	Title              string `xml:"title"`    // dc:title, e.g. "Title 1 - General Provisions"
	Created            string `xml:"created"`  // dcterms:created, YYYY-MM-DD
	Modified           string `xml:"modified"` // dcterms:modified, RFC3339-ish
}

// Main wraps the document body; a per-title file has exactly one <title>.
type Main struct {
	Title Title `xml:"title"`
}

// Title is a USC title (the act/work).
type Title struct {
	Identifier string    `xml:"identifier,attr"` // e.g. "/us/usc/t1"
	Num        Num       `xml:"num"`
	Heading    string    `xml:"heading"`
	Sections   []Section `xml:"-"` // every section at any depth, in document order
}

// Section is a single USC section — mapped to a lex:Article.
type Section struct {
	Identifier  string // e.g. "/us/usc/t1/s1"
	Status      string // e.g. "repealed" (absent = operative)
	StartPeriod string
	Num         Num
	Heading     string
	Text        string // plain text: chapeau, subsections, paragraphs, …
}

// Num is a numbered-element label carrying the @value and display text.
type Num struct {
	Value string `xml:"value,attr"`
	Text  string `xml:",chardata"`
}

// ParseDocument decodes a USLM per-title XML file.
func ParseDocument(b []byte) (*Document, error) {
	var d Document
	if err := xml.Unmarshal(b, &d); err != nil {
		return nil, fmt.Errorf("uslm: parse document: %w", err)
	}
	if d.XMLName.Local != "uscDoc" {
		return nil, fmt.Errorf("uslm: root element is %q, want uscDoc", d.XMLName.Local)
	}
	secs, err := parseSections(b)
	if err != nil {
		return nil, err
	}
	d.Main.Title.Sections = secs
	return &d, nil
}

// notLaw lists elements that surround the law without being its text: editorial
// notes (which may quote whole sections of other acts), source credits, and
// tables of contents.
var notLaw = map[string]bool{"note": true, "notes": true, "sourceCredit": true, "toc": true}

// parseSections collects every <section> of the title. Sections sit at any
// depth (title, chapter, subchapter, part, subpart, …), so the file is walked
// as a token stream instead of being mapped level by level.
func parseSections(b []byte) ([]Section, error) {
	var out []Section
	dec := xml.NewDecoder(bytes.NewReader(b))
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("uslm: parse sections: %w", err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		switch {
		case notLaw[se.Name.Local]:
			err = dec.Skip()
		case se.Name.Local == "section":
			var s Section
			s, err = parseSection(dec, se)
			out = append(out, s)
		}
		if err != nil {
			return nil, fmt.Errorf("uslm: parse sections: %w", err)
		}
	}
}

// parseSection reads one <section>, whose start tag was just consumed. Its own
// <num> and <heading> become the label; all other content becomes the text.
func parseSection(dec *xml.Decoder, start xml.StartElement) (Section, error) {
	s := Section{
		Identifier:  attr(start, "identifier"),
		Status:      attr(start, "status"),
		StartPeriod: attr(start, "startPeriod"),
	}
	var body strings.Builder
	for depth := 0; ; {
		tok, err := dec.Token()
		if err != nil {
			return s, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch {
			case notLaw[t.Name.Local] || footnoteMark(t):
				if err := dec.Skip(); err != nil {
					return s, err
				}
			case depth == 0 && t.Name.Local == "num":
				s.Num.Value = attr(t, "value")
				if s.Num.Text, err = elementText(dec); err != nil {
					return s, err
				}
			case depth == 0 && t.Name.Local == "heading":
				if s.Heading, err = elementText(dec); err != nil {
					return s, err
				}
			default:
				depth++
				separate(&body, t.Name)
			}
		case xml.EndElement:
			if depth == 0 {
				s.Text = strings.Join(strings.Fields(body.String()), " ")
				return s, nil
			}
			depth--
			separate(&body, t.Name)
		case xml.CharData:
			body.Write(t)
		}
	}
}

// inline lists elements inside running text; every other element is a block
// whose edges separate words.
var inline = map[string]bool{"ref": true, "i": true, "b": true, "sup": true, "sub": true, "inline": true, "date": true, "term": true, "span": true}

func separate(b *strings.Builder, n xml.Name) {
	if !inline[n.Local] {
		b.WriteByte(' ')
	}
}

// elementText returns the whitespace-collapsed text of the element whose start
// tag was just consumed, up to and including its end tag.
func elementText(dec *xml.Decoder) (string, error) {
	var b strings.Builder
	for depth := 0; ; {
		tok, err := dec.Token()
		if err != nil {
			return "", err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if notLaw[t.Name.Local] || footnoteMark(t) {
				if err := dec.Skip(); err != nil {
					return "", err
				}
				continue
			}
			depth++
			separate(&b, t.Name)
		case xml.EndElement:
			if depth == 0 {
				return strings.Join(strings.Fields(b.String()), " "), nil
			}
			depth--
			separate(&b, t.Name)
		case xml.CharData:
			b.Write(t)
		}
	}
}

// footnoteMark reports whether the element is the number of a footnote. Kept, it
// would run into the text: "section 5753" + "2" reads as section 57532.
func footnoteMark(se xml.StartElement) bool {
	return se.Name.Local == "ref" && attr(se, "class") == "footnoteRef"
}

func attr(se xml.StartElement, name string) string {
	for _, a := range se.Attr {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

// titleNumber extracts the USC title number from the title @identifier
// ("/us/usc/t1" → "1"). Falls back to the <num value="…">.
func titleNumber(t *Title) string {
	if n, ok := strings.CutPrefix(t.Identifier, "/us/usc/t"); ok && n != "" {
		return n
	}
	return strings.TrimSpace(t.Num.Value)
}

// sectionNumber returns the USC section number, preferring the <num @value>.
func sectionNumber(s *Section) string {
	if v := strings.TrimSpace(s.Num.Value); v != "" {
		return v
	}
	// Fall back to the tail of the identifier ("/us/usc/t1/s1" → "1").
	if i := strings.LastIndex(s.Identifier, "/s"); i >= 0 {
		return s.Identifier[i+2:]
	}
	return ""
}

// statusOf maps a section's @status to a schema.Status. USLM marks repealed,
// omitted, transferred, etc. via @status; an absent status is operative.
func statusOf(status string) schema.Status {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "":
		return schema.StatusInForce
	case "operational", "operative":
		return schema.StatusInForce
	case "repealed", "omitted", "transferred", "renumbered", "expired", "eliminated":
		return schema.StatusRepealed
	default:
		return schema.StatusUnknown
	}
}

// parseDate parses a YYYY-MM-DD date (UTC). Empty/invalid input yields zero.
func parseDate(s string) time.Time {
	if len(s) >= 10 {
		if t, err := time.Parse("2006-01-02", s[:10]); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// versionDate is the MANDATORY as-of date. USLM per-title files are release
// points: dcterms:modified / dcterms:created in <meta> record when the title
// text was published. We prefer dcterms:modified (the release-point date),
// falling back to dcterms:created, then to the first section's @startPeriod.
// Documented in ADR-0020.
func versionDate(d *Document) time.Time {
	if t := parseDate(d.Meta.Modified); !t.IsZero() {
		return t
	}
	if t := parseDate(d.Meta.Created); !t.IsZero() {
		return t
	}
	for _, s := range d.Main.Title.Sections {
		if t := parseDate(s.StartPeriod); !t.IsZero() {
			return t
		}
	}
	return time.Time{}
}

// titleStatus collapses the title's section statuses into a work-level status:
// in force if any section is operative, repealed only if every section is gone.
func titleStatus(secs []Section) schema.Status {
	any := false
	allRepealed := true
	for _, s := range secs {
		any = true
		if statusOf(s.Status) != schema.StatusRepealed {
			allRepealed = false
		}
	}
	if !any {
		return schema.StatusUnknown
	}
	if allRepealed {
		return schema.StatusRepealed
	}
	return schema.StatusInForce
}

// Articles builds lex:Article nodes from the title's sections, in document
// order, skipping sections without a usable number. Congress has enacted a few
// section numbers twice; the second one gets the number "5757 (2)" so that the
// two texts never share a URI.
func Articles(t *Title) []schema.Article {
	secs := t.Sections
	out := make([]schema.Article, 0, len(secs))
	seen := map[string]int{}
	for i := range secs {
		s := &secs[i]
		num := sectionNumber(s)
		if num == "" {
			continue
		}
		if seen[num]++; seen[num] > 1 {
			num = fmt.Sprintf("%s (%d)", num, seen[num])
		}
		label := strings.TrimSpace(s.Num.Text)
		if h := strings.TrimSpace(s.Heading); h != "" {
			if label != "" {
				label += " " + h
			} else {
				label = h
			}
		}
		out = append(out, schema.Article{
			Number: num,
			Label:  label,
			Text:   s.Text,
		})
	}
	return out
}

// ToAct assembles a schema.Act from a parsed USLM title document.
// retrievedAt is recorded as lex:retrievedAt; sourceURL is the OLRC download
// path the importer fetched the title from.
func ToAct(d *Document, sourceURL string, retrievedAt time.Time) (*schema.Act, error) {
	t := &d.Main.Title
	num := titleNumber(t)
	if num == "" {
		return nil, fmt.Errorf("uslm: cannot determine title number from %q", t.Identifier)
	}

	title := strings.TrimSpace(d.Meta.Title)
	if title == "" {
		// Compose from the title's own num + heading, e.g. "Title 1—GENERAL …".
		title = strings.TrimSpace(strings.TrimSpace(t.Num.Text) + " " + strings.TrimSpace(t.Heading))
	}

	secs := t.Sections
	exp := &schema.Expression{
		Title:       title,
		LangTag:     langTag,
		LangAlpha3:  langAlpha3,
		VersionDate: versionDate(d),
		Status:      titleStatus(secs),
		SourceURL:   sourceURL,
		RetrievedAt: retrievedAt,
		Articles:    Articles(t),
	}

	return &schema.Act{
		Country:    Country,
		TypeSlug:   "usc-title",
		Year:       versionDate(d).Year(),
		Number:     "title-" + num,
		IDLocal:    "usc/title-" + num,
		Expression: exp,
	}, nil
}
