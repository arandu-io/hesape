package og

import (
	"container/list"
	"context"
	"net/http"
	"strconv"
	"sync"
)

// Cache keeps the PNGs drawn recently, bounded by their total size, and lets
// concurrent requests for one card share one drawing.
type Cache struct {
	mu       sync.Mutex
	max      int
	size     int
	order    *list.List
	items    map[string]*list.Element
	inflight map[string]*call
}

type entry struct {
	key  string
	body []byte
}

type call struct {
	done chan struct{}
	body []byte
	err  error
}

// NewCache returns a cache of at most maxBytes. A card whose image is larger
// than that is drawn each time and not kept.
func NewCache(maxBytes int) *Cache {
	return &Cache{max: maxBytes, order: list.New(), items: map[string]*list.Element{}, inflight: map[string]*call{}}
}

// PNG returns the image of the card, drawing it once however many ask.
func (c *Cache) PNG(ctx context.Context, r *Renderer, card Card) ([]byte, error) {
	key := card.Key()
	c.mu.Lock()
	if el, ok := c.items[key]; ok {
		c.order.MoveToFront(el)
		body := el.Value.(*entry).body
		c.mu.Unlock()
		return body, nil
	}
	if in, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		select {
		case <-in.done:
			return in.body, in.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	in := &call{done: make(chan struct{})}
	c.inflight[key] = in
	c.mu.Unlock()

	in.body, in.err = r.PNG(card)

	c.mu.Lock()
	delete(c.inflight, key)
	if in.err == nil && len(in.body) <= c.max {
		c.items[key] = c.order.PushFront(&entry{key: key, body: in.body})
		c.size += len(in.body)
		for c.size > c.max {
			last := c.order.Back()
			e := last.Value.(*entry)
			c.order.Remove(last)
			delete(c.items, e.key)
			c.size -= len(e.body)
		}
	}
	c.mu.Unlock()
	close(in.done)
	return in.body, in.err
}

// Lookup finds the card for a request: the facts the page shows to everybody.
// ok is false for an address that names nothing (404).
type Lookup func(r *http.Request) (card Card, ok bool, err error)

// HandlerOptions tunes Handler. The zero value is a good default.
type HandlerOptions struct {
	// MaxConcurrent bounds the images drawn at once; a request past it is
	// answered 503 with Retry-After rather than queued. Zero is 4.
	MaxConcurrent int
	// CacheControl is the header of an image. Empty is a day for browsers, a
	// month for shared caches (a CDN), and a day of serving stale meanwhile.
	CacheControl string
}

// Handler serves the share image of whatever lookup finds: ETag from the
// card, 304 before anything is drawn, the image from cache or drawn once.
func Handler(r *Renderer, cache *Cache, lookup Lookup, opts HandlerOptions) http.Handler {
	if opts.MaxConcurrent <= 0 {
		opts.MaxConcurrent = 4
	}
	if opts.CacheControl == "" {
		opts.CacheControl = "public, max-age=86400, s-maxage=2592000, stale-while-revalidate=86400"
	}
	slots := make(chan struct{}, opts.MaxConcurrent)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		card, ok, err := lookup(req)
		switch {
		case err != nil:
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		case !ok:
			w.Header().Set("Cache-Control", "no-store")
			http.NotFound(w, req)
			return
		}
		etag := `"` + card.Key() + `"`
		h := w.Header()
		h.Set("ETag", etag)
		h.Set("Cache-Control", opts.CacheControl)
		if req.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			h.Set("Cache-Control", "no-store")
			h.Set("Retry-After", "2")
			http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
			return
		}
		body, err := cache.PNG(req.Context(), r, card)
		if err != nil {
			h.Set("Cache-Control", "no-store")
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		h.Set("Content-Type", "image/png")
		h.Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	})
}
