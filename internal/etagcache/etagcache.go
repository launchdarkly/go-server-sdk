// Package etagcache provides the conditional-request handling used by the polling data sources.
//
// The polling endpoints send "Cache-Control: max-age=0", so a response can never be reused
// without asking the server. All the SDK needs is to send back the ETag of the last good response
// and treat a 304 Not Modified as "no changes". This package does that without storing response
// bodies.
package etagcache

import (
	"maps"
	"net/http"
	"sync"
)

type entry struct {
	etag   string
	header http.Header
}

// Transport is an http.RoundTripper that remembers the ETag and headers of each 200 response, by
// request URL, and sends the ETag as If-None-Match on the next request for that URL.
//
// It works per hop, so after a redirect the entry is stored under the URL of the final request.
// When a 304 arrives for a URL it has an entry for, the response headers are the stored ones
// overlaid with those of the 304, because a 304 may leave out headers that callers read, such as
// the environment ID.
type Transport struct {
	base    http.RoundTripper
	mu      sync.Mutex
	entries map[string]entry
}

// NewTransport returns a Transport that sends requests through base, or through
// http.DefaultTransport if base is nil.
func NewTransport(base http.RoundTripper) *Transport {
	if base == nil {
		base = http.DefaultTransport
	}
	return &Transport{base: base, entries: make(map[string]entry)}
}

// RoundTrip implements http.RoundTripper.
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	key := req.URL.String()
	stored, known := t.get(key)
	if known && stored.etag != "" && req.Header.Get("If-None-Match") == "" {
		req = req.Clone(req.Context())
		req.Header.Set("If-None-Match", stored.etag)
	}

	res, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}

	switch res.StatusCode {
	case http.StatusOK:
		t.set(key, entry{etag: res.Header.Get("ETag"), header: res.Header.Clone()})
	case http.StatusNotModified:
		if known {
			header := stored.header.Clone()
			maps.Copy(header, res.Header)
			res.Header = header
		}
	default:
		// Forget the entry, so that the next request asks for the full payload.
		t.Delete(key)
	}
	return res, nil
}

// NotModified reports whether res is a 304 Not Modified for a URL that has a stored entry, meaning
// the data from the last good response is still current. A 304 for a URL with no entry is not
// counted, since there is no earlier data for it to refer to.
func (t *Transport) NotModified(res *http.Response) bool {
	if res.StatusCode != http.StatusNotModified || res.Request == nil {
		return false
	}
	_, known := t.get(res.Request.URL.String())
	return known
}

// Delete forgets the entry for url, so that the next request for it is unconditional. Call it
// when a response could not be used, so that a later 304 is not taken to mean that its data was
// applied.
func (t *Transport) Delete(url string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.entries, url)
}

func (t *Transport) get(key string) (entry, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.entries[key]
	return e, ok
}

func (t *Transport) set(key string, e entry) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.entries[key] = e
}
