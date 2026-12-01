// Package geo provides deterministic Search and Generative Engine Optimization
// surfaces for an Arandu application.
//
// The package owns representation, never publication policy. Applications pass
// only documents they have already decided may be public. A private record has
// no alternate path through this package to become visible.
//
// A large site hands the module a SitemapSource that pages its URLs: /sitemap.xml
// becomes an index and /sitemaps/<name>-<n>.xml serves each slice of at most
// 50,000 URLs, streamed, with an ETag and a cache per slice and optional gzip.
// IndexNowKey serves the IndexNow key at /<key>.txt, and NewIndexNow submits new
// and changed URLs in batches, backing off on 429. The share image of a page is
// drawn by the nested module github.com/arandu-io/hesape/geo/og.
package geo
