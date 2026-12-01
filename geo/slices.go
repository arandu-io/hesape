package geo

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// MaxSitemapURLs is the most URLs the sitemap protocol allows in one file.
const MaxSitemapURLs = 50000

// maxSitemapBytes is the protocol's limit on one uncompressed sitemap file.
const maxSitemapBytes = 50 << 20

const (
	defaultSitemapCacheBytes = 32 << 20
	defaultSitemapMaxAge     = time.Hour
	// pagesSource is the name of the built-in source that slices the Catalog.
	pagesSource = "pages"
)

// Entry is one URL of a sitemap slice. Path is the canonical path on the
// configured origin; LastMod is when the page's content really changed, and
// the zero time leaves the element out.
type Entry struct {
	Path    string
	LastMod time.Time
}

// Slices describes how a source is cut. Version is opaque: it must change
// whenever the content of any slice changes, and stay the same otherwise,
// because the ETag and the cache of every slice are derived from it. LastMod is
// optional; when present, LastMod[i] is the date of slice i+1 in the index.
type Slices struct {
	Count   int
	Version string
	LastMod []time.Time
}

// SitemapSource is a large set of public URLs that the application pages
// itself, so the module never holds the whole set. The module serves
// /sitemap.xml as an index and /sitemaps/<name>-<n>.xml for each slice.
//
// Slices is called on every request that needs the index or the ETag of a
// slice, so it must be cheap: the application caches what it counts. Slice is
// called only when the slice is not in the module's cache and the client's
// copy is not current. It emits at most MaxSitemapURLs entries, in a stable
// order, and stops at the first error emit returns. Implementations keep their
// own Policy and Grant checks and emit only canonical pages that answer 200.
type SitemapSource interface {
	// Name is a lower-case word of letters, digits and underscores; it names
	// the slice files. "pages" is the module's own.
	Name() string
	Slices(ctx context.Context) (Slices, error)
	// Slice emits the entries of slice n, counted from 1.
	Slice(ctx context.Context, n int, emit func(Entry) error) error
}

var (
	// ErrSliceTooLarge means a source emitted more than the protocol allows.
	ErrSliceTooLarge = errors.New("geo: sitemap slice over the protocol limit")
)

func validSourceName(name string) bool {
	if name == "" || name == pagesSource {
		return false
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_') {
			return false
		}
	}
	return true
}

// catalogSource slices the Catalog's documents. It is what keeps the pages
// that explain a product in the index beside the large sources.
type catalogSource struct{ m *Module }

func (catalogSource) Name() string { return pagesSource }

func (c catalogSource) Slices(ctx context.Context) (Slices, error) {
	docs, err := c.m.documents(ctx)
	if err != nil {
		return Slices{}, err
	}
	n := (len(docs) + MaxSitemapURLs - 1) / MaxSitemapURLs
	h := sha256.New()
	out := Slices{Count: n}
	for i, d := range docs {
		fmt.Fprintf(h, "%s|%d\n", d.Path, d.UpdatedAt.Unix())
		if k := i / MaxSitemapURLs; k >= len(out.LastMod) {
			out.LastMod = append(out.LastMod, time.Time{})
		}
		if d.UpdatedAt.After(out.LastMod[i/MaxSitemapURLs]) {
			out.LastMod[i/MaxSitemapURLs] = d.UpdatedAt
		}
	}
	out.Version = hex.EncodeToString(h.Sum(nil))[:16]
	return out, nil
}

func (c catalogSource) Slice(ctx context.Context, n int, emit func(Entry) error) error {
	docs, err := c.m.documents(ctx)
	if err != nil {
		return err
	}
	lo := (n - 1) * MaxSitemapURLs
	if lo < 0 || lo >= len(docs) {
		return nil
	}
	hi := lo + MaxSitemapURLs
	if hi > len(docs) {
		hi = len(docs)
	}
	for _, d := range docs[lo:hi] {
		if err := emit(Entry{Path: d.Path, LastMod: d.UpdatedAt}); err != nil {
			return err
		}
	}
	return nil
}

func (m *Module) sources() []SitemapSource {
	if len(m.config.SitemapSources) == 0 {
		return nil
	}
	return append([]SitemapSource{catalogSource{m}}, m.config.SitemapSources...)
}

type sitemapIndexEntry struct {
	Loc     string `xml:"loc"`
	LastMod string `xml:"lastmod,omitempty"`
}

// sitemapIndex answers /sitemap.xml when sources are configured: an index of
// every slice of every source, never a list of pages.
func (m *Module) sitemapIndex(w http.ResponseWriter, r *http.Request) {
	var entries []sitemapIndexEntry
	if m.config.Indexing {
		for _, src := range m.sources() {
			set, err := src.Slices(r.Context())
			if err != nil {
				m.failure(w, err)
				return
			}
			for i := 1; i <= set.Count; i++ {
				e := sitemapIndexEntry{Loc: fmt.Sprintf("%s/sitemaps/%s-%d.xml", m.config.Origin, src.Name(), i)}
				if i <= len(set.LastMod) && !set.LastMod[i-1].IsZero() {
					e.LastMod = formatLastMod(set.LastMod[i-1])
				}
				entries = append(entries, e)
			}
		}
	}
	if len(entries) > MaxSitemapURLs {
		m.failure(w, ErrCapacity)
		return
	}
	var out bytes.Buffer
	out.WriteString(xml_header)
	if m.config.SitemapStylesheet != "" {
		out.WriteString(`<?xml-stylesheet type="text/css" href="` + xmlEscape(m.config.SitemapStylesheet) + `"?>` + "\n")
	}
	out.WriteString(`<sitemapindex xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">` + "\n")
	for _, e := range entries {
		out.WriteString("\t<sitemap><loc>" + xmlEscape(e.Loc) + "</loc>")
		if e.LastMod != "" {
			out.WriteString("<lastmod>" + e.LastMod + "</lastmod>")
		}
		out.WriteString("</sitemap>\n")
	}
	out.WriteString("</sitemapindex>\n")
	m.write(w, "application/xml; charset=utf-8", out.String())
}

const xml_header = `<?xml version="1.0" encoding="UTF-8"?>` + "\n"

func formatLastMod(t time.Time) string {
	t = t.UTC()
	if t.Hour() == 0 && t.Minute() == 0 && t.Second() == 0 {
		return t.Format("2006-01-02")
	}
	return t.Format("2006-01-02T15:04:05Z")
}

// splitSliceName reads "<name>-<n>.xml".
func splitSliceName(file string) (name string, n int, ok bool) {
	base, found := strings.CutSuffix(file, ".xml")
	if !found {
		return "", 0, false
	}
	i := strings.LastIndexByte(base, '-')
	if i <= 0 {
		return "", 0, false
	}
	n, err := strconv.Atoi(base[i+1:])
	if err != nil || n < 1 || strconv.Itoa(n) != base[i+1:] {
		return "", 0, false
	}
	return base[:i], n, true
}

func (m *Module) sitemapSlice(w http.ResponseWriter, r *http.Request) {
	notFound := func() {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Robots-Tag", "noindex")
		http.Error(w, http.StatusText(http.StatusNotFound), http.StatusNotFound)
	}
	name, n, ok := splitSliceName(r.PathValue("file"))
	if !ok || !m.config.Indexing {
		notFound()
		return
	}
	var src SitemapSource
	for _, s := range m.sources() {
		if s.Name() == name {
			src = s
		}
	}
	if src == nil {
		notFound()
		return
	}
	set, err := src.Slices(r.Context())
	if err != nil {
		m.failure(w, err)
		return
	}
	if n > set.Count {
		notFound()
		return
	}
	sum := sha256.Sum256([]byte(name + "|" + strconv.Itoa(n) + "|" + set.Version))
	etag := `"` + hex.EncodeToString(sum[:16]) + `"`
	h := w.Header()
	h.Set("ETag", etag)
	h.Set("Cache-Control", "public, max-age="+strconv.Itoa(int(m.config.SitemapMaxAge/time.Second)))
	h.Set("Vary", "Accept-Encoding")
	h.Set("X-Robots-Tag", "noindex")
	h.Set("Content-Language", m.config.Language)
	h.Set("Content-Type", "application/xml; charset=utf-8")
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	wantGzip := m.config.SitemapGzip && acceptsGzip(r.Header.Get("Accept-Encoding"))

	if m.slices == nil {
		// No cache and no compression: stream straight from the source.
		w.WriteHeader(http.StatusOK)
		bw := bufio.NewWriterSize(w, 64<<10)
		if err := m.renderSlice(r.Context(), src, n, bw); err != nil {
			// The status line is out: all that is left is to cut the answer short,
			// so a crawler never takes a truncated file for a whole one.
			panic(http.ErrAbortHandler)
		}
		_ = bw.Flush()
		return
	}
	body, err := m.slices.get(r.Context(), etag, func() ([]byte, error) {
		// One generation serves every request waiting for the slice, so it does
		// not end with the first client that gives up.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Minute)
		defer cancel()
		var buf bytes.Buffer
		var dst io.Writer = &buf
		var zw *gzip.Writer
		if m.config.SitemapGzip {
			zw = gzip.NewWriter(&buf)
			dst = zw
		}
		bw := bufio.NewWriterSize(dst, 64<<10)
		if err := m.renderSlice(ctx, src, n, bw); err != nil {
			return nil, err
		}
		if err := bw.Flush(); err != nil {
			return nil, err
		}
		if zw != nil {
			if err := zw.Close(); err != nil {
				return nil, err
			}
		}
		return buf.Bytes(), nil
	})
	if err != nil {
		m.failure(w, err)
		return
	}
	switch {
	case m.config.SitemapGzip && wantGzip:
		h.Set("Content-Encoding", "gzip")
		h.Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	case m.config.SitemapGzip:
		zr, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			m.failure(w, err)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.Copy(w, zr)
	default:
		h.Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}
}

// countingWriter counts what is written, to enforce the protocol's size limit.
type countingWriter struct {
	w io.Writer
	n int
}

func (c *countingWriter) Write(p []byte) (int, error) {
	c.n += len(p)
	if c.n > maxSitemapBytes {
		return 0, ErrSliceTooLarge
	}
	return c.w.Write(p)
}

// renderSlice streams one slice as XML: an entry at a time, from the source to
// w, so the slice is never held whole.
func (m *Module) renderSlice(ctx context.Context, src SitemapSource, n int, w io.Writer) error {
	cw := &countingWriter{w: w}
	if _, err := io.WriteString(cw, xml_header); err != nil {
		return err
	}
	if m.config.SitemapStylesheet != "" {
		if _, err := io.WriteString(cw, `<?xml-stylesheet type="text/css" href="`+xmlEscape(m.config.SitemapStylesheet)+`"?>`+"\n"); err != nil {
			return err
		}
	}
	if _, err := io.WriteString(cw, `<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`+"\n"); err != nil {
		return err
	}
	count := 0
	err := src.Slice(ctx, n, func(e Entry) error {
		if !safePath(e.Path) {
			return fmt.Errorf("%w: sitemap path %q", ErrInvalidConfig, e.Path)
		}
		if count++; count > MaxSitemapURLs {
			return ErrSliceTooLarge
		}
		line := "\t<url><loc>" + xmlEscape(m.config.Origin+e.Path) + "</loc>"
		if !e.LastMod.IsZero() {
			line += "<lastmod>" + formatLastMod(e.LastMod) + "</lastmod>"
		}
		_, err := io.WriteString(cw, line+"</url>\n")
		return err
	})
	if err != nil {
		return err
	}
	_, err = io.WriteString(cw, "</urlset>\n")
	return err
}

func etagMatches(header, etag string) bool {
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "*" || strings.TrimPrefix(part, "W/") == etag {
			return true
		}
	}
	return false
}

func acceptsGzip(header string) bool {
	for _, part := range strings.Split(header, ",") {
		name, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if strings.EqualFold(strings.TrimSpace(name), "gzip") {
			if q, ok := strings.CutPrefix(strings.ReplaceAll(strings.TrimSpace(params), " ", ""), "q="); ok {
				if v, err := strconv.ParseFloat(q, 64); err == nil && v == 0 {
					return false
				}
			}
			return true
		}
	}
	return false
}

// sliceCache keeps the generated bytes of recent slices, bounded by their
// total size, and lets concurrent requests for one slice share one generation.
type sliceCache struct {
	mu       sync.Mutex
	max      int
	size     int
	order    *list.List
	items    map[string]*list.Element
	inflight map[string]*sliceCall
}

type sliceItem struct {
	key  string
	body []byte
}

type sliceCall struct {
	done chan struct{}
	body []byte
	err  error
}

func newSliceCache(max int) *sliceCache {
	return &sliceCache{max: max, order: list.New(), items: map[string]*list.Element{}, inflight: map[string]*sliceCall{}}
}

func (c *sliceCache) get(ctx context.Context, key string, build func() ([]byte, error)) ([]byte, error) {
	c.mu.Lock()
	if el, ok := c.items[key]; ok {
		c.order.MoveToFront(el)
		body := el.Value.(*sliceItem).body
		c.mu.Unlock()
		return body, nil
	}
	if call, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		select {
		case <-call.done:
			return call.body, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &sliceCall{done: make(chan struct{})}
	c.inflight[key] = call
	c.mu.Unlock()

	call.body, call.err = build()

	c.mu.Lock()
	delete(c.inflight, key)
	if call.err == nil && len(call.body) <= c.max {
		c.items[key] = c.order.PushFront(&sliceItem{key: key, body: call.body})
		c.size += len(call.body)
		for c.size > c.max {
			last := c.order.Back()
			item := last.Value.(*sliceItem)
			c.order.Remove(last)
			delete(c.items, item.key)
			c.size -= len(item.body)
		}
	}
	c.mu.Unlock()
	close(call.done)
	return call.body, call.err
}
