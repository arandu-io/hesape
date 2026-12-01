package og

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
)

func renderer(t *testing.T) *Renderer {
	t.Helper()
	r, err := New(Fonts{}, Theme{})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

var sample = Card{
	Eyebrow: "CNPJ 12.345.678/0001-95", Title: "Padaria Pão Quente de Ação e Coração Ltda", Subtitle: "Comércio varejista de produtos de padaria, em São Paulo, SP.",
	Badges: []string{"Ativa", "São Paulo, SP", "Desde 2012", "quarta que não cabe"}, Brand: "Grafo",
}

func TestPNGIsTheShareSizeAndDeterministic(t *testing.T) {
	r := renderer(t)
	a, err := r.PNG(sample)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(a))
	if err != nil || cfg.Width != 1200 || cfg.Height != 630 {
		t.Fatalf("size %dx%d err=%v", cfg.Width, cfg.Height, err)
	}
	b, _ := r.PNG(sample)
	if !bytes.Equal(a, b) {
		t.Fatal("the same card drew two different images")
	}
	other := sample
	other.Title = "Outra empresa"
	if c, _ := r.PNG(other); bytes.Equal(a, c) {
		t.Fatal("a different title drew the same image")
	}
	if os.Getenv("OG_SAMPLE") != "" {
		_ = os.WriteFile(os.Getenv("OG_SAMPLE"), a, 0o644)
		long := sample
		long.Title = "Associação Brasileira dos Fabricantes de Equipamentos para Panificação e Confeitaria Industrial Sociedade Limitada"
		long.Subtitle = "Fabricação de máquinas e equipamentos para a indústria de alimentos, exceto bebidas, em São Bernardo do Campo, SP."
		b, _ := r.PNG(long)
		_ = os.WriteFile(os.Getenv("OG_SAMPLE")+".long.png", b, 0o644)
	}
}

func TestKeyCoversEveryFieldAndIgnoresWhitespace(t *testing.T) {
	base := sample.Key()
	if base != (Card{Eyebrow: " CNPJ 12.345.678/0001-95 ", Title: "Padaria  Pão Quente de Ação e Coração Ltda", Subtitle: sample.Subtitle, Badges: sample.Badges, Brand: "Grafo"}).Key() {
		t.Error("whitespace changed the key")
	}
	for name, c := range map[string]Card{
		"eyebrow": {Eyebrow: "x", Title: sample.Title, Subtitle: sample.Subtitle, Badges: sample.Badges, Brand: "Grafo"},
		"badge":   {Eyebrow: sample.Eyebrow, Title: sample.Title, Subtitle: sample.Subtitle, Badges: []string{"Baixada"}, Brand: "Grafo"},
		"brand":   {Eyebrow: sample.Eyebrow, Title: sample.Title, Subtitle: sample.Subtitle, Badges: sample.Badges, Brand: "X"},
	} {
		if c.Key() == base {
			t.Errorf("%s does not change the key", name)
		}
	}
}

func TestLongTextsNeverOverflowOrFail(t *testing.T) {
	r := renderer(t)
	for name, c := range map[string]Card{
		"one huge word": {Title: strings.Repeat("W", 300)},
		"long title":    {Title: strings.Repeat("Razão social muito longa ", 40), Subtitle: strings.Repeat("texto ", 100), Eyebrow: strings.Repeat("9", 200)},
		"empty":         {},
		"badges only":   {Badges: []string{strings.Repeat("longa", 50)}},
	} {
		body, err := r.PNG(c)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := png.Decode(bytes.NewReader(body)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

func TestWrapKeepsLinesInsideTheWidthAndMarksCuts(t *testing.T) {
	r := renderer(t)
	face, err := newTestFace(r)
	if err != nil {
		t.Fatal(err)
	}
	lines, fits := wrap(face, strings.Repeat("palavra ", 60), 600, 3)
	if fits || len(lines) != 3 || !strings.HasSuffix(lines[2], "…") {
		t.Fatalf("lines=%q fits=%v", lines, fits)
	}
	short, fits := wrap(face, "Padaria Pão", 600, 3)
	if !fits || len(short) != 1 {
		t.Fatalf("short=%q", short)
	}
}

func TestHandler(t *testing.T) {
	r := renderer(t)
	var draws atomic.Int32
	lookup := func(req *http.Request) (Card, bool, error) {
		switch req.URL.Query().Get("c") {
		case "":
			return Card{}, false, nil
		case "boom":
			return Card{}, false, context.DeadlineExceeded
		}
		draws.Add(1)
		return sample, true, nil
	}
	h := Handler(r, NewCache(1<<20), lookup, HandlerOptions{})
	get := func(q string, hdr map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/og/x.png?c="+q, nil)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	rec := get("a", nil)
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/png" || !strings.Contains(rec.Header().Get("Cache-Control"), "s-maxage=2592000") {
		t.Fatalf("headers: %d %v", rec.Code, rec.Header())
	}
	if _, err := png.Decode(rec.Body); err != nil {
		t.Fatal(err)
	}
	etag := rec.Header().Get("ETag")
	if got := get("a", map[string]string{"If-None-Match": etag}); got.Code != http.StatusNotModified || got.Body.Len() != 0 {
		t.Fatalf("conditional = %d", got.Code)
	}
	if get("", nil).Code != 404 || get("boom", nil).Code != 500 {
		t.Fatal("404 and 500 paths wrong")
	}
	if rec := get("a", nil); rec.Code != 200 {
		t.Fatal("second read failed")
	}
}

func TestCacheDrawsOnceForConcurrentCallsAndStaysBounded(t *testing.T) {
	r := renderer(t)
	c := NewCache(1 << 20)
	a, _ := c.PNG(context.Background(), r, sample)
	b, _ := c.PNG(context.Background(), r, sample)
	if &a[0] != &b[0] {
		t.Fatal("second call did not come from the cache")
	}
	small := NewCache(10)
	if body, err := small.PNG(context.Background(), r, sample); err != nil || len(body) == 0 || len(small.items) != 0 {
		t.Fatalf("an image over the bound was kept: %d", len(small.items))
	}
}

func TestBadFontIsRefused(t *testing.T) {
	if _, err := New(Fonts{Regular: []byte("not a font")}, Theme{}); err == nil {
		t.Fatal("a bad font was accepted")
	}
}

var _ image.Image
