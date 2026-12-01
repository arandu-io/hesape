// Package og draws Open Graph share images on the server: a 1200 by 630 PNG
// from a simple template (an eyebrow, a title, a subtitle, up to three badges
// and the brand), in pure Go with image/draw and golang.org/x/image/font/opentype.
//
// It is the image half of hesape/geo: geo.MetadataFor names the image address
// and its size, and this package answers that address. It lives in its own
// module so that an application that serves a static image does not carry the
// font rasterizer.
//
// The package draws only what the caller passes. It reads no request, no
// database and no file, so a Card must hold facts the page already shows to
// everybody; a private field never reaches it unless the caller put it there.
//
// Rendering is a pure function of the Card, the Theme and the fonts, so
// Card.Key is a complete cache key and a good ETag. Cache keeps recent images
// in memory; Handler serves them with long cache headers and a bound on how
// many draw at once.
//
// With no fonts given, the Go fonts are used (Bigelow & Holmes, BSD license,
// see THIRD_PARTY.md); they cover Latin-1, so Portuguese is drawn whole. An
// application passes its brand's TTF or OTF files in Fonts to draw its own.
package og
