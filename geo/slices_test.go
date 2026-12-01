package geo

import (
	"compress/gzip"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/arandu-io/hesape/routing"
)

type fakeSource struct {
	name    string
	total   int
	per     int
	version string
	calls   atomic.Int32
	failAt  int
}

func (f *fakeSource) Name() string { return f.name }

func (f *fakeSource) Slices(context.Context) (Slices, error) {
	n := (f.total + f.per - 1) / f.per
	last := make([]time.Time, n)
	for i := range last {
		last[i] = time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	}
	return Slices{Count: n, Version: f.version, LastMod: last}, nil
}

func (f *fakeSource) Slice(_ context.Context, n int, emit func(Entry) error) error {
	f.calls.Add(1)
	lo := (n - 1) * f.per
	for i := lo; i < lo+f.per && i < f.total; i++ {
		if f.failAt > 0 && i == f.failAt {
			return errors.New("database went away")
		}
		if err := emit(Entry{Path: "/empresa/" + strings.Repeat("0", 5) + string(rune('A'+i%26)), LastMod: time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)}); err != nil {
			return err
		}
	}
	return nil
}

func sliceConfig(src SitemapSource) Config {
	return Config{Enabled: true, Indexing: true, Origin: "https://example.test", Surfaces: SearchSurfaces, SitemapSources: []SitemapSource{src}}
}

func get(t *testing.T, r http.Handler, path string, header map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "http://attacker.invalid"+path, nil)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func TestSitemapIsAnIndexOfSlicesWhenSourcesAreConfigured(t *testing.T) {
	src := &fakeSource{name: "empresas", total: 25, per: 10, version: "v1"}
	_, r := bootModule(t, sliceConfig(src), []Document{{Path: "/", Title: "Home", UpdatedAt: time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)}})
	rec := request(t, r, "/sitemap.xml")
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, "<sitemapindex") || strings.Contains(body, "<urlset") {
		t.Fatalf("index = %d %s", rec.Code, body)
	}
	for _, want := range []string{"https://example.test/sitemaps/pages-1.xml", "https://example.test/sitemaps/empresas-1.xml", "https://example.test/sitemaps/empresas-3.xml", "<lastmod>2026-11-15</lastmod>"} {
		if !strings.Contains(body, want) {
			t.Errorf("index lacks %q: %s", want, body)
		}
	}
	if strings.Contains(body, "empresas-4.xml") {
		t.Error("index lists a slice that does not exist")
	}
	var parsed struct {
		Sitemaps []struct {
			Loc string `xml:"loc"`
		} `xml:"sitemap"`
	}
	if err := xml.Unmarshal([]byte(body), &parsed); err != nil || len(parsed.Sitemaps) != 4 {
		t.Fatalf("index is not valid XML with 4 sitemaps: %v %d", err, len(parsed.Sitemaps))
	}
}

func TestSitemapWithoutSourcesStaysAFlatList(t *testing.T) {
	_, r := bootModule(t, Config{Enabled: true, Indexing: true, Origin: "https://example.test", Surfaces: SearchSurfaces}, []Document{{Path: "/a", Title: "A"}})
	if body := request(t, r, "/sitemap.xml").Body.String(); !strings.Contains(body, "<urlset") {
		t.Fatalf("legacy sitemap changed: %s", body)
	}
	if got := request(t, r, "/sitemaps/pages-1.xml").Code; got != http.StatusNotFound {
		t.Fatalf("slice route exists without sources: %d", got)
	}
}

func TestSliceIsStreamedWithETagAndCache(t *testing.T) {
	src := &fakeSource{name: "empresas", total: 25, per: 10, version: "v1"}
	_, r := bootModule(t, sliceConfig(src), nil)
	rec := get(t, r, "/sitemaps/empresas-3.xml", nil)
	if rec.Code != 200 || strings.Count(rec.Body.String(), "<url>") != 5 {
		t.Fatalf("slice 3 = %d %s", rec.Code, rec.Body.String())
	}
	etag := rec.Header().Get("ETag")
	if etag == "" || !strings.Contains(rec.Header().Get("Cache-Control"), "max-age=3600") {
		t.Fatalf("headers: %v", rec.Header())
	}
	if rec.Header().Get("Content-Type") != "application/xml; charset=utf-8" {
		t.Fatalf("type %q", rec.Header().Get("Content-Type"))
	}
	var parsed struct {
		URLs []struct {
			Loc     string `xml:"loc"`
			LastMod string `xml:"lastmod"`
		} `xml:"url"`
	}
	if err := xml.Unmarshal(rec.Body.Bytes(), &parsed); err != nil || parsed.URLs[0].LastMod != "2026-11-15" {
		t.Fatalf("not valid: %v %+v", err, parsed)
	}
	// The same slice again: served from the cache, no second read of the source.
	_ = get(t, r, "/sitemaps/empresas-3.xml", nil)
	if src.calls.Load() != 1 {
		t.Fatalf("source read %d times, want 1", src.calls.Load())
	}
	// A current copy is answered 304 without reading anything.
	again := get(t, r, "/sitemaps/empresas-3.xml", map[string]string{"If-None-Match": etag})
	if again.Code != http.StatusNotModified || again.Body.Len() != 0 {
		t.Fatalf("conditional = %d", again.Code)
	}
	// A new version is a new ETag and a new read.
	src.version = "v2"
	if got := get(t, r, "/sitemaps/empresas-3.xml", nil); got.Header().Get("ETag") == etag || src.calls.Load() != 2 {
		t.Fatalf("version change was not seen: %q calls=%d", got.Header().Get("ETag"), src.calls.Load())
	}
}

func TestSliceGzipIsNegotiated(t *testing.T) {
	src := &fakeSource{name: "empresas", total: 12, per: 10, version: "v1"}
	cfg := sliceConfig(src)
	cfg.SitemapGzip = true
	_, r := bootModule(t, cfg, nil)
	rec := get(t, r, "/sitemaps/empresas-1.xml", map[string]string{"Accept-Encoding": "gzip"})
	if rec.Header().Get("Content-Encoding") != "gzip" || rec.Header().Get("Vary") != "Accept-Encoding" {
		t.Fatalf("headers %v", rec.Header())
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	plain, _ := io.ReadAll(zr)
	if strings.Count(string(plain), "<url>") != 10 {
		t.Fatalf("gunzipped: %s", plain)
	}
	// A client that does not accept gzip gets the same bytes, plain.
	rec = get(t, r, "/sitemaps/empresas-1.xml", nil)
	if rec.Header().Get("Content-Encoding") != "" || strings.Count(rec.Body.String(), "<url>") != 10 {
		t.Fatalf("plain answer wrong: %v", rec.Header())
	}
	if src.calls.Load() != 1 {
		t.Fatalf("source read %d times for two encodings", src.calls.Load())
	}
}

func TestSliceNotFound(t *testing.T) {
	src := &fakeSource{name: "empresas", total: 12, per: 10, version: "v1"}
	_, r := bootModule(t, sliceConfig(src), nil)
	for _, path := range []string{"/sitemaps/empresas-9.xml", "/sitemaps/empresas-0.xml", "/sitemaps/empresas-01.xml", "/sitemaps/outra-1.xml", "/sitemaps/empresas.xml", "/sitemaps/empresas-1.txt", "/sitemaps/-1.xml"} {
		if got := get(t, r, path, nil).Code; got != http.StatusNotFound {
			t.Errorf("%s = %d, want 404", path, got)
		}
	}
}

func TestSliceFailureIsNotCachedAndNeverPartial(t *testing.T) {
	src := &fakeSource{name: "empresas", total: 10, per: 10, version: "v1", failAt: 5}
	_, r := bootModule(t, sliceConfig(src), nil)
	if got := get(t, r, "/sitemaps/empresas-1.xml", nil); got.Code != http.StatusInternalServerError || strings.Contains(got.Body.String(), "<urlset") {
		t.Fatalf("failure = %d %q", got.Code, got.Body.String())
	}
	src.failAt = 0
	if got := get(t, r, "/sitemaps/empresas-1.xml", nil); got.Code != 200 {
		t.Fatalf("after recovery = %d", got.Code)
	}
}

func TestSliceOverTheProtocolLimitIsRefused(t *testing.T) {
	src := &fakeSource{name: "empresas", total: MaxSitemapURLs + 1, per: MaxSitemapURLs + 1, version: "v1"}
	_, r := bootModule(t, sliceConfig(src), nil)
	if got := get(t, r, "/sitemaps/empresas-1.xml", nil).Code; got == http.StatusOK {
		t.Fatal("a slice of 50001 URLs was served")
	}
}

func TestSliceNeedsIndexingAndSurface(t *testing.T) {
	src := &fakeSource{name: "empresas", total: 5, per: 10, version: "v1"}
	cfg := sliceConfig(src)
	cfg.Indexing = false
	_, r := bootModule(t, cfg, nil)
	if got := get(t, r, "/sitemaps/empresas-1.xml", nil).Code; got != http.StatusNotFound {
		t.Fatalf("slice with indexing off = %d", got)
	}
	if body := request(t, r, "/sitemap.xml").Body.String(); strings.Contains(body, "<sitemap>") {
		t.Fatalf("index lists slices with indexing off: %s", body)
	}
}

func TestInvalidSourcesFailBoot(t *testing.T) {
	for name, src := range map[string]SitemapSource{
		"reserved": &fakeSource{name: "pages"}, "upper": &fakeSource{name: "Empresas"}, "hyphen": &fakeSource{name: "a-b"}, "empty": &fakeSource{},
	} {
		m := NewModule(sliceConfig(src), nil)
		if err := m.Boot(context.Background()); err == nil {
			t.Errorf("%s: boot accepted the source", name)
		}
	}
	m := NewModule(Config{Enabled: true, Indexing: true, Origin: "https://example.test", Surfaces: SearchSurfaces,
		SitemapSources: []SitemapSource{&fakeSource{name: "a"}, &fakeSource{name: "a"}}}, nil)
	if err := m.Boot(context.Background()); err == nil {
		t.Error("duplicate source names accepted")
	}
}

func TestNoCacheStreamsFromTheSource(t *testing.T) {
	src := &fakeSource{name: "empresas", total: 10, per: 10, version: "v1"}
	cfg := sliceConfig(src)
	cfg.SitemapCacheBytes = -1
	_, r := bootModule(t, cfg, nil)
	for i := 0; i < 2; i++ {
		if got := get(t, r, "/sitemaps/empresas-1.xml", nil); got.Code != 200 || strings.Count(got.Body.String(), "<url>") != 10 {
			t.Fatalf("stream = %d", got.Code)
		}
	}
	if src.calls.Load() != 2 {
		t.Fatalf("with no cache the source is read each time, got %d", src.calls.Load())
	}
}

var _ = routing.NewRouter
