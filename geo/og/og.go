package og

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"strings"
	"unicode/utf8"

	"golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/gofont/gobold"
	"golang.org/x/image/font/gofont/goregular"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

const (
	// Width and Height are the size every share image has: the 1.91:1 that
	// Facebook, LinkedIn, X and the messengers crop to.
	Width  = 1200
	Height = 630

	margin    = 72
	maxBadges = 3
	// version is part of every key: a change to the template changes it, so no
	// cache serves an image drawn by the old one.
	version = "og1"
)

// ErrFont means a font file could not be parsed.
var ErrFont = errors.New("og: invalid font")

// Card is what one image says. Every field is plain text. Empty fields leave
// their place out.
type Card struct {
	// Eyebrow is a short line above the title, such as a document number.
	Eyebrow string
	// Title is the large text; it wraps to three lines and ends in an ellipsis
	// past that.
	Title string
	// Subtitle is the line under the title, two lines at most.
	Subtitle string
	// Badges are short labels drawn as pills at the foot; only the first three.
	Badges []string
	// Brand is the name written in the top corner, beside the logo.
	Brand string
}

func (c Card) normalized() Card {
	clean := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	out := Card{Eyebrow: clean(c.Eyebrow), Title: clean(c.Title), Subtitle: clean(c.Subtitle), Brand: clean(c.Brand)}
	for _, b := range c.Badges {
		if b = clean(b); b != "" && len(out.Badges) < maxBadges {
			out.Badges = append(out.Badges, b)
		}
	}
	return out
}

// Key identifies the pixels this card draws with a given Renderer: the same
// card always draws the same image, so it is a cache key and an ETag. It
// covers the template version and the card, not the theme: one process uses
// one Renderer.
func (c Card) Key() string {
	n := c.normalized()
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s\x00%s\x00%s", version, n.Eyebrow, n.Title, n.Subtitle, n.Brand, strings.Join(n.Badges, "\x01"))
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// Theme is the palette. The zero value is a light page with a green accent.
// Colors are the template's own; contrast between Ink and Background and
// between BadgeInk and Badge is the caller's to keep above 4.5:1.
type Theme struct {
	Background color.NRGBA
	Ink        color.NRGBA
	Muted      color.NRGBA
	Accent     color.NRGBA
	Badge      color.NRGBA
	BadgeInk   color.NRGBA
	// Logo is drawn in the top corner at 56 px high, left of the brand. Optional.
	Logo image.Image
}

func (t Theme) withDefaults() Theme {
	zero := color.NRGBA{}
	if t.Background == zero {
		t.Background = color.NRGBA{0xF6, 0xF8, 0xF4, 0xFF}
	}
	if t.Ink == zero {
		t.Ink = color.NRGBA{0x10, 0x16, 0x10, 0xFF}
	}
	if t.Muted == zero {
		t.Muted = color.NRGBA{0x4A, 0x55, 0x4A, 0xFF}
	}
	if t.Accent == zero {
		t.Accent = color.NRGBA{0x2F, 0x8F, 0x3F, 0xFF}
	}
	if t.Badge == zero {
		t.Badge = color.NRGBA{0xE3, 0xEA, 0xDF, 0xFF}
	}
	if t.BadgeInk == zero {
		t.BadgeInk = t.Ink
	}
	return t
}

// Fonts are the two faces the template uses, as TTF or OTF files. Empty fields
// use the Go fonts.
type Fonts struct{ Regular, Bold []byte }

// Renderer draws cards. It is safe for concurrent use.
type Renderer struct {
	regular, bold *opentype.Font
	theme         Theme
}

// New parses the fonts and returns a renderer.
func New(fonts Fonts, theme Theme) (*Renderer, error) {
	if len(fonts.Regular) == 0 {
		fonts.Regular = goregular.TTF
	}
	if len(fonts.Bold) == 0 {
		fonts.Bold = gobold.TTF
	}
	regular, err := opentype.Parse(fonts.Regular)
	if err != nil {
		return nil, fmt.Errorf("%w: regular: %v", ErrFont, err)
	}
	bold, err := opentype.Parse(fonts.Bold)
	if err != nil {
		return nil, fmt.Errorf("%w: bold: %v", ErrFont, err)
	}
	return &Renderer{regular: regular, bold: bold, theme: theme.withDefaults()}, nil
}

// PNG draws the card.
func (r *Renderer) PNG(card Card) ([]byte, error) {
	card = card.normalized()
	t := r.theme
	img := image.NewRGBA(image.Rect(0, 0, Width, Height))
	draw.Draw(img, img.Bounds(), image.NewUniform(t.Background), image.Point{}, draw.Src)
	// The accent rule down the left edge: the one decoration.
	draw.Draw(img, image.Rect(0, 0, 16, Height), image.NewUniform(t.Accent), image.Point{}, draw.Src)

	faces := map[string]font.Face{}
	defer func() {
		for _, f := range faces {
			_ = f.Close()
		}
	}()
	face := func(f *opentype.Font, size float64) (font.Face, error) {
		key := fmt.Sprintf("%p/%v", f, size)
		if got, ok := faces[key]; ok {
			return got, nil
		}
		got, err := opentype.NewFace(f, &opentype.FaceOptions{Size: size, DPI: 72, Hinting: font.HintingFull})
		if err != nil {
			return nil, err
		}
		faces[key] = got
		return got, nil
	}

	// The head: logo and brand.
	x := margin
	if t.Logo != nil {
		b := t.Logo.Bounds()
		h := 56
		w := b.Dx() * h / max(b.Dy(), 1)
		draw.CatmullRom.Scale(img, image.Rect(x, 56, x+w, 56+h), t.Logo, b, draw.Over, nil)
		x += w + 18
	}
	if card.Brand != "" {
		f, err := face(r.bold, 34)
		if err != nil {
			return nil, err
		}
		drawText(img, f, card.Brand, x, 56+40, t.Ink)
	}

	maxWidth := Width - 2*margin
	// What the foot and the subtitle take decides how much room the title has.
	bottom := Height - margin
	if len(card.Badges) > 0 {
		bottom -= 56 + 28
	}
	var sub []string
	subFace, err := face(r.regular, 34)
	if err != nil {
		return nil, err
	}
	subLine := subFace.Metrics().Height.Ceil() + 4
	if card.Subtitle != "" {
		sub, _ = wrap(subFace, card.Subtitle, maxWidth, 2)
		bottom -= len(sub)*subLine + 14
	}

	y := 150
	if card.Eyebrow != "" {
		f, err := face(r.regular, 32)
		if err != nil {
			return nil, err
		}
		drawText(img, f, fit(f, card.Eyebrow, maxWidth), margin, y, t.Accent)
		y += 30
	}

	// The title takes the largest size at which it fits whole in the room left,
	// and at the smallest it is cut with an ellipsis.
	var titleFace font.Face
	var lines []string
	for i, size := range []float64{68, 58, 50, 44} {
		f, err := face(r.bold, size)
		if err != nil {
			return nil, err
		}
		titleFace = f
		lh := f.Metrics().Height.Ceil() + 6
		room := max((bottom-y)/lh, 1)
		var whole bool
		lines, whole = wrap(f, card.Title, maxWidth, min(3, room))
		if whole || i == 3 {
			break
		}
	}
	lineHeight := titleFace.Metrics().Height.Ceil() + 6
	y += titleFace.Metrics().Ascent.Ceil()
	for _, line := range lines {
		drawText(img, titleFace, line, margin, y, t.Ink)
		y += lineHeight
	}
	y += 6 - titleFace.Metrics().Ascent.Ceil() + titleFace.Metrics().Descent.Ceil()

	for _, line := range sub {
		drawText(img, subFace, line, margin, y+subFace.Metrics().Ascent.Ceil(), t.Muted)
		y += subLine
	}

	// The foot: the badges, on one row at the bottom.
	if len(card.Badges) > 0 {
		f, err := face(r.bold, 28)
		if err != nil {
			return nil, err
		}
		bx, by, bh := margin, Height-margin-56, 56
		for _, label := range card.Badges {
			label = fit(f, label, maxWidth/2)
			w := font.MeasureString(f, label).Ceil() + 44
			if bx+w > Width-margin {
				break
			}
			fillRound(img, image.Rect(bx, by, bx+w, by+bh), bh/2, t.Badge)
			drawText(img, f, label, bx+22, by+bh/2+f.Metrics().Ascent.Ceil()/2-2, t.BadgeInk)
			bx += w + 16
		}
	}

	var out bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestCompression}
	if err := enc.Encode(&out, img); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func drawText(dst draw.Image, f font.Face, s string, x, baseline int, c color.NRGBA) {
	d := font.Drawer{Dst: dst, Src: image.NewUniform(c), Face: f, Dot: fixed.P(x, baseline)}
	d.DrawString(s)
}

// wrap breaks s into at most maxLines lines no wider than width. The second
// result is false when the text had to be cut with an ellipsis.
func wrap(f font.Face, s string, width, maxLines int) ([]string, bool) {
	var lines []string
	line := ""
	words := strings.Fields(s)
	for i := 0; i < len(words); i++ {
		w := words[i]
		next := w
		if line != "" {
			next = line + " " + w
		}
		if font.MeasureString(f, next).Ceil() <= width {
			line = next
			continue
		}
		if line == "" {
			// One word wider than the line: break it by letters.
			head, rest := splitToWidth(f, w, width)
			lines = append(lines, head)
			if rest != "" {
				words[i] = rest
				i--
			}
		} else {
			lines = append(lines, line)
			line = ""
			i--
		}
		if len(lines) == maxLines {
			// Past the last line: whatever is left is cut.
			last := lines[maxLines-1]
			return append(lines[:maxLines-1], fit(f, last+"…", width)), false
		}
	}
	if line != "" {
		lines = append(lines, line)
	}
	if len(lines) > maxLines {
		return append(lines[:maxLines-1], fit(f, lines[maxLines-1]+"…", width)), false
	}
	return lines, true
}

func splitToWidth(f font.Face, w string, width int) (string, string) {
	runes := []rune(w)
	for i := len(runes); i > 1; i-- {
		if font.MeasureString(f, string(runes[:i])).Ceil() <= width {
			return string(runes[:i]), string(runes[i:])
		}
	}
	return string(runes[:1]), string(runes[1:])
}

// fit shortens s with an ellipsis until it is no wider than width.
func fit(f font.Face, s string, width int) string {
	if font.MeasureString(f, s).Ceil() <= width {
		return s
	}
	runes := []rune(strings.TrimSuffix(s, "…"))
	for len(runes) > 1 {
		runes = runes[:len(runes)-1]
		cand := strings.TrimRight(string(runes), " ") + "…"
		if font.MeasureString(f, cand).Ceil() <= width {
			return cand
		}
	}
	if utf8.RuneCountInString(s) > 0 {
		return "…"
	}
	return s
}

// fillRound fills r with the corners rounded to radius.
func fillRound(dst *image.RGBA, r image.Rectangle, radius int, c color.NRGBA) {
	src := image.NewUniform(c)
	draw.Draw(dst, image.Rect(r.Min.X+radius, r.Min.Y, r.Max.X-radius, r.Max.Y), src, image.Point{}, draw.Src)
	for _, cx := range []int{r.Min.X + radius, r.Max.X - radius} {
		cy := r.Min.Y + radius
		for dy := -radius; dy < radius; dy++ {
			for dx := -radius; dx < radius; dx++ {
				px := cx + dx
				if (cx == r.Min.X+radius && px >= cx) || (cx == r.Max.X-radius && px < cx) {
					continue
				}
				if dx*dx+dy*dy <= radius*radius {
					dst.Set(px, cy+dy, c)
				}
			}
		}
	}
}
