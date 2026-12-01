package og

import (
	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
)

func newTestFace(r *Renderer) (font.Face, error) {
	return opentype.NewFace(r.bold, &opentype.FaceOptions{Size: 40, DPI: 72, Hinting: font.HintingFull})
}
