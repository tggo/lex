package importer

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// A connection dropped mid-body must be retried, never returned as a (short)
// success: truncated legislation would otherwise be stored silently.
func TestFetch_truncatedBodyIsRetried(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.Header().Set("Content-Length", "100") // promises more than it sends
		}
		_, _ = w.Write([]byte("full"))
	}))
	defer srv.Close()

	cfg := Config{Endpoint: srv.URL, UA: "x", Client: srv.Client()}
	b, err := (&client{cfg: cfg, limiter: newLimiter(0)}).fetchHTML(context.Background(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "full" || atomic.LoadInt32(&calls) != 2 {
		t.Errorf("got %q after %d calls, want \"full\" after 2", b, calls)
	}
}

func TestQuery_truncatedBodyIsRetried(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.Header().Set("Content-Length", "100")
		}
		_, _ = w.Write([]byte("full"))
	}))
	defer srv.Close()

	c := &client{cfg: Config{Endpoint: srv.URL, UA: "x", Client: srv.Client()}, limiter: newLimiter(0)}
	b, err := c.query(context.Background(), "ASK {}")
	if err != nil || string(b) != "full" || atomic.LoadInt32(&calls) != 2 {
		t.Errorf("got %q, %v after %d calls; want \"full\" after 2", b, err, calls)
	}
}
