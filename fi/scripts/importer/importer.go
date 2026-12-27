// Package importer fetches Finnish legislation from the Finlex open-data REST
// API (opendata.finlex.fi) and loads it into a lex Badger triplestore. Network
// access lives here; parsing/mapping is in package akn and is tested offline.
// Finnish normative acts are not objects of copyright and the open dataset is
// CC BY 4.0 (attribution: Finlex / Ministry of Justice, Edita Publishing); the
// API is the official machine channel (no HTML crawling). See ADR-0019.
package importer

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/tggo/lex/fi/scripts/akn"
	"github.com/tggo/lex/internal/search"
	"github.com/tggo/lex/internal/store"
)

// Defaults for the live Finlex open-data API.
const (
	DefaultBase = "https://opendata.finlex.fi/finlex/avoindata/v1"
	DefaultUA   = "lex/0.1 (+https://github.com/tggo/lex)"
	// DefaultRatePerSec throttles requests to be a polite client.
	DefaultRatePerSec = 2.0 // Finlex answers 429 at 5/s
	// collection is the AKN collection path for consolidated ("ajantasa") statutes.
	collection = "akn/fi/act/statute-consolidated"
	// pageLimit is the per-request page size. The Finlex open-data API caps
	// "limit" at 10 (a higher value yields HTTP 400), so we page in tens.
	pageLimit  = 10
	maxRetries = 4
)

// Config controls an import run.
type Config struct {
	BaseURL      string       // API base, e.g. https://opendata.finlex.fi/finlex/avoindata/v1
	OutDir       string       // Badger store directory
	IndexPath    string       // FTS index file; if empty, no index is built
	Lang         string       // search stemming language
	UA           string       // HTTP User-Agent
	Client       *http.Client // defaults to a client with a 2-minute timeout if nil
	Now          time.Time    // retrieval timestamp recorded on each act
	Limit        int          // total number of statutes to import (0 = all available)
	WithArticles bool         // parse each act's body sections (§) into lex:Article
	RatePerSec   float64      // request rate limit; <=0 disables throttling
}

// Run pages the consolidated-statute collection and writes acts to the store.
// It returns the number of acts written.
func Run(ctx context.Context, cfg Config) (int, error) {
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: 2 * time.Minute} // a stalled request must not hang the run
	}
	if cfg.Now.IsZero() {
		cfg.Now = time.Now().UTC()
	}

	c := &client{cfg: cfg, limiter: newLimiter(cfg.RatePerSec)}

	st, err := store.Open(cfg.OutDir)
	if err != nil {
		return 0, err
	}
	defer st.Close()

	// Optional full-text index, built incrementally alongside the store.
	if cfg.IndexPath != "" {
		idx, err := search.OpenLang(cfg.IndexPath, cfg.Lang)
		if err != nil {
			return 0, err
		}
		defer idx.Close()
		c.idx = idx
	}

	total := 0
	// The list endpoint pages by cursor: "lastSeen" is the expression URI of the
	// last document of the previous page. A page shorter than the limit is the
	// last one.
	//
	// Each statute is listed once per language (fin@, swe@) and per consolidated
	// version, oldest first. We store the last Finnish one, so a listed document
	// waits in latest until the listing moves on to another statute.
	var latest *akn.Document
	latestKey, statutes := "", 0
	flush := func() error {
		if latest == nil {
			return nil
		}
		n, err := c.store(ctx, st, latest)
		latest = nil
		total += n
		statutes++
		return err
	}
	for cursor := ""; ; {
		u := fmt.Sprintf("%s/%s?limit=%d", cfg.BaseURL, collection, pageLimit)
		if cursor != "" {
			u += "&lastSeen=" + url.QueryEscape(cursor)
		}
		b, err := c.fetch(ctx, u)
		if err != nil {
			return total, err
		}
		docs, err := akn.ParseList(b)
		if err != nil {
			return total, err
		}
		for _, d := range docs {
			key, version, finnish := strings.Cut(d.Cursor(), "/fin@")
			if !finnish {
				continue
			}
			if key != latestKey {
				// Store/index failures are fatal: they indicate a broken
				// sink, not a quirk of one source document.
				if err := flush(); err != nil {
					return total, err
				}
				if cfg.Limit > 0 && statutes >= cfg.Limit {
					return total, nil
				}
				latestKey = key
			} else if latest != nil {
				if _, prev, _ := strings.Cut(latest.Cursor(), "/fin@"); version < prev {
					continue
				}
			}
			latest = d
		}
		if len(docs) < pageLimit {
			break
		}
		next := docs[len(docs)-1].Cursor()
		if next == "" || next == cursor {
			return total, fmt.Errorf("finlex paging is stuck after %q", cursor)
		}
		cursor = next
	}
	if err := flush(); err != nil {
		return total, err
	}
	return total, nil
}

// client bundles the run config with a rate limiter.
type client struct {
	cfg     Config
	limiter *limiter
	idx     *search.Index
}

// store maps one parsed document into a schema.Act and writes it. The list
// envelope normally carries the full text; if it does not and articles are
// requested, the expression document is fetched separately. Returns 1 on a successful
// write, 0 when the document is skipped.
//
// Per-act source quirks are non-fatal: the Finlex collection lists some
// statutes whose full-expression document is missing (HTTP 404) or
// unparseable, and these must not abort an otherwise-healthy run, so they are
// logged and skipped. Context cancellation/timeout and store/index write
// failures stay fatal (returned as an error).
func (c *client) store(ctx context.Context, st *store.Store, d *akn.Document) (int, error) {
	doc := d
	if c.cfg.WithArticles && !d.HasBody() {
		full, err := c.fetchFull(ctx, d)
		if err != nil {
			if ctx.Err() != nil {
				return 0, err // cancellation/timeout is fatal
			}
			log.Printf("fi import: skipping act: fetch full expression: %v", err)
			return 0, nil
		}
		doc = full
	}
	act, err := doc.ToAct(c.cfg.Now, c.cfg.WithArticles)
	if err != nil {
		// A missing version date is a contract violation: drop the record
		// rather than guess (see docs/ontology.md invariant 1).
		log.Printf("fi import: skipping act: map to act: %v", err)
		return 0, nil
	}
	if err := st.AddAct(act); err != nil {
		return 0, err
	}
	if c.idx != nil {
		if err := c.idx.ReplaceAct(act); err != nil {
			return 0, fmt.Errorf("index act %s: %w", act.Number, err)
		}
	}
	return 1, nil
}

// fetchFull retrieves the full document for d, which includes the body sections
// absent from the list envelope. It asks for the exact version the list named:
// the versionless "fin@" address returns 404 for many older statutes.
func (c *client) fetchFull(ctx context.Context, d *akn.Document) (*akn.Document, error) {
	path := d.Cursor()
	if path == "" {
		return nil, fmt.Errorf("listed document has no expression URI")
	}
	b, err := c.fetch(ctx, c.cfg.BaseURL+path)
	if err != nil {
		return nil, err
	}
	return akn.Parse(b)
}

// fetch GETs url with the configured User-Agent, throttled and retried on
// transient errors (429 / 5xx). The Finlex API serves AKN as XML.
func (c *client) fetch(ctx context.Context, url string) ([]byte, error) {
	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		c.limiter.wait(ctx)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", c.cfg.UA)
		req.Header.Set("Accept", "application/xml")
		resp, err := c.cfg.Client.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("fetch %s: %w", url, err)
			if !sleepBackoff(ctx, attempt) {
				return nil, lastErr
			}
			continue
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil { // connection dropped mid-body: transient, never a short success
			lastErr = fmt.Errorf("fetch: read body: %w", err)
			if !sleepBackoff(ctx, attempt) {
				return nil, lastErr
			}
			continue
		}
		switch {
		case resp.StatusCode == http.StatusOK:
			return body, nil
		case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
			lastErr = fmt.Errorf("fetch %s: status %d", url, resp.StatusCode)
			if !sleepBackoff(ctx, attempt) {
				return nil, lastErr
			}
		default:
			return nil, fmt.Errorf("fetch %s: status %d", url, resp.StatusCode)
		}
	}
	return nil, lastErr
}

// sleepBackoff waits an exponential interval before the next retry. It returns
// false if the context is cancelled.
func sleepBackoff(ctx context.Context, attempt int) bool {
	d := time.Duration(1<<attempt) * time.Second
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// limiter enforces a minimum interval between requests.
type limiter struct {
	interval time.Duration
	next     time.Time
}

func newLimiter(ratePerSec float64) *limiter {
	if ratePerSec <= 0 {
		return &limiter{}
	}
	return &limiter{interval: time.Duration(float64(time.Second) / ratePerSec)}
}

func (l *limiter) wait(ctx context.Context) {
	if l.interval == 0 {
		return
	}
	now := time.Now()
	if l.next.After(now) {
		t := time.NewTimer(l.next.Sub(now))
		defer t.Stop()
		select {
		case <-ctx.Done():
		case <-t.C:
		}
	}
	l.next = time.Now().Add(l.interval)
}
