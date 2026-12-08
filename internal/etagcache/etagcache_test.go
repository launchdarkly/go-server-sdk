package etagcache_test

import (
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

func newClient() (*http.Client, *etagcache.Transport) {
	transport := etagcache.NewTransport(nil)
	return &http.Client{Transport: transport}, transport
}

func get(t *testing.T, client *http.Client, url string) *http.Response {
	t.Helper()
	res, err := client.Get(url)
	require.NoError(t, err)
	_ = res.Body.Close()
	return res
}

func TestSendsStoredETagUnchanged(t *testing.T) {
	server := &scriptedServer{handlers: []http.HandlerFunc{ok(etag, nil), status(304, nil)}}
	ts := httptest.NewServer(server)
	defer ts.Close()
	client, transport := newClient()

	first := get(t, client, ts.URL)
	second := get(t, client, ts.URL)

	assert.Equal(t, []string{"", etag}, server.ifNoneMatch)
	assert.False(t, transport.NotModified(first))
	assert.True(t, transport.NotModified(second))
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
	client, _ := newClient()

	get(t, client, ts.URL)
	res := get(t, client, ts.URL)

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
	client, transport := newClient()

	res := get(t, client, ts.URL)

	assert.Equal(t, []string{""}, server.ifNoneMatch)
	assert.False(t, transport.NotModified(res))
}

func TestNotModifiedAfterResponseWithoutETag(t *testing.T) {
	// A 200 with no ETag sends no If-None-Match next time. If the server answers 304 anyway, the
	// stored response still counts, as it did with the httpcache library this replaced.
	server := &scriptedServer{handlers: []http.HandlerFunc{ok("", nil), status(304, nil)}}
	ts := httptest.NewServer(server)
	defer ts.Close()
	client, transport := newClient()

	get(t, client, ts.URL)
	res := get(t, client, ts.URL)

	assert.Equal(t, []string{"", ""}, server.ifNoneMatch)
	assert.True(t, transport.NotModified(res))
}

func TestErrorStatusForgetsETag(t *testing.T) {
	server := &scriptedServer{handlers: []http.HandlerFunc{
		ok(etag, nil), status(503, nil), status(304, nil),
	}}
	ts := httptest.NewServer(server)
	defer ts.Close()
	client, transport := newClient()

	get(t, client, ts.URL)
	get(t, client, ts.URL)
	res := get(t, client, ts.URL)

	assert.Equal(t, []string{"", etag, ""}, server.ifNoneMatch)
	assert.False(t, transport.NotModified(res))
}

func TestDeleteForgetsETag(t *testing.T) {
	server := &scriptedServer{handlers: []http.HandlerFunc{ok(etag, nil), status(304, nil)}}
	ts := httptest.NewServer(server)
	defer ts.Close()
	client, transport := newClient()

	first := get(t, client, ts.URL)
	transport.Delete(first.Request.URL.String())
	res := get(t, client, ts.URL)

	assert.Equal(t, []string{"", ""}, server.ifNoneMatch)
	assert.False(t, transport.NotModified(res))
}

func TestStoresETagUnderRedirectTarget(t *testing.T) {
	// The original URL's hop gets a 307 every time. The ETag is stored under, and sent to, the
	// URL the client was redirected to.
	server := &scriptedServer{handlers: []http.HandlerFunc{ok(etag, nil), status(304, nil)}}
	ts := httptest.NewServer(sharedtest.RedirectTo("/final")(server))
	defer ts.Close()
	client, transport := newClient()

	first := get(t, client, ts.URL+"/poll")
	second := get(t, client, ts.URL+"/poll")

	assert.Equal(t, "/final/poll", first.Request.URL.Path)
	assert.Equal(t, []string{"", etag}, server.ifNoneMatch)
	assert.True(t, transport.NotModified(second))
}

func TestLeavesCallerRequestUnchanged(t *testing.T) {
	server := &scriptedServer{handlers: []http.HandlerFunc{ok(etag, nil), status(304, nil)}}
	ts := httptest.NewServer(server)
	defer ts.Close()
	client, _ := newClient()

	get(t, client, ts.URL)
	req, err := http.NewRequest(http.MethodGet, ts.URL, nil)
	require.NoError(t, err)
	res, err := client.Do(req)
	require.NoError(t, err)
	_ = res.Body.Close()

	assert.Equal(t, etag, server.ifNoneMatch[1])
	assert.Empty(t, req.Header.Get("If-None-Match"))
}

func TestKeepsCallerSuppliedIfNoneMatch(t *testing.T) {
	server := &scriptedServer{handlers: []http.HandlerFunc{ok(etag, nil), status(304, nil)}}
	ts := httptest.NewServer(server)
	defer ts.Close()
	client, _ := newClient()

	get(t, client, ts.URL)
	req, err := http.NewRequest(http.MethodGet, ts.URL, nil)
	require.NoError(t, err)
	req.Header.Set("If-None-Match", `"caller"`)
	res, err := client.Do(req)
	require.NoError(t, err)
	_ = res.Body.Close()

	assert.Equal(t, `"caller"`, server.ifNoneMatch[1])
}
