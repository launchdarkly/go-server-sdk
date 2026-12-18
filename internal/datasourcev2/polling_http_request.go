package datasourcev2

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"

	"github.com/launchdarkly/go-sdk-common/v3/ldlog"
	"github.com/launchdarkly/go-server-sdk/v7/internal"
	"github.com/launchdarkly/go-server-sdk/v7/internal/datakinds"
	"github.com/launchdarkly/go-server-sdk/v7/internal/endpoints"
	"github.com/launchdarkly/go-server-sdk/v7/subsystems"
)

// pollingRequester is the internal implementation of getting flag/segment data from the LD polling endpoints.
type pollingRequester struct {
	httpClient *http.Client
	baseURI    string
	filterKey  string
	headers    http.Header
	loggers    ldlog.Loggers
	// The options that the changesets use to deserialize flags and segments.
	deserializeOptions datakinds.DeserializeOptions

	// lastHeader holds the headers of the response whose data was last applied, or nil if there
	// is none. Its ETag is sent with the next request, so that the server can answer 304 if
	// nothing has changed.
	lastHeader http.Header
}

type malformedJSONError struct {
	innerError error
}

func (e malformedJSONError) Error() string {
	return e.innerError.Error()
}

func newPollingRequester(
	context subsystems.ClientContext,
	httpClient *http.Client,
	baseURI string,
	filterKey string,
) *pollingRequester {
	if httpClient == nil {
		httpClient = context.GetHTTP().CreateHTTPClient()
	}

	return &pollingRequester{
		httpClient: httpClient,
		baseURI:    baseURI,
		filterKey:  filterKey,
		headers:    context.GetHTTP().DefaultHeaders,
		loggers:    context.GetLogging().Loggers,

		deserializeOptions: internal.DataKindDeserializeOptions(context),
	}
}

func (r *pollingRequester) BaseURI() string {
	return r.baseURI
}

func (r *pollingRequester) FilterKey() string {
	return r.filterKey
}

func (r *pollingRequester) Request(
	ctx context.Context,
	selector subsystems.Selector,
) (_ *subsystems.ChangeSet, _ http.Header, err error) {
	if r.loggers.IsDebugEnabled() {
		r.loggers.Debug("Polling LaunchDarkly for feature flag updates")
	}

	body, cached, headers, err := r.makeRequest(ctx, endpoints.PollingRequestV2Path, selector)
	if err != nil {
		return nil, headers, err
	}
	if cached {
		return subsystems.NewChangeSetBuilder().NoChanges(), headers, nil
	}

	// Store the response once it has been processed. If it can't be, forget the stored ETag too: a
	// 304 would mean the data hasn't changed since this response, and its data was never applied.
	defer func() {
		if err != nil {
			r.lastHeader = nil
		} else {
			r.lastHeader = headers.Clone()
		}
	}()

	var payload subsystems.PollingPayload
	if err = json.Unmarshal(body, &payload); err != nil {
		return nil, headers, malformedJSONError{err}
	}

	changeSet := subsystems.NewChangeSetBuilder().WithDeserializeOptions(r.deserializeOptions)

	for _, event := range payload.Events {
		select {
		case <-ctx.Done():
			return nil, headers, ctx.Err()
		default:
			switch event.Name {
			case subsystems.EventServerIntent:
				var serverIntent subsystems.ServerIntent
				err := json.Unmarshal(event.Data, &serverIntent)
				if err != nil {
					return nil, headers, err
				}
				if serverIntent.Payload.Code == subsystems.IntentNone {
					return changeSet.NoChanges(), headers, nil
				}
				changeSet.Start(serverIntent)
			case subsystems.EventPutObject:
				var put subsystems.PutObject
				if err := json.Unmarshal(event.Data, &put); err != nil {
					return nil, headers, err
				}
				changeSet.AddPut(put.Kind, put.Key, put.Version, put.Object)
			case subsystems.EventDeleteObject:
				var deleteObject subsystems.DeleteObject
				if err := json.Unmarshal(event.Data, &deleteObject); err != nil {
					return nil, headers, err
				}
				changeSet.AddDelete(deleteObject.Kind, deleteObject.Key, deleteObject.Version)
			case subsystems.EventPayloadTransferred:
				var selector subsystems.Selector
				if err := json.Unmarshal(event.Data, &selector); err != nil {
					return nil, headers, err
				}
				changeset, err := changeSet.Finish(selector)
				if err != nil {
					return nil, headers, err
				}
				// Decode the flag and segment objects now. The store can't apply a change set with a
				// malformed object, so report it here, and the stored ETag is dropped.
				if _, err := changeset.Collections(); err != nil {
					return nil, headers, malformedJSONError{err}
				}
				return changeset, headers, nil
			}
		}
	}

	return nil, headers, fmt.Errorf("didn't receive any known protocol events in polling payload")
}

func (r *pollingRequester) makeRequest(
	ctx context.Context,
	resource string,
	selector subsystems.Selector,
) ([]byte, bool, http.Header, error) {
	req, reqErr := http.NewRequestWithContext(ctx, "GET", endpoints.AddPath(r.baseURI, resource), nil)
	if reqErr != nil {
		reqErr = fmt.Errorf(
			"unable to create a poll request; this is not a network problem, most likely a bad base URI: %w",
			reqErr,
		)
		return nil, false, nil, reqErr
	}

	params := url.Values{}

	if selector.IsDefined() {
		params["basis"] = []string{selector.State()}
	}

	if r.filterKey != "" {
		params["filter"] = []string{r.filterKey}
	}

	if len(params) > 0 {
		req.URL.RawQuery = params.Encode()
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

	if err := checkForHTTPError(res.StatusCode, res.Header, url); err != nil {
		r.lastHeader = nil
		return nil, false, res.Header, err
	}

	body, ioErr := io.ReadAll(res.Body)

	if ioErr != nil {
		return nil, false, res.Header, ioErr
	}
	return body, false, res.Header, nil
}
