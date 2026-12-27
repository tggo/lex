// Package importer fetches Irish legislation and loads it into a lex Badger
// triplestore. Network access lives here; parsing/mapping is in package eisb and
// is tested offline. Acts are enumerated from the Houses of the Oireachtas
// open-data API (api.oireachtas.ie/v1/legislation); each act's metadata, native
// ELI facts, and section text come from its electronic Irish Statute Book
// (irishstatutebook.ie) print page. Re-use is governed by the Oireachtas (Open
// Data) PSI Licence, incorporating CC BY 4.0. See ADR-0022.
package importer

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/tggo/lex/ie/scripts/eisb"
	"github.com/tggo/lex/internal/search"
	"github.com/tggo/lex/internal/store"
)

// Defaults for the live Irish sources.
const (
	// DefaultListBase is the Oireachtas open-data legislation endpoint.
	DefaultListBase = "https://api.oireachtas.ie/v1/legislation"
	// DefaultEISBBase is the electronic Irish Statute Book host.
	DefaultEISBBase = "http://www.irishstatutebook.ie"
	DefaultUA       = "lex/0.1 (+https://github.com/tggo/lex)"
	// DefaultRatePerSec throttles requests to be a polite client.
	DefaultRatePerSec = 0.2 // robots.txt of the statute book: Crawl-delay 5; it answers 403 when crawled faster
	pageLimit         = 500
	maxRetries        = 4
)

// Config controls an import run.
type Config struct {
	ListBase     string       // Oireachtas legislation API base
	EISBBase     string       // Irish Statute Book host (overrides eisb default host for tests)
	OutDir       string       // Badger store directory
	IndexPath    string       // FTS index file; if empty, no index is built
	Lang         string       // search language for stemming (e.g. "en")
	UA           string       // HTTP User-Agent
	Client       *http.Client // defaults to a client with a 2-minute timeout if nil
	Now          time.Time    // retrieval timestamp recorded on each act
	FromYear     int          // inclusive lower bound (required: at least one of From/To)
	ToYear       int          // inclusive upper bound
	WithArticles bool         // also fetch each act's print page and parse section text
	RatePerSec   float64      // request rate limit; <=0 disables throttling
}

// Run fetches the configured year range and writes acts to the store. It
// returns the number of acts written.
func Run(ctx context.Context, cfg Config) (int, error) {
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: 2 * time.Minute} // a stalled request must not hang the run
	}
	if cfg.Now.IsZero() {
		cfg.Now = time.Now().UTC()
	}
	if cfg.ListBase == "" {
		cfg.ListBase = DefaultListBase
	}
	if cfg.EISBBase == "" {
		cfg.EISBBase = DefaultEISBBase
	}
	from, to := cfg.FromYear, cfg.ToYear
	if from == 0 {
		from = to
	}
	if to == 0 {
		to = from
	}
	if from == 0 || to == 0 {
		return 0, fmt.Errorf("importer: a year range (-from/-to) is required")
	}

	c := &client{cfg: cfg, limiter: newLimiter(cfg.RatePerSec)}

	st, err := store.Open(cfg.OutDir)
	if err != nil {
		return 0, err
	}
	defer st.Close()

	if cfg.IndexPath != "" {
		idx, err := search.OpenLang(cfg.IndexPath, cfg.Lang)
		if err != nil {
			return 0, err
		}
		defer idx.Close()
		c.idx = idx
	}

	total := 0
	for y := from; y <= to; y++ {
		n, err := c.importYear(ctx, st, y)
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}

// client bundles the run config with a rate limiter.
type client struct {
	cfg     Config
	limiter *limiter
	idx     *search.Index // optional full-text index; nil if disabled
}

// importYear enumerates and imports every act of a year.
func (c *client) importYear(ctx context.Context, st *store.Store, year int) (int, error) {
	n := 0
	for skip := 0; ; {
		url := fmt.Sprintf("%s?act_year=%d&lang=en&limit=%d&skip=%d", c.cfg.ListBase, year, pageLimit, skip)
		b, err := c.fetch(ctx, url, "application/json")
		if err != nil {
			return n, err
		}
		list, err := eisb.ParseActList(b)
		if err != nil {
			return n, err
		}
		if len(list.Items) == 0 {
			break
		}
		for _, item := range list.Items {
			ok, err := c.importAct(ctx, st, item)
			if err != nil {
				// Store/index failures are fatal: they indicate a broken sink,
				// not a quirk of one source page.
				return n, fmt.Errorf("import %d/act/%s: %w", item.Year, item.Number, err)
			}
			if ok {
				n++
			}
		}
		skip += len(list.Items)
		if list.ResultCount > 0 && skip >= list.ResultCount {
			break
		}
	}
	return n, nil
}

// importAct fetches one act's eISB print page and stores it. It returns
// (true, nil) when the act was stored, (false, nil) when the act was skipped
// because its source page is missing or unparseable (a non-fatal source quirk),
// and (false, err) only for fatal store/index failures.
//
// Some acts the Oireachtas API lists are published by the eISB without the
// native-ELI RDFa print page lex parses (notably private acts, whose print
// pages are bare HTML). A 404 or an unparseable page must not abort an
// otherwise-healthy year range, so those are logged and skipped.
func (c *client) importAct(ctx context.Context, st *store.Store, item eisb.ListItem) (bool, error) {
	id := item.StatuteBookID
	if id == "" {
		log.Printf("ie import: skipping %d/act/%s: no statutebook id", item.Year, item.Number)
		return false, nil
	}
	url := c.cfg.EISBBase + eisb.PrintPath(id)

	b, err := c.fetch(ctx, url, "text/html")
	if err != nil {
		if ctx.Err() != nil {
			return false, err // cancellation/timeout is fatal
		}
		log.Printf("ie import: skipping %s: fetch: %v", id, err)
		return false, nil
	}
	var metaPage []byte
	if !eisb.HasMetadata(b) {
		if metaPage, err = c.fetch(ctx, c.cfg.EISBBase+eisb.HTMLPath(id), "text/html"); err != nil {
			if ctx.Err() != nil {
				return false, err
			}
			log.Printf("ie import: %s: no metadata page, amendments unknown: %v", id, err)
		}
	}
	act, err := eisb.ParseAct(b, metaPage, item, c.cfg.Now)
	if err != nil {
		log.Printf("ie import: skipping %s: parse: %v", id, err)
		return false, nil
	}
	if !c.cfg.WithArticles {
		act.Expression.Articles = nil
	}
	if err := st.AddAct(act); err != nil {
		return false, err
	}
	if c.idx != nil {
		if err := c.idx.ReplaceAct(act); err != nil {
			return false, fmt.Errorf("index act %s: %w", act.Number, err)
		}
	}
	return true, nil
}

// fetch GETs url with the configured User-Agent, throttled and retried on
// transient errors (429 / 5xx).
func (c *client) fetch(ctx context.Context, url, accept string) ([]byte, error) {
	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		c.limiter.wait(ctx)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", c.cfg.UA)
		req.Header.Set("Accept", accept)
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
		case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500,
			resp.StatusCode == http.StatusForbidden: // the statute book's way to throttle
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
	d := time.Duration(1<<attempt) * 200 * time.Millisecond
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
