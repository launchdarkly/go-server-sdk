// Package etagtest runs the same conditional-request scenarios against each polling
// requester, so that the FDv1 and FDv2 pollers handle ETags and 304 responses the same way.
//
// No non-test code may import this package.
package etagtest

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/launchdarkly/go-server-sdk/v7/internal/sharedtest"
)

// Poller is one polling requester, adapted to the questions the scenarios ask.
type Poller interface {
	// Poll makes one request. notModified is true when the requester reported "no changes"
	// because of a 304.
	Poll() (notModified bool, header http.Header, err error)
}

// Target describes a polling requester to run the scenarios against.
type Target struct {
	// ValidBody is a 200 response body that the requester accepts.
	ValidBody []byte
	// MalformedBody is a 200 response body that the requester rejects.
	MalformedBody []byte
	// New creates the requester. httpClient is nil unless a scenario needs a custom one.
	New func(t *testing.T, baseURI string, httpClient *http.Client) Poller
}

const (
	etag         = `W/"abc123"`
	etagHeader   = "ETag"
	envIDHeader  = "X-Ld-Envid"
	updatedEnvID = "env-2"
)

type step struct {
	handler http.HandlerFunc
	// wantIfNoneMatch is the If-None-Match header the request must carry.
	wantIfNoneMatch string
	wantNotModified bool
	wantErr         bool
	// wantEnvID, if set, is the X-LD-EnvID header a 304 must report. By default it is the one
	// from the last 200.
	wantEnvID string
}

type scenario struct {
	name  string
	steps func(target Target) []step
	// wrapServer, if set, wraps the test server's handler.
	wrapServer func(http.Handler) http.Handler
	// client, if set, makes the HTTP client given to the requester.
	client func() *http.Client
}

func respond(code int, body []byte, header map[string]string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		for k, v := range header {
			w.Header().Set(k, v)
		}
		w.WriteHeader(code)
		_, _ = w.Write(body)
	}
}

func valid(target Target, header map[string]string) http.HandlerFunc {
	h := map[string]string{etagHeader: etag}
	for k, v := range header {
		h[k] = v
	}
	return respond(http.StatusOK, target.ValidBody, h)
}

func notModified() http.HandlerFunc { return respond(http.StatusNotModified, nil, nil) }

type rewritePath struct{ base http.RoundTripper }

func (r rewritePath) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Path = "/rewritten" + req.URL.Path
	return r.base.RoundTrip(req)
}

func scenarios() []scenario {
	return []scenario{
		{
			name: "304 after a 200 is reported as not modified",
			steps: func(target Target) []step {
				return []step{
					{handler: valid(target, nil)},
					{handler: notModified(), wantIfNoneMatch: etag, wantNotModified: true},
				}
			},
		},
		{
			name: "304 with no earlier 200 is an error",
			steps: func(Target) []step {
				return []step{{handler: notModified(), wantErr: true}}
			},
		},
		{
			name: "error status forgets the ETag",
			steps: func(target Target) []step {
				return []step{
					{handler: valid(target, nil)},
					{handler: respond(http.StatusServiceUnavailable, nil, nil), wantIfNoneMatch: etag, wantErr: true},
					{handler: notModified(), wantErr: true},
				}
			},
		},
		{
			name: "malformed body forgets the ETag",
			steps: func(target Target) []step {
				return []step{
					{handler: respond(http.StatusOK, target.MalformedBody, map[string]string{etagHeader: etag}), wantErr: true},
					{handler: notModified(), wantErr: true},
				}
			},
		},
		{
			name: "body that fails partway through stores no ETag",
			steps: func(target Target) []step {
				truncated := respond(http.StatusOK, target.ValidBody[:len(target.ValidBody)/2], map[string]string{
					etagHeader:       etag,
					"Content-Length": strconv.Itoa(len(target.ValidBody)),
				})
				return []step{
					{handler: truncated, wantErr: true},
					{handler: notModified(), wantErr: true},
				}
			},
		},
		{
			name: "304 keeps the headers of the stored response",
			steps: func(target Target) []step {
				return []step{
					{handler: valid(target, map[string]string{envIDHeader: "env-1"})},
					{handler: notModified(), wantIfNoneMatch: etag, wantNotModified: true},
				}
			},
		},
		{
			name: "304 with a new ETag replaces the stored one",
			steps: func(target Target) []step {
				return []step{
					{handler: valid(target, map[string]string{envIDHeader: "env-1"})},
					{
						handler: respond(http.StatusNotModified, nil, map[string]string{
							etagHeader: `"new"`, envIDHeader: updatedEnvID,
						}),
						wantIfNoneMatch: etag, wantNotModified: true, wantEnvID: updatedEnvID,
					},
					{handler: notModified(), wantIfNoneMatch: `"new"`, wantNotModified: true, wantEnvID: updatedEnvID},
				}
			},
		},
		{
			name: "ETag is used after a redirect",
			steps: func(target Target) []step {
				return []step{
					{handler: valid(target, nil)},
					{handler: notModified(), wantIfNoneMatch: etag, wantNotModified: true},
				}
			},
			wrapServer: sharedtest.RedirectTo("/final"),
		},
		{
			name: "ETag is used with a transport that rewrites the URL",
			steps: func(target Target) []step {
				return []step{
					{handler: valid(target, nil)},
					{handler: notModified(), wantIfNoneMatch: etag, wantNotModified: true},
				}
			},
			wrapServer: func(h http.Handler) http.Handler { return http.StripPrefix("/rewritten", h) },
			client:     func() *http.Client { return &http.Client{Transport: rewritePath{http.DefaultTransport}} },
		},
	}
}

// Run runs every scenario against target.
func Run(t *testing.T, target Target) {
	for _, sc := range scenarios() {
		t.Run(sc.name, func(t *testing.T) {
			steps := sc.steps(target)
			var got []string
			var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = append(got, r.Header.Get("If-None-Match"))
				require.LessOrEqual(t, len(got), len(steps), "more requests than steps")
				steps[len(got)-1].handler(w, r)
			})
			if sc.wrapServer != nil {
				handler = sc.wrapServer(handler)
			}
			ts := httptest.NewServer(handler)
			defer ts.Close()

			var client *http.Client
			if sc.client != nil {
				client = sc.client()
			}
			poller := target.New(t, ts.URL, client)

			var lastEnvID string
			for i, s := range steps {
				notModified, header, err := poller.Poll()
				require.Len(t, got, i+1, "step %d made no request", i)
				assert.Equal(t, s.wantIfNoneMatch, got[i], "step %d If-None-Match", i)
				assert.Equal(t, s.wantNotModified, notModified, "step %d not modified", i)
				if s.wantErr {
					assert.Error(t, err, "step %d", i)
				} else {
					assert.NoError(t, err, "step %d", i)
				}
				if s.wantEnvID != "" {
					lastEnvID = s.wantEnvID
				}
				if s.wantNotModified {
					assert.Equal(t, lastEnvID, header.Get(envIDHeader), "step %d stored headers", i)
				} else if header != nil {
					lastEnvID = header.Get(envIDHeader)
				}
			}
		})
	}
}
