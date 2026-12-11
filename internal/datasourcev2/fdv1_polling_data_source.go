package datasourcev2

import (
	"context"
	"net/http"

	"github.com/launchdarkly/go-sdk-common/v3/ldlog"
	"github.com/launchdarkly/go-server-sdk/v7/internal/datasource"
	"github.com/launchdarkly/go-server-sdk/v7/subsystems"
)

type fdv1ToFDv2Requester struct {
	requester *datasource.PollingRequester
	loggers   ldlog.Loggers
}

func (r *fdv1ToFDv2Requester) Request(
	ctx context.Context,
	selector subsystems.Selector,
) (*subsystems.ChangeSet, http.Header, error) {
	data, cached, headers, err := r.requester.Request()
	if err != nil {
		// The FDv1 requester returns its own error type for a malformed body. Convert it to the
		// FDv2 type so that the data source reports the INVALID_DATA error kind.
		if mje, ok := err.(datasource.MalformedJSONError); ok {
			err = malformedJSONError{innerError: mje.Err}
		}
		// Convert the FDv1 HTTP error to this package's HTTP error type.
		if hse, ok := err.(datasource.HTTPStatusError); ok {
			err = httpStatusError{Message: hse.Message, Code: hse.Code, Header: headers}
		}
		return nil, headers, err
	}

	code := subsystems.IntentTransferFull
	reason := "cant-catchup"

	if cached {
		code = subsystems.IntentNone
		reason = "cached"
	}

	intent := subsystems.ServerIntent{
		Payload: subsystems.Payload{
			ID:     "arbitrary-id",
			Target: 0,
			Code:   code,
			Reason: reason,
		},
	}

	// Data is already in Collection format, use NewChangeSetFromCollections
	// to avoid the overhead of converting Collections -> Changes -> Collections
	changeset, err := subsystems.NewChangeSetFromCollections(
		intent,
		subsystems.NoSelector(),
		data,
	)
	return changeset, headers, err
}

func (r *fdv1ToFDv2Requester) BaseURI() string {
	return r.requester.BaseURI()
}

func (r *fdv1ToFDv2Requester) FilterKey() string {
	return r.requester.FilterKey()
}

// NewFDv1PollingProcessor creates the internal implementation of the polling data source.
func NewFDv1PollingProcessor(
	context subsystems.ClientContext,
	cfg datasource.PollingConfig,
) *PollingProcessor {
	requester := &fdv1ToFDv2Requester{
		requester: datasource.NewPollingRequester(context, context.GetHTTP().CreateHTTPClient(), cfg.BaseURI, cfg.FilterKey),
		loggers:   context.GetLogging().Loggers,
	}
	return newPollingProcessor(context, requester, cfg.PollInterval)
}
