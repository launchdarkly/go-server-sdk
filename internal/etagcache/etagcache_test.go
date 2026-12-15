package etagcache_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/launchdarkly/go-server-sdk/v7/internal/etagcache"
	"github.com/launchdarkly/go-server-sdk/v7/internal/sharedtest"
)

// The server sends weak, quoted ETags. They must go back unchanged, because the server compares
// them as strings, and streamer picks its Surrogate-Control header by whether one was sent.
const etag = `W/"abc123"`

// scriptedServer answers each request with the next handler in order, and records the
// If-None-Match header of each request.
type scriptedServer struct {
	handlers    []http.HandlerFunc
	ifNoneMatch []string
}

func (s *scriptedServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.ifNoneMatch = append(s.ifNoneMatch, r.Header.Get("If-None-Match"))
	s.handlers[len(s.ifNoneMatch)-1](w, r)
}

func ok(etag string, header map[string]string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		if etag != "" {
			w.Header().Set("ETag", etag)
		}
		for k, v := range header {
			w.Header().Set(k, v)
		}
		_, _ = w.Write([]byte("{}"))
	}
}

func status(code int, header map[string]string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		for k, v := range header {
			w.Header().Set(k, v)
		}
		w.WriteHeader(code)
	}
}

func newClient(base http.RoundTripper) (*http.Client, *etagcache.Transport) {
	transport := etagcache.NewTransport(base)
	return &http.Client{Transport: transport}, transport
}

// do sends req and reads the whole body, as the pollers do.
func do(t *testing.T, client *http.Client, req *http.Request) (*http.Response, *etagcache.Result) {
	t.Helper()
	ctx, result := etagcache.WithResult(req.Context())
	res, err := client.Do(req.WithContext(ctx))
	require.NoError(t, err)
	_, _ = io.ReadAll(res.Body)
	_ = res.Body.Close()
	return res, result
}

func get(t *testing.T, client *http.Client, url string) (*http.Response, *etagcache.Result) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	require.NoError(t, err)
	return do(t, client, req)
}

func TestSendsStoredETagUnchanged(t *testing.T) {
	server := &scriptedServer{handlers: []http.HandlerFunc{ok(etag, nil), status(304, nil)}}
	ts := httptest.NewServer(server)
	defer ts.Close()
	client, _ := newClient(nil)

	_, first := get(t, client, ts.URL)
	_, second := get(t, client, ts.URL)

	assert.Equal(t, []string{"", etag}, server.ifNoneMatch)
	assert.False(t, first.NotModified())
	assert.True(t, second.NotModified())
}

func TestNotModifiedResponseCarriesStoredHeaders(t *testing.T) {
	// A 304 may leave out headers that callers read, such as the environment ID. Headers the 304
	// does carry replace the stored ones.
	server := &scriptedServer{handlers: []http.HandlerFunc{
		ok(etag, map[string]string{"X-Ld-Envid": "env-1", "X-Other": "old"}),
		status(304, map[string]string{"X-Other": "new"}),
	}}
	ts := httptest.NewServer(server)
	defer ts.Close()
	client, _ := newClient(nil)

	get(t, client, ts.URL)
	res, _ := get(t, client, ts.URL)

	assert.Equal(t, http.StatusNotModified, res.StatusCode)
	assert.Equal(t, "env-1", res.Header.Get("X-Ld-Envid"))
	assert.Equal(t, "new", res.Header.Get("X-Other"))
}

func TestNotModifiedWithoutStoredEntryIsNotReported(t *testing.T) {
	// With no earlier response there is no data for the 304 to refer to, so the caller must see
	// it as an unexpected status.
	server := &scriptedServer{handlers: []http.HandlerFunc{status(304, nil)}}
	ts := httptest.NewServer(server)
	defer ts.Close()
	client, _ := newClient(nil)

	_, result := get(t, client, ts.URL)

	assert.Equal(t, []string{""}, server.ifNoneMatch)
	assert.False(t, result.NotModified())
}

func TestNotModifiedAfterResponseWithoutETag(t *testing.T) {
	// A 200 with no ETag sends no If-None-Match next time. If the server answers 304 anyway, the
	// stored response still counts, as it did with the httpcache library this replaced.
	server := &scriptedServer{handlers: []http.HandlerFunc{ok("", nil), status(304, nil)}}
	ts := httptest.NewServer(server)
	defer ts.Close()
	client, _ := newClient(nil)

	get(t, client, ts.URL)
	_, result := get(t, client, ts.URL)

	assert.Equal(t, []string{"", ""}, server.ifNoneMatch)
	assert.True(t, result.NotModified())
}

func TestErrorStatusForgetsETag(t *testing.T) {
	server := &scriptedServer{handlers: []http.HandlerFunc{
		ok(etag, nil), status(503, nil), status(304, nil),
	}}
	ts := httptest.NewServer(server)
	defer ts.Close()
	client, _ := newClient(nil)

	get(t, client, ts.URL)
	get(t, client, ts.URL)
	_, result := get(t, client, ts.URL)

	assert.Equal(t, []string{"", etag, ""}, server.ifNoneMatch)
	assert.False(t, result.NotModified())
}

func TestForgetDropsETag(t *testing.T) {
	server := &scriptedServer{handlers: []http.HandlerFunc{ok(etag, nil), status(304, nil)}}
	ts := httptest.NewServer(server)
	defer ts.Close()
	client, transport := newClient(nil)

	_, first := get(t, client, ts.URL)
	transport.Forget(first)
	_, result := get(t, client, ts.URL)

	assert.Equal(t, []string{"", ""}, server.ifNoneMatch)
	assert.False(t, result.NotModified())
}

func TestForgetOfEarlierRequestKeepsNewerEntry(t *testing.T) {
	server := &scriptedServer{handlers: []http.HandlerFunc{ok(`"a"`, nil), ok(`"b"`, nil), status(304, nil)}}
	ts := httptest.NewServer(server)
	defer ts.Close()
	client, transport := newClient(nil)

	_, first := get(t, client, ts.URL+"/a")
	get(t, client, ts.URL+"/b")
	transport.Forget(first)
	_, result := get(t, client, ts.URL+"/b")

	assert.Equal(t, `"b"`, server.ifNoneMatch[2])
	assert.True(t, result.NotModified())
}

func TestKeepsOnlyTheLastEntry(t *testing.T) {
	// An FDv2 poller moves to a new basis URL after a 200 and never requests the old one again.
	server := &scriptedServer{handlers: []http.HandlerFunc{
		ok(`"a"`, nil), ok(`"b"`, nil), status(304, nil),
	}}
	ts := httptest.NewServer(server)
	defer ts.Close()
	client, _ := newClient(nil)

	get(t, client, ts.URL+"?basis=a")
	get(t, client, ts.URL+"?basis=b")
	_, result := get(t, client, ts.URL+"?basis=a")

	assert.Equal(t, []string{"", "", ""}, server.ifNoneMatch)
	assert.False(t, result.NotModified())
}

func TestStoresETagUnderRedirectTarget(t *testing.T) {
	// The original URL's hop gets a 307 every time. The ETag is stored under, and sent to, the
	// URL the client was redirected to.
	server := &scriptedServer{handlers: []http.HandlerFunc{ok(etag, nil), status(304, nil)}}
	ts := httptest.NewServer(sharedtest.RedirectTo("/final")(server))
	defer ts.Close()
	client, _ := newClient(nil)

	first, _ := get(t, client, ts.URL+"/poll")
	_, second := get(t, client, ts.URL+"/poll")

	assert.Equal(t, "/final/poll", first.Request.URL.Path)
	assert.Equal(t, []string{"", etag}, server.ifNoneMatch)
	assert.True(t, second.NotModified())
}

func TestBodyNotReadToEndStoresNothing(t *testing.T) {
	// If the caller never got the whole body, a later 304 must not be taken to mean that it has
	// the data.
	server := &scriptedServer{handlers: []http.HandlerFunc{ok(etag, nil), status(304, nil)}}
	ts := httptest.NewServer(server)
	defer ts.Close()
	client, _ := newClient(nil)

	res, err := client.Get(ts.URL)
	require.NoError(t, err)
	_ = res.Body.Close()
	_, result := get(t, client, ts.URL)

	assert.Equal(t, []string{"", ""}, server.ifNoneMatch)
	assert.False(t, result.NotModified())
}

func TestBodyReadErrorStoresNothing(t *testing.T) {
	server := &scriptedServer{handlers: []http.HandlerFunc{
		func(w http.ResponseWriter, _ *http.Request) {
			// Promise more bytes than are sent, so that the client's read fails.
			w.Header().Set("ETag", etag)
			w.Header().Set("Content-Length", "100")
			_, _ = w.Write([]byte("{"))
		},
		status(304, nil),
	}}
	ts := httptest.NewServer(server)
	defer ts.Close()
	client, _ := newClient(nil)

	res, err := client.Get(ts.URL)
	require.NoError(t, err)
	_, readErr := io.ReadAll(res.Body)
	_ = res.Body.Close()
	require.Error(t, readErr)
	_, result := get(t, client, ts.URL)

	assert.Equal(t, []string{"", ""}, server.ifNoneMatch)
	assert.False(t, result.NotModified())
}

// failThenEOF fails its first read and returns EOF after that, as a custom transport's body
// may.
type failThenEOF struct{ failed bool }

func (b *failThenEOF) Read([]byte) (int, error) {
	if !b.failed {
		b.failed = true
		return 0, errors.New("connection reset")
	}
	return 0, io.EOF
}

func (b *failThenEOF) Close() error { return nil }

func TestBodyErrorThenEOFStoresNothing(t *testing.T) {
	requests := 0
	var ifNoneMatch []string
	base := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		ifNoneMatch = append(ifNoneMatch, req.Header.Get("If-None-Match"))
		if requests == 1 {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Etag": {etag}},
				Body: &failThenEOF{}, Request: req}, nil
		}
		return &http.Response{StatusCode: http.StatusNotModified, Header: http.Header{}, Body: http.NoBody,
			Request: req}, nil
	})
	client, _ := newClient(base)

	res, err := client.Get("http://example.invalid/")
	require.NoError(t, err)
	_, readErr := io.ReadAll(res.Body)
	require.Error(t, readErr)
	// Drain the rest, as the pollers do before closing.
	_, _ = io.ReadAll(res.Body)
	_ = res.Body.Close()
	_, result := get(t, client, "http://example.invalid/")

	assert.Equal(t, []string{"", ""}, ifNoneMatch)
	assert.False(t, result.NotModified())
}

func TestLeavesCallerRequestUnchanged(t *testing.T) {
	server := &scriptedServer{handlers: []http.HandlerFunc{ok(etag, nil), status(304, nil)}}
	ts := httptest.NewServer(server)
	defer ts.Close()
	client, _ := newClient(nil)

	get(t, client, ts.URL)
	req, err := http.NewRequest(http.MethodGet, ts.URL, nil)
	require.NoError(t, err)
	do(t, client, req)

	assert.Equal(t, etag, server.ifNoneMatch[1])
	assert.Empty(t, req.Header.Get("If-None-Match"))
}

func TestReplacesCallerSuppliedIfNoneMatch(t *testing.T) {
	// A fixed If-None-Match set through the HTTP configuration must not make a 304 count as an
	// answer for data the SDK has.
	server := &scriptedServer{handlers: []http.HandlerFunc{status(304, nil), ok(etag, nil), status(304, nil)}}
	ts := httptest.NewServer(server)
	defer ts.Close()
	client, _ := newClient(nil)

	withCallerHeader := func() *http.Request {
		req, err := http.NewRequest(http.MethodGet, ts.URL, nil)
		require.NoError(t, err)
		req.Header.Set("If-None-Match", `"caller"`)
		return req
	}
	_, first := do(t, client, withCallerHeader())
	do(t, client, withCallerHeader())
	_, third := do(t, client, withCallerHeader())

	assert.Equal(t, []string{"", "", etag}, server.ifNoneMatch)
	assert.False(t, first.NotModified())
	assert.True(t, third.NotModified())
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestNotModifiedWithURLRewritingTransport(t *testing.T) {
	// A custom transport may send the request to a different URL than the one the Transport saw.
	// The 304 is still matched to the stored entry.
	server := &scriptedServer{handlers: []http.HandlerFunc{ok(etag, nil), status(304, nil)}}
	ts := httptest.NewServer(server)
	defer ts.Close()
	rewrite := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		req = req.Clone(req.Context())
		req.URL.Path += "/rewritten"
		return http.DefaultTransport.RoundTrip(req)
	})
	client, _ := newClient(rewrite)

	get(t, client, ts.URL)
	_, result := get(t, client, ts.URL)

	assert.Equal(t, []string{"", etag}, server.ifNoneMatch)
	assert.True(t, result.NotModified())
}

func TestNotModifiedAfterResponseWithNilHeader(t *testing.T) {
	responses := []int{http.StatusOK, http.StatusNotModified}
	base := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		code := responses[0]
		responses = responses[1:]
		return &http.Response{StatusCode: code, Body: http.NoBody, Request: req}, nil
	})
	client, _ := newClient(base)

	get(t, client, "http://example.invalid/")
	res, result := get(t, client, "http://example.invalid/")

	assert.True(t, result.NotModified())
	assert.NotNil(t, res.Header)
}

func TestRequestWithoutResultStillUsesETag(t *testing.T) {
	server := &scriptedServer{handlers: []http.HandlerFunc{ok(etag, nil), status(304, nil)}}
	ts := httptest.NewServer(server)
	defer ts.Close()
	client, _ := newClient(nil)

	for range 2 {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, ts.URL, nil)
		require.NoError(t, err)
		res, err := client.Do(req)
		require.NoError(t, err)
		_, _ = io.ReadAll(res.Body)
		_ = res.Body.Close()
	}

	assert.Equal(t, []string{"", etag}, server.ifNoneMatch)
}
