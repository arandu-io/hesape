package geo

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const testKey = "0123456789abcdef0123456789abcdef"

func TestIndexNowKeyFileIsServed(t *testing.T) {
	_, r := bootModule(t, Config{Enabled: true, Indexing: true, Origin: "https://example.test", Surfaces: SearchSurfaces, IndexNowKey: testKey}, nil)
	rec := request(t, r, "/"+testKey+".txt")
	if rec.Code != 200 || rec.Body.String() != testKey {
		t.Fatalf("key file = %d %q", rec.Code, rec.Body.String())
	}
	_, r = bootModule(t, Config{Enabled: true, Indexing: false, Origin: "https://example.test", Surfaces: SearchSurfaces, IndexNowKey: testKey}, nil)
	if got := request(t, r, "/"+testKey+".txt").Code; got != http.StatusNotFound {
		t.Fatalf("key served with indexing off: %d", got)
	}
}

func TestIndexNowKeyIsValidated(t *testing.T) {
	for _, key := range []string{"short", strings.Repeat("a", 129), "has space in it!", "../../etc/passwd"} {
		m := NewModule(Config{Enabled: true, Indexing: true, Origin: "https://example.test", IndexNowKey: key}, nil)
		if err := m.Boot(context.Background()); err == nil {
			t.Errorf("key %q accepted", key)
		}
	}
}

type endpoint struct {
	mu       sync.Mutex
	statuses []int
	headers  []string
	bodies   []map[string]any
	server   *httptest.Server
}

func newEndpoint(statuses ...int) *endpoint {
	e := &endpoint{statuses: statuses}
	e.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		defer e.mu.Unlock()
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		e.bodies = append(e.bodies, body)
		i := len(e.bodies) - 1
		status := http.StatusOK
		if i < len(e.statuses) {
			status = e.statuses[i]
		}
		if i < len(e.headers) && e.headers[i] != "" {
			w.Header().Set("Retry-After", e.headers[i])
		}
		w.WriteHeader(status)
	}))
	return e
}

func indexNowClient(t *testing.T, e *endpoint, o IndexNowOptions, waits *[]time.Duration) *IndexNow {
	t.Helper()
	o.Endpoint = e.server.URL
	o.Sleep = func(_ context.Context, d time.Duration) error { *waits = append(*waits, d); return nil }
	c, err := NewIndexNow(Config{Enabled: true, Indexing: true, Origin: "https://example.test", IndexNowKey: testKey}, o)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestIndexNowSubmitsInBatches(t *testing.T) {
	e := newEndpoint()
	defer e.server.Close()
	var waits []time.Duration
	c := indexNowClient(t, e, IndexNowOptions{BatchSize: 2}, &waits)
	res, err := c.Submit(context.Background(), []string{"/a", "/b", "/b", "/c", "/d", "/e"})
	if err != nil || res.Sent != 5 || res.Batches != 3 || res.Remaining != 0 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	first := e.bodies[0]
	if first["host"] != "example.test" || first["key"] != testKey || first["keyLocation"] != "https://example.test/"+testKey+".txt" {
		t.Fatalf("body %v", first)
	}
	if urls := first["urlList"].([]any); len(urls) != 2 || urls[0] != "https://example.test/a" {
		t.Fatalf("urlList %v", urls)
	}
}

func TestIndexNowCapLeavesTheRestForTomorrow(t *testing.T) {
	e := newEndpoint()
	defer e.server.Close()
	var waits []time.Duration
	c := indexNowClient(t, e, IndexNowOptions{MaxURLs: 3}, &waits)
	res, err := c.Submit(context.Background(), []string{"/a", "/b", "/c", "/d", "/e"})
	if err != nil || res.Sent != 3 || res.Remaining != 2 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

func TestIndexNowRespectsRetryAfterOnTooManyRequests(t *testing.T) {
	e := newEndpoint(429, 200)
	e.headers = []string{"7"}
	defer e.server.Close()
	var waits []time.Duration
	c := indexNowClient(t, e, IndexNowOptions{}, &waits)
	res, err := c.Submit(context.Background(), []string{"/a"})
	if err != nil || res.Sent != 1 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if len(waits) != 1 || waits[0] != 7*time.Second {
		t.Fatalf("waited %v, want the 7 s the endpoint asked", waits)
	}
}

func TestIndexNowStopsOnALongRetryAfter(t *testing.T) {
	e := newEndpoint(429, 200)
	e.headers = []string{"3600"}
	defer e.server.Close()
	var waits []time.Duration
	c := indexNowClient(t, e, IndexNowOptions{BatchSize: 1}, &waits)
	res, err := c.Submit(context.Background(), []string{"/a", "/b"})
	var rl *RateLimitError
	if !errors.Is(err, ErrIndexNowRateLimited) || !errors.As(err, &rl) || rl.RetryAfter != time.Hour {
		t.Fatalf("err=%v", err)
	}
	if res.Sent != 0 || res.Remaining != 2 || len(e.bodies) != 1 || len(waits) != 0 {
		t.Fatalf("res=%+v requests=%d waits=%v: a 429 with a long wait must stop, not retry", res, len(e.bodies), waits)
	}
}

func TestIndexNowGivesUpAfterRepeated429AndKeepsProgress(t *testing.T) {
	e := newEndpoint(200, 429, 429, 429)
	defer e.server.Close()
	var waits []time.Duration
	c := indexNowClient(t, e, IndexNowOptions{BatchSize: 1}, &waits)
	res, err := c.Submit(context.Background(), []string{"/a", "/b", "/c"})
	if !errors.Is(err, ErrIndexNowRateLimited) || res.Sent != 1 || res.Remaining != 2 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if len(waits) != 2 || waits[1] <= waits[0] {
		t.Fatalf("backoff should grow: %v", waits)
	}
}

func TestIndexNowRetriesServerErrorsThenRejectsBadRequests(t *testing.T) {
	e := newEndpoint(503, 200)
	defer e.server.Close()
	var waits []time.Duration
	c := indexNowClient(t, e, IndexNowOptions{}, &waits)
	if res, err := c.Submit(context.Background(), []string{"/a"}); err != nil || res.Sent != 1 || len(waits) != 1 {
		t.Fatalf("res=%+v err=%v waits=%v", res, err, waits)
	}
	e2 := newEndpoint(422)
	defer e2.server.Close()
	c = indexNowClient(t, e2, IndexNowOptions{}, &waits)
	if _, err := c.Submit(context.Background(), []string{"/a"}); !errors.Is(err, ErrIndexNowRejected) || len(e2.bodies) != 1 {
		t.Fatalf("422 must not be retried: %v %d", err, len(e2.bodies))
	}
}

func TestIndexNowIsDisabledWithoutKeyOrIndexingAndRefusesUnsafePaths(t *testing.T) {
	if _, err := NewIndexNow(Config{Enabled: true, Indexing: true, Origin: "https://example.test"}, IndexNowOptions{}); !errors.Is(err, ErrIndexNowDisabled) {
		t.Fatalf("no key: %v", err)
	}
	if _, err := NewIndexNow(Config{Enabled: true, Indexing: false, IndexNowKey: testKey}, IndexNowOptions{}); !errors.Is(err, ErrIndexNowDisabled) {
		t.Fatalf("indexing off: %v", err)
	}
	if _, err := NewIndexNow(Config{Enabled: true, Indexing: true, Origin: "https://example.test", IndexNowKey: testKey}, IndexNowOptions{Endpoint: "http://evil.test/x"}); err == nil {
		t.Fatal("plain http endpoint accepted")
	}
	e := newEndpoint()
	defer e.server.Close()
	var waits []time.Duration
	c := indexNowClient(t, e, IndexNowOptions{}, &waits)
	if _, err := c.Submit(context.Background(), []string{"/ok", "//evil.test/x"}); err == nil || len(e.bodies) != 0 {
		t.Fatalf("unsafe path sent: %v", err)
	}
}
