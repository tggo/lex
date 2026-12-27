# The lex ontology — the scraper ⇄ server contract

Every scraper, for every country, emits RDF triples conforming to this
document. The `lex` server only understands this vocabulary. If it isn't
described here, the server won't use it. Keep this file authoritative.

## Vocabularies used

| Prefix | Namespace | Use |
|--------|-----------|-----|
| `eli`  | `http://data.europa.eu/eli/ontology#` | legislation backbone (acts, versions, relations) |
| `dct`  | `http://purl.org/dc/terms/` | titles, dates, language, publisher |
| `skos` | `http://www.w3.org/2004/02/skos/core#` | labels, alt labels |
| `xsd`  | `http://www.w3.org/2001/XMLSchema#` | datatypes |
| `lex`  | `https://lex.dev/ontology#` | the few things ELI lacks (article nodes, source snapshot) |

ELI is chosen because it is purpose-built for legislation and models the
amend/repeal/cite web as first-class properties. Where ELI is silent (e.g. a
machine node for an individual *article* inside an act), we add minimal `lex:`
terms rather than inventing a parallel scheme.

## FRBR layering (this is how versioning works)

ELI inherits FRBR. We use two of the three levels in v1:

- **LegalResource** (`eli:LegalResource`) — the act as an abstract work,
  identity stable across all amendments. e.g. "the Civil Code of Ukraine".
- **LegalExpression** (`eli:LegalExpression`) — a concrete consolidated version
  at a point in time, in a language. v1 stores **one** expression per act: the
  current consolidated text, tagged with its `eli:version_date`.

Relationships (`eli:amends`, `eli:cites`, …) connect *expressions* where the
source provides that precision, otherwise *resources*.

**Metadata-only expressions (revision timeline).** A resource MAY also have
extra `eli:LegalExpression` nodes for past/scheduled revisions, carrying
`eli:version_date`, `eli:in_force`, and amend/repeal edges but **no
`dct:title`** and no articles. The absence of `dct:title` is the marker that
distinguishes these lightweight revision nodes from the one current
consolidated expression — readers select the current text by requiring a title.
See ADR-0014.

## URI scheme

ELI-style, mirroring the source's stable identifiers so URIs are reconstructible:

```
Resource:    https://lex.dev/eli/<cc>/<type>/<year>/<number>
Expression:  https://lex.dev/eli/<cc>/<type>/<year>/<number>/<version_date>/<lang>
Article:     <expression-uri>/art_<n>
```

`<cc>` is ISO 3166-1 alpha-2 lowercase (`ua`). `<type>` is a country-mapped
slug (see country README; for UA: `zakon`, `kodeks`, `postanova-kmu`,
`ukaz-prezydenta`, `nakaz`, `konstytutsiya`).

## Required triples per act

### Resource (work)
```turtle
<res> a eli:LegalResource ;
  eli:type_document <type-uri> ;          # the act type
  eli:id_local "254к/96-вр" ;             # source's native id
  eli:is_realized_by <expr> .             # link to current expression
```

### Expression (current consolidated version)
```turtle
<expr> a eli:LegalExpression ;
  eli:realizes <res> ;
  dct:title "Цивільний кодекс України"@uk ;
  eli:language <http://publications.europa.eu/resource/authority/language/UKR> ;
  eli:version_date "2026-01-01"^^xsd:date ;            # as-of date (MANDATORY)
  eli:first_date_entry_in_force "2004-01-01"^^xsd:date ;
  eli:in_force <http://data.europa.eu/eli/ontology#InForce-inForce> ;  # or NotInForce
  eli:date_no_longer_in_force "..."^^xsd:date ;        # only if repealed
  lex:sourceURL <https://zakon.rada.gov.ua/laws/show/435-15> ;
  lex:retrievedAt "2026-05-27T10:00:00Z"^^xsd:dateTime ;
  lex:hasArticle <expr/art_1>, <expr/art_2> ... .
```

### Article (lex extension)
```turtle
<expr/art_1> a lex:Article ;
  lex:number "1" ;
  skos:prefLabel "Стаття 1"@uk ;
  lex:text "..." .            # plain text of the article; goes into FTS5
```

An article text over 30 000 bytes does not fit in one literal (Badger limits keys
to 65 000 bytes, see ADR-0030). It is stored **instead of** `lex:text` as ordered
parts, each prefixed with a six-digit index; readers sort and join them:
```turtle
<expr/art_41> lex:textPart "000000:first part…", "000001:second part…" .
```
Scrapers do not deal with this: `internal/store` splits and joins.

`lex:number` is unique within an expression, because it is part of the article
URI. When a number repeats (annexes and supplementary provisions start again
from 1), later ones become `1 (2)`, `1 (3)`, … in document order.

### Relationships (graph edges — queried via SPARQL)
```turtle
<expr-A> eli:amends      <res-B> .   # and/or eli:amended_by
<expr-A> eli:repeals     <res-B> .   # eli:repealed_by
<expr-A> eli:cites       <res-B> .
<expr>   eli:consolidates <res> .
```

## Mandatory invariants (server relies on these)

1. Every `eli:LegalExpression` MUST have `eli:version_date` and an in-force
   status. No version date → the scraper drops the record, never guesses.
2. Article text for FTS lives in `lex:text` (or `lex:textPart`) on `lex:Article`; act title in
   `dct:title` on the expression.
3. All literals carry a language tag where natural language (`@uk`).
4. URIs are deterministic from source ids — re-running a scraper is idempotent.

## What the server builds from this

- **FTS5 index**: rows = (`uri`, `act_uri`, `kind` ∈ {title,article}, `text`,
  `lang`). Populated from `dct:title` and `lex:text`.
- **SPARQL queries**: `list_amendments` follows `eli:amends`/`eli:amended_by`;
  `find_related` follows `eli:cites`; `get_act` / `get_article` resolve URIs.

## Changing this contract

Bump nothing silently. A breaking change to required triples is an ADR and a
coordinated scraper update. Additive optional triples are fine.
