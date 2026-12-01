// Share images drawn on the server are opt-in: the root module has one direct
// dependency, and a font rasterizer is not it. An application that does not
// draw its own Open Graph images does not carry golang.org/x/image.
module github.com/arandu-io/hesape/geo/og

go 1.26.10

require golang.org/x/image v0.48.0

require (
	golang.org/x/sys v0.50.0 // indirect
	golang.org/x/text v0.44.0 // indirect
)
