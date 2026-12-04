package datasystem

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/launchdarkly/go-server-sdk/v7/interfaces"
	"github.com/launchdarkly/go-server-sdk/v7/internal"
	"github.com/launchdarkly/go-server-sdk/v7/internal/datasource"
	"github.com/launchdarkly/go-server-sdk/v7/internal/datasourcev2"
	"github.com/launchdarkly/go-server-sdk/v7/internal/sharedtest"
	"github.com/launchdarkly/go-server-sdk/v7/subsystems"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The real FDv1 polling synchronizer runs as the FDv1 fallback against a server whose responses
// also direct a fallback to FDv1. The data system must not restart the FDv1 fallback synchronizer
// for each response. With a 30-second poll interval, one request is the only correct count. A
// 401 is not recoverable, so the data system must also park the FDv1 fallback synchronizer.
func TestFDv2DoesNotRestartFDv1PollingFallbackWhenResponsesDirectFallback(t *testing.T) {
	for _, status := range []int{200, 401} {
		t.Run(fmt.Sprintf("status %d", status), func(t *testing.T) {
			var requests int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				atomic.AddInt64(&requests, 1)
				w.Header().Set("X-LD-FD-Fallback", "true")
				w.WriteHeader(status)
				if status == http.StatusOK {
					_, _ = w.Write([]byte(`{"flags":{},"segments":{}}`))
				}
			}))
			defer server.Close()

			clientContext := &internal.ClientContextImpl{
				BasicClientContext: subsystems.BasicClientContext{
					SDKKey:  sharedtest.TestSDKKey,
					Logging: sharedtest.TestLoggingConfig(),
					HTTP: subsystems.HTTPConfiguration{
						CreateHTTPClient: func() *http.Client { return server.Client() },
					},
				},
			}
			primary := newScriptedSynchronizer("primary")
			system, err := NewFDv2(false, fixedConfig{Synchronizers: subsystems.SynchronizersConfiguration{
				SynchronizerBuilders: []func() (subsystems.DataSynchronizer, error){
					func() (subsystems.DataSynchronizer, error) { return primary, nil },
				},
				FDv1FallbackBuilder: func() (subsystems.DataSynchronizer, error) {
					return datasourcev2.NewFDv1PollingProcessor(clientContext, datasource.PollingConfig{
						BaseURI:      server.URL,
						PollInterval: 30 * time.Second,
					}), nil
				},
			}}, clientContext, nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = system.Stop() })

			system.Start(make(chan struct{}))
			primary.requireRun(t) <- subsystems.DataSynchronizerResult{
				State:          interfaces.DataSourceStateInterrupted,
				FallbackToFDv1: true,
			}

			require.Eventually(t, func() bool { return atomic.LoadInt64(&requests) > 0 }, time.Second, time.Millisecond)
			time.Sleep(time.Second)
			require.NoError(t, system.Stop())

			assert.Equal(t, int64(1), atomic.LoadInt64(&requests))
			primary.assertNoRun(t)

			fdv1Slot := system.synchronizers.slots[len(system.synchronizers.slots)-1]
			require.True(t, fdv1Slot.isFDv1Fallback)
			if status == http.StatusUnauthorized {
				assert.False(t, fdv1Slot.parkedUntil.IsZero(), "the FDv1 fallback synchronizer should be parked")
			} else {
				assert.True(t, fdv1Slot.parkedUntil.IsZero(), "the FDv1 fallback synchronizer should not be parked")
			}
		})
	}
}
