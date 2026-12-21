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
	// The options that the requester uses to deserialize flags and segments.
	deserializeOptions datakinds.DeserializeOptions

	// lastHeader holds the headers of the response whose data was last applied, or nil if there
	// is none. Its ETag is sent with the next request, so that the server can answer 304 if
	// nothing has changed.
	lastHeader http.Header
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

	return &PollingRequester{
		httpClient: httpClient,
		baseURI:    baseURI,
		filterKey:  filterKey,
		headers:    context.GetHTTP().DefaultHeaders,
		loggers:    context.GetLogging().Loggers,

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

	body, cached, headers, err := r.makeRequest(endpoints.PollingRequestPath)
	if err != nil {
		return nil, false, headers, err
	}
	if cached {
		return nil, true, headers, nil
	}

	reader := jreader.NewReader(body)
	data := parseAllStoreDataFromJSONReader(&reader, r.deserializeOptions)
	if err := reader.Error(); err != nil {
		// Forget the stored ETag too. A 304 would mean the data hasn't changed since this response,
		// and this response's data was never applied.
		r.lastHeader = nil
		return nil, false, headers, MalformedJSONError{err}
	}
	r.lastHeader = headers.Clone()
	return data, cached, headers, nil
}

func (r *PollingRequester) makeRequest(resource string) ([]byte, bool, http.Header, error) {
	req, reqErr := http.NewRequest("GET", endpoints.AddPath(r.baseURI, resource), nil)
	if reqErr != nil {
		reqErr = fmt.Errorf(
			"unable to create a poll request; this is not a network problem, most likely a bad base URI: %w",
			reqErr,
		)
		return nil, false, nil, reqErr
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
	if etag := r.lastHeader.Get("ETag"); etag != "" {
		req.Header.Set("If-None-Match", etag)
	}

	res, resErr := r.httpClient.Do(req)

	if resErr != nil {
		return nil, false, nil, resErr
	}

	defer func() {
		_, _ = io.ReadAll(res.Body)
		_ = res.Body.Close()
	}()

	if res.StatusCode == http.StatusNotModified && r.lastHeader != nil {
		// A 304 carries only the headers that changed, so report them on top of the stored ones.
		maps.Copy(r.lastHeader, res.Header)
		return nil, true, r.lastHeader.Clone(), nil
	}

	if err := checkForHTTPError(res.StatusCode, url); err != nil {
		r.lastHeader = nil
		return nil, false, res.Header, err
	}

	body, ioErr := io.ReadAll(res.Body)

	if ioErr != nil {
		return nil, false, res.Header, ioErr
	}
	return body, false, res.Header, nil
}
