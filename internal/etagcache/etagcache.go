// Package etagcache provides the conditional-request handling used by the polling data sources.
//
// The SDK needs to send back the ETag of the last good response and treat a 304 Not Modified as
// "no changes". It also skips the request while the last response is still fresh, as the
// httpcache library this replaced did. LaunchDarkly's polling endpoints send
// "Cache-Control: max-age=0", so in practice every poll asks the server. Callers never need the
// stored body for either case, so this package does not keep it.
package etagcache

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

type entry struct {
	key    string
	etag   string
	header http.Header
}

// Transport is an http.RoundTripper that remembers the ETag and headers of the last 200 response
// whose body was read to the end, and sends the ETag as If-None-Match on the next request for the
// same URL.
//
// It keeps one entry. Each poller has its own Transport and polls one URL at a time: an FDv2
// poller only moves to a new basis URL after a 200, and does not request the old one again.
//
// While the stored response is fresh by its Cache-Control max-age, or by its Expires and Date
// headers, a request for its URL is not sent, and the Transport answers with a 304 built from the
// stored headers. A 304 from the server updates the stored entry with its headers, including a
// new ETag.
//
// It works per hop, so after a redirect the entry is stored under the URL of the final request.
// When a 304 arrives for the stored URL, the response headers are the stored ones overlaid with
// those of the 304, because a 304 may leave out headers that callers read, such as the
// environment ID.
//
// Callers learn what happened to a request through a Result attached to its context with
// WithResult.
type Transport struct {
	base  http.RoundTripper
	now   func() time.Time
	mu    sync.Mutex
	entry *entry
}

// Result records what the Transport did with a request. After a redirect it describes the last
// hop.
type Result struct {
	key         string
	notModified bool
}

type resultKey struct{}

// WithResult returns a context carrying a new Result, for a request sent through a Transport.
func WithResult(ctx context.Context) (context.Context, *Result) {
	r := &Result{}
	return context.WithValue(ctx, resultKey{}, r), r
}

// NotModified reports whether the response was a 304 Not Modified for the stored URL, meaning the
// data from the last good response is still current. A 304 for any other URL is not counted,
// since there is no earlier data for it to refer to.
func (r *Result) NotModified() bool {
	return r.notModified
}

// NewTransport returns a Transport that sends requests through base, or through
// http.DefaultTransport if base is nil.
func NewTransport(base http.RoundTripper) *Transport {
	if base == nil {
		base = http.DefaultTransport
	}
	return &Transport{base: base, now: time.Now}
}

// RoundTrip implements http.RoundTripper.
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	key := req.URL.String()
	result, _ := req.Context().Value(resultKey{}).(*Result)
	if result != nil {
		*result = Result{key: key}
	}

	stored := t.get(key)
	if stored != nil && stored.fresh(t.now(), req.Header) {
		if result != nil {
			result.notModified = true
		}
		return &http.Response{
			Status:     "304 Not Modified",
			StatusCode: http.StatusNotModified,
			Proto:      "HTTP/1.1",
			ProtoMajor: 1,
			ProtoMinor: 1,
			Header:     stored.header.Clone(),
			Body:       http.NoBody,
			Request:    req,
		}, nil
	}

	// The Transport owns If-None-Match, so that a 304 can only be an answer to the stored ETag.
	if req.Header.Get("If-None-Match") != "" || (stored != nil && stored.etag != "") {
		req = req.Clone(req.Context())
		req.Header.Del("If-None-Match")
		if stored != nil && stored.etag != "" {
			req.Header.Set("If-None-Match", stored.etag)
		}
	}

	res, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}

	switch res.StatusCode {
	case http.StatusOK:
		// Store the entry only once the body has been read to the end. If the read fails, the
		// caller never got the data, so its ETag must not be sent.
		e := &entry{key: key, etag: res.Header.Get("ETag"), header: res.Header.Clone()}
		res.Body = &storeAtEOF{ReadCloser: res.Body, store: func() { t.set(e) }}
	case http.StatusNotModified:
		if stored != nil {
			// Update the entry with the 304's headers, as RFC 9111 section 4.3.4 describes, so that a
			// new ETag or Date is used from now on.
			header := stored.header.Clone()
			if header == nil {
				header = http.Header{}
			}
			for _, name := range endToEndHeaders(res.Header) {
				header[name] = res.Header[name]
			}
			t.set(&entry{key: key, etag: header.Get("ETag"), header: header})
			res.Header = header.Clone()
			if result != nil {
				result.notModified = true
			}
		}
	default:
		// Forget the entry, so that the next request asks for the full payload.
		t.forget(key)
	}
	return res, nil
}

// Forget drops the entry stored by the request that r describes, so that the next request for
// its URL is unconditional. Call it when a response could not be used, so that a later 304 is not
// taken to mean that its data was applied.
func (t *Transport) Forget(r *Result) {
	t.forget(r.key)
}

func (t *Transport) get(key string) *entry {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.entry != nil && t.entry.key == key {
		return t.entry
	}
	return nil
}

func (t *Transport) set(e *entry) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.entry = e
}

func (t *Transport) forget(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.entry != nil && t.entry.key == key {
		t.entry = nil
	}
}

// storeAtEOF calls store the first time a read of the body reaches the end, unless an earlier
// read failed. A body may return an error and then EOF on a later read, such as the callers' drain
// before closing; the caller never got the data in that case.
type storeAtEOF struct {
	io.ReadCloser
	store func()
	done  bool
}

func (b *storeAtEOF) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && !b.done {
		b.done = true
		if errors.Is(err, io.EOF) {
			b.store()
		}
	}
	return n, err
}

// fresh reports whether the stored response can be used without asking the server, by the same
// rules as the httpcache library this replaced: a no-cache directive in the request or response
// means no, a response max-age overrides Expires, and the age is measured from the Date header.
// One rule differs: httpcache let a request max-age replace the response's lifetime, so a longer
// one made a stale response fresh. Here it only limits the age, as RFC 9111 §5.2.1.1 says.
func (e *entry) fresh(now time.Time, reqHeader http.Header) bool {
	reqCC := parseCacheControl(reqHeader)
	resCC := parseCacheControl(e.header)
	if _, ok := reqCC["no-cache"]; ok {
		return false
	}
	if _, ok := resCC["no-cache"]; ok {
		return false
	}
	date, err := http.ParseTime(e.header.Get("Date"))
	if err != nil {
		return false
	}
	var lifetime time.Duration
	if maxAge, ok := resCC["max-age"]; ok {
		lifetime = seconds(maxAge)
	} else if expires, err := http.ParseTime(e.header.Get("Expires")); err == nil {
		lifetime = expires.Sub(date)
	}
	age := now.Sub(date)
	if maxAge, ok := reqCC["max-age"]; ok && seconds(maxAge) <= age {
		return false
	}
	return lifetime > age
}

func seconds(s string) time.Duration {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return time.Duration(n) * time.Second
}

func parseCacheControl(h http.Header) map[string]string {
	cc := map[string]string{}
	for _, part := range strings.Split(h.Get("Cache-Control"), ",") {
		name, value, _ := strings.Cut(strings.TrimSpace(part), "=")
		if name != "" {
			cc[strings.ToLower(name)] = strings.Trim(value, `"`)
		}
	}
	return cc
}

// endToEndHeaders returns the names of the headers in h that are not hop-by-hop, so that only
// those are copied from a 304 into the stored entry.
func endToEndHeaders(h http.Header) []string {
	hopByHop := map[string]bool{
		"Connection": true, "Keep-Alive": true, "Proxy-Authenticate": true, "Proxy-Authorization": true,
		"Te": true, "Trailer": true, "Trailers": true, "Transfer-Encoding": true, "Upgrade": true,
	}
	for _, name := range strings.Split(h.Get("Connection"), ",") {
		if name = strings.TrimSpace(name); name != "" {
			hopByHop[http.CanonicalHeaderKey(name)] = true
		}
	}
	var names []string
	for name := range h {
		if !hopByHop[name] {
			names = append(names, name)
		}
	}
	return names
}
