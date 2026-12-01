package geo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// IndexNow tells the search engines that share the protocol (Bing, Yandex,
// Naver, Seznam and others) which URLs are new or changed, instead of waiting
// for them to be crawled. The module serves the ownership key at /<key>.txt;
// IndexNow submits the URLs.

const (
	// DefaultIndexNowEndpoint is the shared endpoint: a URL submitted here
	// reaches every participating engine.
	DefaultIndexNowEndpoint = "https://api.indexnow.org/indexnow"
	// MaxIndexNowBatch is the most URLs the protocol takes in one request.
	MaxIndexNowBatch = 10000
)

var (
	// ErrIndexNowDisabled means indexing is off or no key is configured: nothing
	// was sent.
	ErrIndexNowDisabled = errors.New("geo: indexnow is not configured")
	// ErrIndexNowRejected means the endpoint refused the submission for a reason
	// a retry does not fix (400, 403 key not found, 422 URLs outside the host).
	ErrIndexNowRejected = errors.New("geo: indexnow rejected the submission")
	// ErrIndexNowRateLimited means the endpoint answered 429, or kept answering
	// a server error: the caller stops and tries again later. The error carries
	// the wait the endpoint asked for, when it said.
	ErrIndexNowRateLimited = errors.New("geo: indexnow asked to slow down")
)

// RateLimitError wraps ErrIndexNowRateLimited with the wait asked for.
type RateLimitError struct {
	// RetryAfter is the Retry-After of the endpoint, zero when it sent none.
	RetryAfter time.Duration
	Status     int
}

func (e *RateLimitError) Error() string {
	return "geo: indexnow answered " + strconv.Itoa(e.Status) + ", retry after " + e.RetryAfter.String()
}

// Is makes errors.Is(err, ErrIndexNowRateLimited) hold.
func (e *RateLimitError) Is(target error) bool { return target == ErrIndexNowRateLimited }

func validIndexNowKey(key string) bool {
	if len(key) < 8 || len(key) > 128 {
		return false
	}
	for _, r := range key {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}

func (m *Module) indexNowKey(w http.ResponseWriter, r *http.Request) {
	m.write(w, "text/plain; charset=utf-8", m.config.IndexNowKey)
}

// IndexNowOptions tunes the client. The zero value is a good default.
type IndexNowOptions struct {
	// Endpoint is where a submission goes. Empty is DefaultIndexNowEndpoint. It
	// must be https.
	Endpoint string
	// BatchSize is the URLs per request, at most MaxIndexNowBatch (the default).
	BatchSize int
	// MaxURLs caps one Submit call; the rest is returned unsent in the result,
	// so a daily budget is the caller's one number. Zero is no cap.
	MaxURLs int
	// MaxAttempts is the tries of one batch on a server error or a short 429
	// (default 3).
	MaxAttempts int
	// BaseDelay is the wait after the first failure, doubled each time with a
	// little jitter (default 2 s); MaxDelay caps it and is also the longest
	// Retry-After the client waits for: a longer one stops the call at once
	// (default 2 minutes).
	BaseDelay time.Duration
	MaxDelay  time.Duration
	// Client sends the requests. Nil is a client with a 30 s timeout.
	Client *http.Client
	// Sleep waits between attempts; nil waits on the clock. A test replaces it.
	Sleep func(ctx context.Context, d time.Duration) error
}

// IndexNow is the client of the protocol for one deployment.
type IndexNow struct {
	origin, host, key string
	opts              IndexNowOptions
}

// IndexNowResult says how far a Submit call got. Batches go in order, so
// Sent is a prefix of the URLs given and Remaining is the rest, ready to be
// sent again on the next run.
type IndexNowResult struct {
	Sent      int
	Batches   int
	Remaining int
}

// NewIndexNow returns the client for the configured origin and key.
func NewIndexNow(cfg Config, opts IndexNowOptions) (*IndexNow, error) {
	cfg, err := cfg.normalized()
	if err != nil {
		return nil, err
	}
	if !cfg.Enabled || !cfg.Indexing || cfg.IndexNowKey == "" {
		return nil, ErrIndexNowDisabled
	}
	u, err := url.Parse(cfg.Origin)
	if err != nil || u.Host == "" {
		return nil, ErrInvalidConfig
	}
	if opts.Endpoint == "" {
		opts.Endpoint = DefaultIndexNowEndpoint
	}
	if e, err := url.Parse(opts.Endpoint); err != nil || e.Scheme != "https" && !isLoopback(e) {
		return nil, ErrInvalidConfig
	}
	if opts.BatchSize <= 0 || opts.BatchSize > MaxIndexNowBatch {
		opts.BatchSize = MaxIndexNowBatch
	}
	if opts.MaxAttempts <= 0 {
		opts.MaxAttempts = 3
	}
	if opts.BaseDelay <= 0 {
		opts.BaseDelay = 2 * time.Second
	}
	if opts.MaxDelay <= 0 {
		opts.MaxDelay = 2 * time.Minute
	}
	if opts.Client == nil {
		// The client is outside the outbound guard: it reaches the one endpoint
		// the application configured (the shared IndexNow address by default),
		// never an address taken from a request, a page or stored data, and the
		// body it sends holds only public URLs and the public ownership key.
		opts.Client = &http.Client{Timeout: 30 * time.Second}
	}
	if opts.Sleep == nil {
		opts.Sleep = sleep
	}
	return &IndexNow{origin: cfg.Origin, host: u.Host, key: cfg.IndexNowKey, opts: opts}, nil
}

func isLoopback(u *url.URL) bool {
	h := u.Hostname()
	return u.Scheme == "http" && (h == "127.0.0.1" || h == "localhost" || h == "::1")
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Submit sends the pages at paths (canonical paths on the origin) in batches.
// Duplicates are dropped; a path that is not a safe path fails the call before
// anything is sent. On a rate limit or an endpoint that keeps failing it stops
// and returns the progress with the error, so the caller resumes later.
func (n *IndexNow) Submit(ctx context.Context, paths []string) (IndexNowResult, error) {
	seen := make(map[string]struct{}, len(paths))
	urls := make([]string, 0, len(paths))
	for _, p := range paths {
		if !safePath(p) {
			return IndexNowResult{}, fmt.Errorf("%w: indexnow path %q", ErrInvalidConfig, p)
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		urls = append(urls, n.origin+p)
	}
	var res IndexNowResult
	capped := 0
	if n.opts.MaxURLs > 0 && len(urls) > n.opts.MaxURLs {
		capped = len(urls) - n.opts.MaxURLs
		urls = urls[:n.opts.MaxURLs]
	}
	for len(urls) > 0 {
		size := min(n.opts.BatchSize, len(urls))
		if err := n.sendBatch(ctx, urls[:size]); err != nil {
			res.Remaining = len(urls) + capped
			return res, err
		}
		res.Sent += size
		res.Batches++
		urls = urls[size:]
	}
	res.Remaining = capped
	return res, nil
}

func (n *IndexNow) sendBatch(ctx context.Context, urls []string) error {
	body, err := json.Marshal(map[string]any{
		"host": n.host, "key": n.key, "keyLocation": n.origin + "/" + n.key + ".txt", "urlList": urls,
	})
	if err != nil {
		return err
	}
	delay := n.opts.BaseDelay
	var last error
	for attempt := 1; attempt <= n.opts.MaxAttempts; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.opts.Endpoint, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		resp, err := n.opts.Client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			last = err
		} else {
			status := resp.StatusCode
			retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
			_ = resp.Body.Close()
			switch {
			case status == http.StatusOK || status == http.StatusAccepted:
				return nil
			case status == http.StatusTooManyRequests:
				// The endpoint said to slow down: wait what it asked if that is
				// short, never hammer it, and stop at once when it asks for long.
				wait := max(retryAfter, delay)
				if wait > n.opts.MaxDelay || attempt == n.opts.MaxAttempts {
					return &RateLimitError{RetryAfter: retryAfter, Status: status}
				}
				if err := n.opts.Sleep(ctx, wait); err != nil {
					return err
				}
				delay *= 2
				continue
			case status >= 500:
				last = &RateLimitError{RetryAfter: retryAfter, Status: status}
			default:
				return fmt.Errorf("%w: status %d", ErrIndexNowRejected, status)
			}
		}
		if attempt == n.opts.MaxAttempts {
			break
		}
		if err := n.opts.Sleep(ctx, jitter(min(delay, n.opts.MaxDelay))); err != nil {
			return err
		}
		delay *= 2
	}
	return last
}

func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if s, err := strconv.Atoi(v); err == nil && s >= 0 {
		return time.Duration(s) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// jitter spreads a wait by up to a fifth, so many workers do not return together.
func jitter(d time.Duration) time.Duration {
	return d + time.Duration(time.Now().UnixNano()%int64(d/5+1))
}
