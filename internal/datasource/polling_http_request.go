package datasource

import (
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/launchdarkly/go-sdk-common/v3/ldlog"
	"github.com/launchdarkly/go-server-sdk/v7/internal"
	"github.com/launchdarkly/go-server-sdk/v7/internal/datakinds"
	"github.com/launchdarkly/go-server-sdk/v7/internal/endpoints"
	"github.com/launchdarkly/go-server-sdk/v7/internal/etagcache"
	"github.com/launchdarkly/go-server-sdk/v7/subsystems"
	"github.com/launchdarkly/go-server-sdk/v7/subsystems/ldstoretypes"

	"github.com/launchdarkly/go-jsonstream/v3/jreader"

	"maps"
)

// PollingRequester is the internal implementation of getting flag/segment data from the LD polling endpoints.
type PollingRequester struct {
	httpClient *http.Client
	baseURI    string
	filterKey  string
	headers    http.Header
	loggers    ldlog.Loggers
	etags      *etagcache.Transport
	// The options that the requester uses to deserialize flags and segments.
	deserializeOptions datakinds.DeserializeOptions
}

// MalformedJSONError reports that a polling response body is not valid JSON. The data source
// reports this error with the INVALID_DATA error kind. This is for internal use only and should
// not be relied upon by consumers.
type MalformedJSONError struct {
	// Err is the error from the JSON parser.
	Err error
}

func (e MalformedJSONError) Error() string {
	return e.Err.Error()
}

// NewPollingRequester creates a new PollingRequester instance. This is for
// internal use only and should not be relied upon by consumers.
func NewPollingRequester(
	context subsystems.ClientContext,
	httpClient *http.Client,
	baseURI string,
	filterKey string,
) *PollingRequester {
	if httpClient == nil {
		httpClient = context.GetHTTP().CreateHTTPClient()
	}

	etags := etagcache.NewTransport(httpClient.Transport)
	modifiedClient := *httpClient
	modifiedClient.Transport = etags

	return &PollingRequester{
		httpClient: &modifiedClient,
		baseURI:    baseURI,
		filterKey:  filterKey,
		headers:    context.GetHTTP().DefaultHeaders,
		loggers:    context.GetLogging().Loggers,
		etags:      etags,

		deserializeOptions: internal.DataKindDeserializeOptions(context),
	}
}

// BaseURI returns the base URI used for the polling request.
func (r *PollingRequester) BaseURI() string {
	return r.baseURI
}

// FilterKey returns the filter key used for the polling request.
func (r *PollingRequester) FilterKey() string {
	return r.filterKey
}

// Request makes a request to the LaunchDarkly polling endpoint for feature flag updates.
// It returns the data in the form of a slice of ldstoretypes.Collection.
// The boolean return value is true if the server reported that the data has not changed since the
// last successful request, in which case no data is returned.
// If an error occurs, it will be returned as the third return value.
func (r *PollingRequester) Request() ([]ldstoretypes.Collection, bool, http.Header, error) {
	if r.loggers.IsDebugEnabled() {
		r.loggers.Debug("Polling LaunchDarkly for feature flag updates")
	}

	body, cached, headers, cacheKey, err := r.makeRequest(endpoints.PollingRequestPath)
	if err != nil {
		return nil, false, headers, err
	}
	if cached {
		return nil, true, headers, nil
	}

	reader := jreader.NewReader(body)
	data := parseAllStoreDataFromJSONReader(&reader, r.deserializeOptions)
	if err := reader.Error(); err != nil {
		// Forget the unusable response's ETag. Otherwise it would be sent on the next poll, and a
		// 304 response would be treated as "no changes" to data that was never applied.
		r.etags.Delete(cacheKey)
		return nil, false, headers, MalformedJSONError{err}
	}
	return data, cached, headers, nil
}

func (r *PollingRequester) makeRequest(resource string) ([]byte, bool, http.Header, string, error) {
	req, reqErr := http.NewRequest("GET", endpoints.AddPath(r.baseURI, resource), nil)
	if reqErr != nil {
		reqErr = fmt.Errorf(
			"unable to create a poll request; this is not a network problem, most likely a bad base URI: %w",
			reqErr,
		)
		return nil, false, nil, "", reqErr
	}
	if r.filterKey != "" {
		req.URL.RawQuery = url.Values{
			"filter": {r.filterKey},
		}.Encode()
	}
	url := req.URL.String()
	if r.headers != nil {
		req.Header = maps.Clone(r.headers)
	}

	res, resErr := r.httpClient.Do(req)

	if resErr != nil {
		return nil, false, nil, "", resErr
	}

	defer func() {
		_, _ = io.ReadAll(res.Body)
		_ = res.Body.Close()
	}()

	if r.etags.NotModified(res) {
		return nil, true, res.Header, "", nil
	}

	if err := checkForHTTPError(res.StatusCode, url); err != nil {
		return nil, false, res.Header, "", err
	}

	body, ioErr := io.ReadAll(res.Body)

	if ioErr != nil {
		return nil, false, res.Header, "", ioErr // COVERAGE: there is no way to simulate this condition in unit tests
	}
	// Return the URL of the last request. After a redirect, the ETag is stored under that URL, not
	// under the original one.
	return body, false, res.Header, res.Request.URL.String(), nil
}
