package datasystem

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/launchdarkly/go-server-sdk/v7/interfaces"
	"github.com/launchdarkly/go-server-sdk/v7/internal"
	"github.com/launchdarkly/go-server-sdk/v7/internal/datakinds"
	"github.com/launchdarkly/go-server-sdk/v7/internal/sharedtest"
	"github.com/launchdarkly/go-server-sdk/v7/subsystems"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeSynchronizer is a DataSynchronizer whose results are driven entirely by the test.
// A synchronizer that is never fed a result models one that connects and then stays
// silent: it gives the loop nothing to act on, so advancing depends on the fallback
// condition rather than on a reported state.
type fakeSynchronizer struct {
	name      string
	results   chan subsystems.DataSynchronizerResult
	started   chan struct{}
	startOnce sync.Once
}

func newFakeSynchronizer(name string) *fakeSynchronizer {
	return &fakeSynchronizer{
		name:    name,
		results: make(chan subsystems.DataSynchronizerResult, 1),
		started: make(chan struct{}),
	}
}

func (f *fakeSynchronizer) Name() string { return f.name }

func (f *fakeSynchronizer) Fetch(
	_ subsystems.DataSelector,
	_ context.Context,
) (*subsystems.Basis, bool, error) {
	return nil, false, nil
}

func (f *fakeSynchronizer) Sync(_ subsystems.DataSelector) <-chan subsystems.DataSynchronizerResult {
	f.startOnce.Do(func() { close(f.started) })
	return f.results
}

func (f *fakeSynchronizer) Close() error { return nil }

// wasStarted reports whether Sync was called within the timeout.
func (f *fakeSynchronizer) wasStarted(timeout time.Duration) bool {
	select {
	case <-f.started:
		return true
	case <-time.After(timeout):
		return false
	}
}

func makeFallbackTestFDv2(t *testing.T, syncs ...*fakeSynchronizer) *FDv2 {
	t.Helper()
	builders := make([]func() (subsystems.DataSynchronizer, error), 0, len(syncs))
	for _, s := range syncs {
		s := s
		builders = append(builders, func() (subsystems.DataSynchronizer, error) { return s, nil })
	}
	clientContext := &internal.ClientContextImpl{
		BasicClientContext: subsystems.BasicClientContext{
			SDKKey:  sharedtest.TestSDKKey,
			Logging: sharedtest.TestLoggingConfig(),
		},
	}
	system, err := NewFDv2(false, fixedConfig{
		Synchronizers: subsystems.SynchronizersConfiguration{SynchronizerBuilders: builders},
	}, clientContext, nil)
	require.NoError(t, err)
	return system
}

// TestFDv2FallbackConditionDuringStartup covers the predicate that decides whether to
// abandon the current synchronizer. Startup allows a short window and steady state a
// long one, and the two are told apart by whether any data has been applied rather than
// by the status value -- a synchronizer can report Interrupted before the first payload
// arrives, and startup must still use the short window.
func TestFDv2FallbackConditionDuringStartup(t *testing.T) {
	system := makeFallbackTestFDv2(t)
	t.Cleanup(func() { _ = system.Stop() })

	for _, tc := range []struct {
		name        string
		dataApplied bool
		state       interfaces.DataSourceState
		stateAge    time.Duration
		want        bool
	}{
		{
			name:     "starting up, still within the grace period",
			state:    interfaces.DataSourceStateInitializing,
			stateAge: 5 * time.Second,
			want:     false,
		},
		{
			name:     "starting up, past the grace period",
			state:    interfaces.DataSourceStateInitializing,
			stateAge: 11 * time.Second,
			want:     true,
		},
		{
			// Status is Interrupted rather than Initializing because a permanent failure
			// was reported, but no data has ever been applied, so this is still startup
			// and the short window must apply.
			name:     "starting up after a permanent failure, past the grace period",
			state:    interfaces.DataSourceStateInterrupted,
			stateAge: 11 * time.Second,
			want:     true,
		},
		{
			name:     "starting up after a permanent failure, within the grace period",
			state:    interfaces.DataSourceStateInterrupted,
			stateAge: 5 * time.Second,
			want:     false,
		},
		{
			// Once data has been applied the short timer must NOT apply, or a transient
			// blip would cost the current synchronizer after ten seconds instead of a
			// minute, and recovery back to it takes five minutes of healthy operation.
			name:        "running, interrupted for less than a minute",
			dataApplied: true,
			state:       interfaces.DataSourceStateInterrupted,
			stateAge:    11 * time.Second,
			want:        false,
		},
		{
			name:        "running, interrupted for more than a minute",
			dataApplied: true,
			state:       interfaces.DataSourceStateInterrupted,
			stateAge:    61 * time.Second,
			want:        true,
		},
		{
			name:        "running and healthy",
			dataApplied: true,
			state:       interfaces.DataSourceStateValid,
			stateAge:    10 * time.Minute,
			want:        false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			system.dataApplied.Set(tc.dataApplied)
			status := interfaces.DataSourceStatus{
				State:      tc.state,
				StateSince: time.Now().Add(-tc.stateAge),
			}
			assert.Equal(t, tc.want, system.fallbackCond(status))
		})
	}
}

// A synchronizer that reports a reset clears its park escalation.
func TestFDv2ResetSignalClearsParkEscalation(t *testing.T) {
	only := newFakeSynchronizer("only")
	system := makeFallbackTestFDv2(t, only)

	// Stand in for two earlier parks.
	system.synchronizers.slots[0].parkAttempts = 2

	only.results <- subsystems.DataSynchronizerResult{
		State:             interfaces.DataSourceStateValid,
		ChangeSet:         subsystems.NewChangeSetBuilder().Empty(subsystems.NewSelector("state", 1)),
		ResetThresholdMet: true,
	}

	ready := make(chan struct{})
	system.Start(ready)
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the result to be consumed")
	}
	require.NoError(t, system.Stop())

	assert.Equal(t, 0, system.synchronizers.slots[0].parkAttempts)
}

// An explicit shutdown is the one condition that still reports Off, matching FDv1. Stop sets the
// status before returning, so no wait is needed here.
func TestFDv2ReportsOffAfterShutdown(t *testing.T) {
	system := makeFallbackTestFDv2(t, newFakeSynchronizer("only"))
	system.Start(make(chan struct{}))

	require.NoError(t, system.Stop())

	assert.Equal(t, interfaces.DataSourceStateOff, system.getStatus().State)
}

// One status can satisfy both the fallback and the recovery condition: Valid for longer than the
// recovery window, with no data ever applied. The data system must recover to the more-preferred
// synchronizer rather than fall back to the next one.
func TestFDv2RecoveryTakesPrecedenceOverFallback(t *testing.T) {
	system := makeFallbackTestFDv2(t, newFakeSynchronizer("first"), newFakeSynchronizer("second"))
	t.Cleanup(func() { _ = system.Stop() })

	// Select the second synchronizer, so that a more-preferred one is eligible.
	system.synchronizers.next()
	system.synchronizers.next()
	require.False(t, system.synchronizers.isCurrentFirstEligible())

	status := interfaces.DataSourceStatus{
		State:      interfaces.DataSourceStateValid,
		StateSince: time.Now().Add(-6 * time.Minute),
	}

	// Both conditions hold for this status, which is what makes the precedence observable.
	require.True(t, system.fallbackCond(status))
	require.True(t, system.recoveryCond(status))

	assert.Equal(t, syncRecover, system.conditionAction(status))
}

// After a park the data system waits a jittered second before starting the next synchronizer, so
// that a fleet-wide failure does not restart every instance at the same moment.
func TestFDv2WaitsFailoverDelayAfterParking(t *testing.T) {
	failing := newFakeSynchronizer("failing")
	next := newFakeSynchronizer("next")

	system := makeFallbackTestFDv2(t, failing, next)
	t.Cleanup(func() { _ = system.Stop() })

	failing.results <- subsystems.DataSynchronizerResult{
		State:             interfaces.DataSourceStateInterrupted,
		UnexpectedFailure: true,
		Error: interfaces.DataSourceErrorInfo{
			Kind:       interfaces.DataSourceErrorKindErrorResponse,
			StatusCode: 401,
		},
	}

	system.Start(make(chan struct{}))
	require.True(t, failing.wasStarted(5*time.Second), "first synchronizer should start")

	start := time.Now()
	require.True(t, next.wasStarted(5*time.Second), "second synchronizer should start")
	assert.Greater(t, time.Since(start), 400*time.Millisecond)
}

// A synchronizer that fails to build is parked like any other unexpected failure, so the same
// failover delay follows.
func TestFDv2WaitsFailoverDelayAfterBuildFailure(t *testing.T) {
	next := newFakeSynchronizer("next")

	system := makeFallbackTestFDv2(t, newFakeSynchronizer("unbuildable"), next)
	t.Cleanup(func() { _ = system.Stop() })
	system.synchronizers.slots[0].build = func() (subsystems.DataSynchronizer, error) {
		return nil, errors.New("build failed")
	}

	start := time.Now()
	system.Start(make(chan struct{}))
	require.True(t, next.wasStarted(5*time.Second), "second synchronizer should start")
	assert.Greater(t, time.Since(start), 400*time.Millisecond)
}

// TestFDv2ParksSynchronizerOnUnexpectedFailure checks that an unexpected failure moves the
// data system on immediately. The startup fallback window is ten seconds, so a move inside
// two seconds can only have come from the failure itself.
func TestFDv2ParksSynchronizerOnUnexpectedFailure(t *testing.T) {
	failing := newFakeSynchronizer("failing")
	next := newFakeSynchronizer("next")

	system := makeFallbackTestFDv2(t, failing, next)
	t.Cleanup(func() { _ = system.Stop() })

	failing.results <- subsystems.DataSynchronizerResult{
		State:             interfaces.DataSourceStateInterrupted,
		UnexpectedFailure: true,
		Error: interfaces.DataSourceErrorInfo{
			Kind:       interfaces.DataSourceErrorKindErrorResponse,
			StatusCode: 401,
		},
	}

	system.Start(make(chan struct{}))

	require.True(t, failing.wasStarted(5*time.Second), "first synchronizer should start")
	assert.True(t, next.wasStarted(2*time.Second),
		"an unexpected failure should move on without waiting for the fallback condition")
}

// TestFDv2DoesNotReportOffWhileEverySynchronizerIsParked covers the single-synchronizer case,
// where a park leaves nothing running. The condition is transient, because the park expires, so
// the data system must not report a permanent state.
func TestFDv2DoesNotReportOffWhileEverySynchronizerIsParked(t *testing.T) {
	only := newFakeSynchronizer("only")

	system := makeFallbackTestFDv2(t, only)
	t.Cleanup(func() { _ = system.Stop() })

	only.results <- subsystems.DataSynchronizerResult{
		State:             interfaces.DataSourceStateInterrupted,
		UnexpectedFailure: true,
		Error: interfaces.DataSourceErrorInfo{
			Kind:       interfaces.DataSourceErrorKindErrorResponse,
			StatusCode: 401,
		},
	}

	system.Start(make(chan struct{}))
	require.True(t, only.wasStarted(5*time.Second), "the only synchronizer should start")

	assert.Never(t, func() bool {
		return system.DataSourceStatusProvider().GetStatus().State == interfaces.DataSourceStateOff
	}, time.Second, 20*time.Millisecond)
}

// If the loop finds that no synchronizer can ever start again, it must report Off with an error
// rather than stop with the status left at Interrupted (#548). The configured lists cannot reach
// this state, so the builder excludes its own slot and then fails, leaving a park that no
// eligibility check will wait for.
func TestFDv2ReportsOffWhenNoSynchronizerCanStart(t *testing.T) {
	var system *FDv2
	builder := func() (subsystems.DataSynchronizer, error) {
		system.synchronizers.slots[0].excluded = true
		return nil, errors.New("cannot build")
	}
	clientContext := &internal.ClientContextImpl{
		BasicClientContext: subsystems.BasicClientContext{
			SDKKey:  sharedtest.TestSDKKey,
			Logging: sharedtest.TestLoggingConfig(),
		},
	}
	system, err := NewFDv2(false, fixedConfig{
		Synchronizers: subsystems.SynchronizersConfiguration{
			SynchronizerBuilders: []func() (subsystems.DataSynchronizer, error){builder},
		},
	}, clientContext, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = system.Stop() })

	ready := make(chan struct{})
	system.Start(ready)

	require.Eventually(t, func() bool {
		return system.getStatus().State == interfaces.DataSourceStateOff
	}, 5*time.Second, 10*time.Millisecond, "the data source should report Off")
	status := system.getStatus()
	assert.Equal(t, interfaces.DataSourceErrorKindUnknown, status.LastError.Kind)
	assert.NotEmpty(t, status.LastError.Message)

	select {
	case <-ready:
	case <-time.After(time.Second):
		t.Fatal("the ready channel should close when the loop stops")
	}
}

// TestFDv2StartupFallsBackPastSilentSynchronizer exercises the whole synchronizer loop
// against the real fallback condition: the first synchronizer reports an unexpected failure
// and the second never reports anything, so reaching the third depends on the startup timer
// still being live after the park.
//
// This runs for longer than most unit tests because it waits out the real ten-second
// startup fallback window twice; the condition's timing is deliberately not stubbed so
// that the test guards the production values.
func TestFDv2StartupFallsBackPastSilentSynchronizer(t *testing.T) {
	failing := newFakeSynchronizer("failing")
	silent := newFakeSynchronizer("silent")
	healthy := newFakeSynchronizer("healthy")

	system := makeFallbackTestFDv2(t, failing, silent, healthy)
	t.Cleanup(func() { _ = system.Stop() })

	// Report an unexpected failure, which parks the first synchronizer.
	failing.results <- subsystems.DataSynchronizerResult{
		State:             interfaces.DataSourceStateInterrupted,
		UnexpectedFailure: true,
		Error: interfaces.DataSourceErrorInfo{
			Kind:       interfaces.DataSourceErrorKindErrorResponse,
			StatusCode: 401,
		},
	}

	system.Start(make(chan struct{}))

	require.True(t, failing.wasStarted(5*time.Second), "first synchronizer should start")
	require.True(t, silent.wasStarted(30*time.Second),
		"should move to the second synchronizer after the permanent failure")
	// The second synchronizer never reports, so only the startup fallback window can
	// advance the loop; the steady-state window is longer than a typical start-wait and
	// would leave the client without data.
	assert.True(t, healthy.wasStarted(30*time.Second),
		"should fall back past the silent synchronizer to the third")
}

func TestFDv2ReturnsToFDv2AfterFallbackTTLWithoutFDv1Fallback(t *testing.T) {
	primary := newScriptedSynchronizer("primary")
	system := makeSDKKeyTestFDv2(t, primary)
	system.defaultFDv1FallbackTTL = 200 * time.Millisecond
	system.Start(make(chan struct{}))

	// The primary synchronizer directs a fallback to FDv1, but no FDv1 fallback is configured.
	primary.requireRun(t) <- subsystems.DataSynchronizerResult{
		State:          interfaces.DataSourceStateInterrupted,
		Error:          interfaces.DataSourceErrorInfo{Kind: interfaces.DataSourceErrorKindErrorResponse, StatusCode: 503},
		FallbackToFDv1: true,
	}

	// The data system is interrupted and keeps the error of the directive.
	require.Eventually(t, func() bool {
		return system.DataSourceStatusProvider().GetStatus().LastError.StatusCode == 503
	}, time.Second, time.Millisecond)
	assert.Equal(t, interfaces.DataSourceStateInterrupted, system.DataSourceStatusProvider().GetStatus().State)

	// The primary synchronizer starts again after the TTL.
	primary.requireRun(t)
}

// The data system checks the TTL on its ten-second condition ticker, so this test takes about ten seconds.
func TestFDv2ReturnsToFDv2AfterFallbackTTLWhileFDv1FallbackRuns(t *testing.T) {
	primary := newScriptedSynchronizer("primary")
	fdv1 := newScriptedSynchronizer("fdv1")
	system := makeSDKKeyTestFDv2WithFDv1Fallback(t, fdv1, primary)
	system.defaultFDv1FallbackTTL = 200 * time.Millisecond
	system.Start(make(chan struct{}))

	// The primary synchronizer directs a fallback to FDv1, and the FDv1 synchronizer gets data.
	primary.requireRun(t) <- subsystems.DataSynchronizerResult{
		State:          interfaces.DataSourceStateInterrupted,
		FallbackToFDv1: true,
	}
	fdv1.requireRun(t) <- validResult

	// The primary synchronizer starts again after the TTL, on the next condition check.
	select {
	case <-primary.runs:
	case <-time.After(15 * time.Second):
		require.FailNow(t, "timed out waiting for the primary synchronizer to start again")
	}
}

func TestFDv2ParksSynchronizerThatReportsOff(t *testing.T) {
	primary := newScriptedSynchronizer("primary")
	system := makeSDKKeyTestFDv2(t, primary)
	system.Start(make(chan struct{}))

	// The only synchronizer reports Off with an error.
	primary.requireRun(t) <- subsystems.DataSynchronizerResult{
		State: interfaces.DataSourceStateOff,
		Error: interfaces.DataSourceErrorInfo{Kind: interfaces.DataSourceErrorKindUnknown, Message: "bad data"},
	}

	// The data system is interrupted with the error, and the synchronizer is parked.
	require.Eventually(t, func() bool {
		return system.DataSourceStatusProvider().GetStatus().LastError.Message == "bad data"
	}, time.Second, time.Millisecond)
	assert.Equal(t, interfaces.DataSourceStateInterrupted, system.DataSourceStatusProvider().GetStatus().State)
	primary.assertNoRun(t)
}

func TestFDv2ParksSynchronizerThatClosesItsResults(t *testing.T) {
	primary := newScriptedSynchronizer("primary")
	system := makeSDKKeyTestFDv2(t, primary)
	system.Start(make(chan struct{}))

	// The only synchronizer gets data, then closes its result channel on its own.
	results := primary.requireRun(t)
	results <- validResult
	require.True(t, system.DataSourceStatusProvider().WaitFor(interfaces.DataSourceStateValid, time.Second))
	close(results)

	// The data system is interrupted, and the synchronizer is parked, so it does not start again.
	require.Eventually(t, func() bool {
		return system.DataSourceStatusProvider().GetStatus().State == interfaces.DataSourceStateInterrupted
	}, time.Second, time.Millisecond)
	assert.Equal(t, interfaces.DataSourceErrorKindUnknown, system.DataSourceStatusProvider().GetStatus().LastError.Kind)
	primary.assertNoRun(t)
}

func TestFDv2StartingSynchronizerDoesNotChangeStateSince(t *testing.T) {
	primary := newScriptedSynchronizer("primary")
	secondary := newScriptedSynchronizer("secondary")
	system := makeSDKKeyTestFDv2(t, primary, secondary)
	system.Start(make(chan struct{}))

	// The primary synchronizer fails, so the data system is interrupted.
	primary.requireRun(t) <- unauthorizedResult
	require.Eventually(t, func() bool {
		return system.DataSourceStatusProvider().GetStatus().State == interfaces.DataSourceStateInterrupted
	}, time.Second, time.Millisecond)
	stateSince := system.DataSourceStatusProvider().GetStatus().StateSince

	// The secondary synchronizer starts after the failover delay.
	select {
	case <-secondary.runs:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "timed out waiting for the secondary synchronizer to start")
	}

	// The state did not change, so neither did the time it changed.
	assert.Equal(t, stateSince, system.DataSourceStatusProvider().GetStatus().StateSince)
}

// fallbackDirective returns a result that directs a fallback to FDv1.
func fallbackDirective(result subsystems.DataSynchronizerResult) subsystems.DataSynchronizerResult {
	result.FallbackToFDv1 = true
	return result
}

// A directive from the FDv1 fallback synchronizer itself must not restart it. The data system
// refreshes the fallback TTL instead and keeps consuming results from the same run.
func TestFDv2DoesNotRestartFDv1FallbackOnDirective(t *testing.T) {
	primary := newScriptedSynchronizer("primary")
	fdv1 := newScriptedSynchronizer("fdv1")
	system := makeSDKKeyTestFDv2WithFDv1Fallback(t, fdv1, primary)
	system.defaultFDv1FallbackTTL = 200 * time.Millisecond
	system.Start(make(chan struct{}))

	primary.requireRun(t) <- fallbackDirective(subsystems.DataSynchronizerResult{State: interfaces.DataSourceStateInterrupted})
	fdv1Run := fdv1.requireRun(t)

	// Wait past the first TTL. The ten-second condition ticker does not fire in this time, so the
	// fallback stays in effect.
	time.Sleep(300 * time.Millisecond)
	directiveSent := time.Now()
	fdv1Run <- fallbackDirective(validResult)
	assert.True(t, system.DataSourceStatusProvider().WaitFor(interfaces.DataSourceStateValid, time.Second))
	fdv1.assertNoRun(t)
	primary.assertNoRun(t)

	// The data system still consumes results from the same run.
	fdv1Run <- subsystems.DataSynchronizerResult{State: interfaces.DataSourceStateInterrupted}
	require.Eventually(t, func() bool {
		return system.DataSourceStatusProvider().GetStatus().State == interfaces.DataSourceStateInterrupted
	}, time.Second, time.Millisecond)

	require.NoError(t, system.Stop())
	// The jittered TTL is at least half of the default TTL.
	assert.False(t, system.synchronizers.fdv1FallbackUntil.Before(directiveSent.Add(100*time.Millisecond)),
		"the directive should refresh the fallback TTL")
}

// A directive with an unexpected failure from the FDv1 fallback synchronizer parks it. No other
// synchronizer starts, because the fallback is still in effect.
func TestFDv2ParksFDv1FallbackOnDirectiveWithUnexpectedFailure(t *testing.T) {
	primary := newScriptedSynchronizer("primary")
	fdv1 := newScriptedSynchronizer("fdv1")
	system := makeSDKKeyTestFDv2WithFDv1Fallback(t, fdv1, primary)
	system.Start(make(chan struct{}))

	primary.requireRun(t) <- fallbackDirective(subsystems.DataSynchronizerResult{State: interfaces.DataSourceStateInterrupted})
	fdv1.requireRun(t) <- fallbackDirective(unauthorizedResult)

	fdv1.assertNoRun(t)
	primary.assertNoRun(t)

	require.NoError(t, system.Stop())
	fdv1Slot := system.synchronizers.slots[len(system.synchronizers.slots)-1]
	require.True(t, fdv1Slot.isFDv1Fallback)
	assert.False(t, fdv1Slot.parkedUntil.IsZero(), "the FDv1 fallback synchronizer should be parked")
	assert.True(t, system.synchronizers.slots[0].excluded, "the fallback should still be in effect")
}

// A directive with an unexpected failure from an FDv2 synchronizer parks that synchronizer and
// starts the FDv1 fallback synchronizer.
func TestFDv2ParksFDv2SynchronizerOnDirectiveWithUnexpectedFailure(t *testing.T) {
	primary := newScriptedSynchronizer("primary")
	fdv1 := newScriptedSynchronizer("fdv1")
	system := makeSDKKeyTestFDv2WithFDv1Fallback(t, fdv1, primary)
	system.Start(make(chan struct{}))

	primary.requireRun(t) <- fallbackDirective(unauthorizedResult)
	fdv1.requireRun(t)

	require.NoError(t, system.Stop())
	assert.False(t, system.synchronizers.slots[0].parkedUntil.IsZero(), "the FDv2 synchronizer should be parked")
}

// After a key change, a directive with an unexpected failure does not park the FDv2 synchronizer.
// The failure can come from the old key.
func TestFDv2DoesNotParkFDv2SynchronizerOnDirectiveWithUnexpectedFailureAfterKeyChange(t *testing.T) {
	primary := newScriptedSynchronizer("primary")
	fdv1 := newScriptedSynchronizer("fdv1")
	system := makeSDKKeyTestFDv2WithFDv1Fallback(t, fdv1, primary)
	system.Start(make(chan struct{}))

	primaryRun := primary.requireRun(t)
	system.SDKKeyChanged()
	requireKeyChangeTaken(t, system)
	primaryRun <- fallbackDirective(unauthorizedResult)
	fdv1.requireRun(t)

	require.NoError(t, system.Stop())
	assert.True(t, system.synchronizers.slots[0].parkedUntil.IsZero(), "the FDv2 synchronizer should not be parked")
}

// fixedInitializer is a DataInitializer that returns the same result on each Fetch.
type fixedInitializer struct {
	basis    *subsystems.Basis
	fallback bool
	err      error
}

func (i *fixedInitializer) Name() string { return "fixed" }

func (i *fixedInitializer) Fetch(_ subsystems.DataSelector, _ context.Context) (*subsystems.Basis, bool, error) {
	return i.basis, i.fallback, i.err
}

// makeInitializerOnlyTestFDv2 makes a data system with the initializer, the FDv1 fallback
// synchronizer fdv1, and no FDv2 synchronizer.
func makeInitializerOnlyTestFDv2(
	t *testing.T,
	initializer subsystems.DataInitializer,
	fdv1 *scriptedSynchronizer,
) *FDv2 {
	t.Helper()
	clientContext := &internal.ClientContextImpl{
		BasicClientContext: subsystems.BasicClientContext{
			SDKKey:  sharedtest.TestSDKKey,
			Logging: sharedtest.TestLoggingConfig(),
		},
	}
	system, err := NewFDv2(false, fixedConfig{
		Initializers: []subsystems.DataInitializer{initializer},
		Synchronizers: subsystems.SynchronizersConfiguration{
			FDv1FallbackBuilder: func() (subsystems.DataSynchronizer, error) { return fdv1, nil },
		},
	}, clientContext, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = system.Stop() })
	return system
}

// A directive on an initializer payload does not start the FDv1 fallback when no FDv2
// synchronizer is configured. The payload is applied and the data system is ready.
func TestFDv2InitializerPayloadDirectiveWithoutSynchronizersDoesNotStartFDv1Fallback(t *testing.T) {
	fdv1 := newScriptedSynchronizer("fdv1")
	changeSet := makeFlagChangeSet(t, subsystems.IntentTransferFull, []string{"flag-key"})
	system := makeInitializerOnlyTestFDv2(t, &fixedInitializer{
		basis:    &subsystems.Basis{ChangeSet: changeSet},
		fallback: true,
	}, fdv1)
	ready := make(chan struct{})
	system.Start(ready)

	requireReady(t, ready)
	fdv1.assertNoRun(t)
	assert.Equal(t, interfaces.DataSourceStateValid, system.DataSourceStatusProvider().GetStatus().State)
	item, err := system.store.Get(datakinds.Features, "flag-key")
	require.NoError(t, err)
	assert.NotNil(t, item.Item)

	require.NoError(t, system.Stop())
	assert.True(t, system.synchronizers.fdv1FallbackUntil.IsZero(), "the FDv1 fallback should not be in effect")
}

// A directive on an initializer error does not start the FDv1 fallback when no FDv2
// synchronizer is configured. The data system is ready without data, as it is after any
// initializer failure with no synchronizer.
func TestFDv2InitializerErrorDirectiveWithoutSynchronizersDoesNotStartFDv1Fallback(t *testing.T) {
	fdv1 := newScriptedSynchronizer("fdv1")
	system := makeInitializerOnlyTestFDv2(t, &fixedInitializer{
		fallback: true,
		err:      errors.New("server error"),
	}, fdv1)
	ready := make(chan struct{})
	system.Start(ready)

	requireReady(t, ready)
	fdv1.assertNoRun(t)
	assert.Equal(t, interfaces.DataSourceStateInitializing, system.DataSourceStatusProvider().GetStatus().State)

	require.NoError(t, system.Stop())
	assert.True(t, system.synchronizers.fdv1FallbackUntil.IsZero(), "the FDv1 fallback should not be in effect")
}
