# ADR 0030 — Long article texts are stored in parts

- **Status**: Accepted
- **Date**: 2026-12-27

## Context

Badger limits a key to 65 000 bytes, and goRDFlib keeps the object value of a
triple in its keys. An article text over that limit could not be written. With
goRDFlib 0.1.9 the failure was only logged, so such articles were dropped from
the graph without an error: search found them (the FTS index has no limit), but
`get_article` had no text. The published datasets lost 96 articles for Ukraine,
36 for Ireland, 8 for Australia, 3 for Spain and 1 for the UK.

goRDFlib 0.11 returns the error, so an import would now stop instead.

## Decision

`internal/store` splits a text over 30 000 bytes into parts and stores them as
`lex:textPart "000000:…"`, `"000001:…"` **instead of** `lex:text`; reading an act
sorts and joins them. 30 000 leaves room for escaping, which can double the
text, and for the URIs in the same key.

## Consequences

- Scrapers are not affected: they keep passing the full text.
- Datasets built before this ADR stay readable.
- An older `lex` binary reads a new dataset, but still does not see the long
  articles, exactly as before.
- A consumer that queries the graph directly must handle both predicates.
