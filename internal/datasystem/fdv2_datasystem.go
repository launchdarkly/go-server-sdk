package datasystem

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/launchdarkly/go-sdk-common/v3/ldlog"
	"github.com/launchdarkly/go-sdk-common/v3/ldvalue"
	"github.com/launchdarkly/go-server-sdk/v7/interfaces"
	"github.com/launchdarkly/go-server-sdk/v7/internal"
	"github.com/launchdarkly/go-server-sdk/v7/internal/datastore"
	"github.com/launchdarkly/go-server-sdk/v7/internal/overrides"
	"github.com/launchdarkly/go-server-sdk/v7/subsystems"
	"github.com/launchdarkly/go-server-sdk/v7/subsystems/ldstoretypes"
)

var (
	_ subsystems.ReadOnlyStore     = (*Store)(nil)
	_ subsystems.ReadOnlyDataStore = (*Store)(nil)
)

type broadcasters struct {
	dataSourceStatus     *internal.Broadcaster[interfaces.DataSourceStatus]
	dataStoreStatus      *internal.Broadcaster[interfaces.DataStoreStatus]
	flagChangeEvent      *internal.Broadcaster[interfaces.FlagChangeEvent]
	changeSetBroadcaster *internal.Broadcaster[subsystems.ChangeSet]
}

// Close sends status to each data source status listener that has room for it, then closes every broadcaster.
func (b *broadcasters) Close(status interfaces.DataSourceStatus) {
	b.dataSourceStatus.CloseWith(status)
	b.dataStoreStatus.Close()
	b.flagChangeEvent.Close()
	b.changeSetBroadcaster.Close()
}

// FDv2 is an implementation of the DataSystem interface that uses the Flag Delivery V2 protocol for
// obtaining and keeping data up-to-date. Additionally, it operates with an optional persistent store
// in read-only or read/write mode.
type FDv2 struct {
	// Operates the in-memory and optional persistent store that backs data queries.
	store *Store

	// List of initializers that are capable of obtaining an initial payload of data.
	initializers []subsystems.DataInitializer

	// Synchronizers, including the FDv1 fallback synchronizer if one is configured. A
	// synchronizer that reports an unexpected failure is parked. On a fallback to FDv1, every
	// FDv2 synchronizer is excluded and the FDv1 fallback synchronizer becomes available.
	synchronizers *synchronizerList

	// Receives a signal when the SDK key changes. The synchronizer loop then unparks the
	// parked synchronizers. The buffer holds one signal, so a signal that arrives while the
	// loop is busy is not lost.
	sdkKeyChanged chan struct{}

	// Boolean used to track whether the datasystem was originally configured
	// with some sort of valid data source.
	//
	// We cannot check this at run time because synchronizers may be parked or excluded.
	configuredWithDataSources bool

	// Whether the SDK should make use of persistent store/initializers/synchronizers or not.
	disabled bool

	loggers ldlog.Loggers

	// Cancel and wg are used to track and stop the goroutines used by the system.
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// The SDK client, via MakeClient, expects to pass a channel down into a data source which will then be
	// closed when the source is considered to be ready or in a terminal state. This is what allows the initialization
	// timeout logic to work correctly and return early - otherwise, users would have to wait the full init timeout
	// before receiving a status update. The following are true:
	// 1. Initializers may close the channel (because an initializer's job is to initialize the SDK!)
	// 2. Synchronizers may close the channel (because an initializer might not be configured, or have failed)
	// To ensure the channel is closed only once, we use a sync.Once wrapping the close() call.
	readyOnce sync.Once

	// Set when a data source provides data that is applied to the store. This drives
	// InitializationSucceeded. Data already present in a persistent store does not set it.
	dataApplied internal.AtomicBoolean

	// These broadcasters are mainly to satisfy the existing SDK contract with users to provide status updates for
	// the data source, data store, and flag change events. These may be different in fdv2, but we attempt to implement
	// them for now.
	broadcasters *broadcasters

	// We hold a reference to the dataStoreStatusProvider because it's required for the public interface of the
	// SDK client.
	dataStoreStatusProvider interfaces.DataStoreStatusProvider

	dataSourceStatusProvider *dataStatusProvider

	environmentIDProvider *environmentIDProvider

	// Protects status.
	mu     sync.Mutex
	status interfaces.DataSourceStatus

	fallbackCond func(status interfaces.DataSourceStatus) bool
	recoveryCond func(status interfaces.DataSourceStatus) bool

	// The time the current synchronizer started. Only the goroutine that runs the synchronizers uses it.
	syncStartedAt time.Time

	// The default duration of a directed fallback to FDv1, before jitter.
	defaultFDv1FallbackTTL time.Duration

	// The following are non-nil only when an override source is configured. The layer holds
	// override entries. The overlay serves them in preference to the store's data at the
	// store read boundary. The source populates the layer at runtime. The override system is
	// deliberately outside the initializer/synchronizer pipeline and never affects data
	// availability, persistence, or the relay data destination.
	overrideLayer  *overrides.Layer
	overlay        *overrides.Overlay
	overrideSource subsystems.OverrideSource
}

// NewFDv2 creates a new instance of the FDv2 data system. The first argument indicates if the system is enabled or
// disabled.
func NewFDv2(disabled bool, cfgBuilder subsystems.ComponentConfigurer[subsystems.DataSystemConfiguration],
	clientContext *internal.ClientContextImpl,
	ldRelayWrapper func(subsystems.ReadOnlyDataStore, <-chan subsystems.ChangeSet),
) (*FDv2, error) {
	bcasters := &broadcasters{
		dataSourceStatus:     internal.NewBroadcaster[interfaces.DataSourceStatus](),
		dataStoreStatus:      internal.NewBroadcaster[interfaces.DataStoreStatus](),
		flagChangeEvent:      internal.NewBroadcaster[interfaces.FlagChangeEvent](),
		changeSetBroadcaster: internal.NewBroadcaster[subsystems.ChangeSet](),
	}

	store := NewStore(clientContext.GetLogging().Loggers, bcasters.flagChangeEvent, bcasters.changeSetBroadcaster)

	if ldRelayWrapper != nil {
		ldRelayWrapper(store, bcasters.changeSetBroadcaster.AddListener())
	}

	fdv2 := &FDv2{
		store:                    store,
		loggers:                  clientContext.GetLogging().Loggers,
		broadcasters:             bcasters,
		dataSourceStatusProvider: &dataStatusProvider{},
		environmentIDProvider:    &environmentIDProvider{},
		sdkKeyChanged:            make(chan struct{}, 1),
		defaultFDv1FallbackTTL:   defaultFDv1FallbackTTL,
	}

	// Unfortunate circular reference.
	fdv2.dataSourceStatusProvider.system = fdv2

	dataStoreUpdateSink := datastore.NewDataStoreUpdateSinkImpl(bcasters.dataStoreStatus)
	clientContextCopy := *clientContext
	clientContextCopy.DataStoreUpdateSink = dataStoreUpdateSink
	clientContextCopy.DataSourceStatusReporter = fdv2

	cfg, err := cfgBuilder.Build(clientContextCopy)
	if err != nil {
		return nil, err
	}

	fdv2.initializers = cfg.Initializers
	fdv2.synchronizers = newSynchronizerList(
		cfg.Synchronizers.SynchronizerBuilders, cfg.Synchronizers.FDv1FallbackBuilder)
	fdv2.disabled = disabled

	fdv2.fallbackCond = func(status interfaces.DataSourceStatus) bool {
		interruptedAtRuntime := status.State == interfaces.DataSourceStateInterrupted &&
			time.Since(status.StateSince) > 1*time.Minute
		// Startup is defined by whether any data has been applied, not by the status
		// value: a synchronizer that fails permanently reports Interrupted even when
		// no payload has ever arrived.
		cannotInitialize := !fdv2.dataApplied.Get() &&
			time.Since(status.StateSince) > 10*time.Second

		return interruptedAtRuntime || cannotInitialize
	}
	fdv2.recoveryCond = func(status interfaces.DataSourceStatus) bool {
		healthyForTooLong := status.State == interfaces.DataSourceStateValid &&
			time.Since(status.StateSince) > 5*time.Minute

		return healthyForTooLong
	}

	fdv2.configuredWithDataSources = len(fdv2.initializers) > 0 || len(cfg.Synchronizers.SynchronizerBuilders) > 0

	if cfg.OverrideSource != nil && !disabled {
		fdv2.overrideLayer = overrides.NewLayer()
		fdv2.overlay = overrides.NewOverlay(store, fdv2.overrideLayer)
		// A LaunchDarkly change must also notify the flags whose overrides depend on it.
		store.setExternalDependencies(fdv2.overrideLayer)
		fdv2.overrideSource = cfg.OverrideSource
	} else if cfg.OverrideSource != nil {
		fdv2.loggers.Warn("Offline mode is enabled; the override source is not started and no overrides are served")
	}

	if cfg.Store != nil && !disabled {
		// If there's a persistent Store, we should provide a status monitor and inform Store that it's present.
		fdv2.dataStoreStatusProvider = datastore.NewDataStoreStatusProviderImpl(cfg.Store, dataStoreUpdateSink)
		store.WithPersistence(cfg.Store, cfg.StoreMode, fdv2.dataStoreStatusProvider)
	} else {
		// If there's no persistent Store, we still need to satisfy the SDK's public interface of having
		// a data Store status provider. So we create one that just says "I don't know what's going on".
		fdv2.dataStoreStatusProvider = datastore.NewDataStoreStatusProviderImpl(noStatusMonitoring{}, dataStoreUpdateSink)
	}

	return fdv2, nil
}

type noStatusMonitoring struct{}

func (n noStatusMonitoring) IsStatusMonitoringEnabled() bool {
	return false
}

// Start starts the FDv2 data system. If not disabled, it will begin initializing via the configured
// initializers, and then start the primary synchronizer.
func (f *FDv2) Start(closeWhenReady chan struct{}) {
	if f.disabled {
		f.loggers.Infof("Data system is disabled, SDK will return application-defined default values")
		close(closeWhenReady)
		return
	}
	if f.overrideSource != nil {
		// The source is started before the run loop so that a source that loads
		// synchronously has its overrides in place before the client begins evaluating.
		sink := overrides.NewSink(f.overrideLayer, f.store,
			func(flagKey string) {
				f.broadcasters.flagChangeEvent.Broadcast(interfaces.FlagChangeEvent{Key: flagKey})
			},
			f.broadcasters.flagChangeEvent.HasListeners,
			f.loggers)
		f.overrideSource.Start(sink)
	}
	ctx, cancel := context.WithCancel(context.Background())
	f.cancel = cancel
	f.launchTask(func() {
		f.run(ctx, closeWhenReady)
	})
}

func (f *FDv2) launchTask(task func()) {
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		task()
	}()
}

func (f *FDv2) run(ctx context.Context, closeWhenReady chan struct{}) {
	f.UpdateStatus(interfaces.DataSourceStateInitializing, interfaces.DataSourceErrorInfo{})

	fallback, errorInfo := f.runInitializers(ctx, closeWhenReady)
	switch {
	case fallback && !f.synchronizers.hasFDv2Synchronizers():
		// The FDv1 fallback replaces the FDv2 synchronizers for a time. With no FDv2 synchronizer, the
		// data system ignores the directive and continues as if no synchronizer is configured.
		f.loggers.Warn("Initializer requested FDv1 fallback, but no FDv2 synchronizer is configured; not falling back")
	case fallback:
		ttl := jittered(f.defaultFDv1FallbackTTL)
		if f.synchronizers.hasFDv1Fallback() {
			f.loggers.Warnf("Falling back to FDv1 protocol, retrying the configured synchronizers in %s", ttl)
		} else {
			f.loggers.Warnf(
				"Initializer requested FDv1 fallback but none configured, retrying the configured synchronizers in %s", ttl)
			f.UpdateStatus(interfaces.DataSourceStateInterrupted, errorInfo)
		}
		// Exclude every FDv2 synchronizer and make the FDv1 fallback synchronizer available, if there is one.
		f.synchronizers.fallBackToFDv1(ttl)
	}

	if f.configuredWithDataSources && f.dataStoreStatusProvider.IsStatusMonitoringEnabled() {
		f.launchTask(func() {
			f.runPersistentStoreOutageRecovery(ctx, f.dataStoreStatusProvider.AddStatusListener())
		})
	}

	f.runSynchronizers(ctx, closeWhenReady)
}

func (f *FDv2) runPersistentStoreOutageRecovery(ctx context.Context, statuses <-chan interfaces.DataStoreStatus) {
	for {
		select {
		case newStoreStatus := <-statuses:
			if newStoreStatus.Available {
				// The Store has just transitioned from unavailable to available
				if newStoreStatus.NeedsRefresh {
					f.loggers.Warn("Reinitializing data Store from in-memory cache after after data Store outage")
					if err := f.store.Commit(); err != nil {
						f.loggers.Error("Failed to reinitialize data Store: %v", err)
					}
				}
			}
		case <-ctx.Done():
			return
		}
	}
}

// runInitializers runs each configured initializer in order, stopping early when one provides a
// basis with a selector, the context is cancelled, or an initializer signals a fallback to FDv1.
// A basis without a selector is applied to the store and the loop continues to the next
// initializer.
//
// Once all initializers have run, initialization is complete if any initializer's data was
// applied to the store, even if that data had no selector. A basis that carries no data, or data
// that cannot be applied, does not count; the synchronizers then decide readiness.
//
// fallbackToFDv1 is true when an initializer asked the SDK to switch to FDv1. If the fallback is
// signalled alongside a basis, that basis is applied before returning, so evaluations can serve
// the server-provided data while the FDv1 synchronizer spins up. If any initializer's data was
// applied by then, initialization is complete before returning.
//
// errorInfo describes the underlying error for status reporting when no FDv1 fallback is
// configured. It is empty when the fallback accompanied a successful response.
func (f *FDv2) runInitializers(
	ctx context.Context, closeWhenReady chan struct{},
) (fallbackToFDv1 bool, errorInfo interfaces.DataSourceErrorInfo) {
	// Name of the last initializer whose data was applied to the store.
	appliedFrom := ""
	for _, initializer := range f.initializers {
		f.loggers.Infof("Attempting to initialize via %s", initializer.Name())
		basis, fallback, err := initializer.Fetch(f.store, ctx)
		if errors.Is(err, context.Canceled) {
			return false, interfaces.DataSourceErrorInfo{}
		}
		if fallback {
			if err != nil {
				f.loggers.Warnf("Initializer %s requested fallback to FDv1 protocol: %v", initializer.Name(), err)
				errorInfo = interfaces.DataSourceErrorInfo{
					Kind:    interfaces.DataSourceErrorKindUnknown,
					Message: err.Error(),
					Time:    time.Now(),
				}
			} else {
				f.loggers.Warnf("Initializer %s requested fallback to FDv1 protocol", initializer.Name())
			}
			if basis != nil && f.applyBasis(*basis, initializer.Name()) {
				appliedFrom = initializer.Name()
			}
			if appliedFrom != "" {
				f.loggers.Infof("Initialized via %s before falling back to FDv1", appliedFrom)
				f.completeInitialization(closeWhenReady)
			}
			return true, errorInfo
		}
		if err != nil {
			f.loggers.Warnf("Initializer %s failed: %v", initializer.Name(), err)
			continue
		}
		if !f.applyBasis(*basis, initializer.Name()) {
			continue
		}
		appliedFrom = initializer.Name()
		if basis.ChangeSet.Selector().IsDefined() {
			f.loggers.Infof("Initialized via %s", initializer.Name())
			f.completeInitialization(closeWhenReady)
			return false, interfaces.DataSourceErrorInfo{}
		}
	}
	if appliedFrom != "" {
		f.loggers.Infof("Initialized via %s; the data has no selector", appliedFrom)
		f.completeInitialization(closeWhenReady)
	}
	return false, interfaces.DataSourceErrorInfo{}
}

// applyBasis applies an initializer's basis to the store. It reports whether the store received
// data. A basis with no data, or with data that cannot be applied, is reported as false.
func (f *FDv2) applyBasis(basis subsystems.Basis, initializerName string) bool {
	f.environmentIDProvider.SetEnvironmentID(basis.EnvironmentID)
	if !f.store.Apply(basis.ChangeSet, basis.Persist) {
		f.loggers.Warnf("Initializer %s returned no usable data", initializerName)
		return false
	}
	f.dataApplied.Set(true)
	return true
}

// completeInitialization marks initialization as complete from the initializer phase. The status
// update comes before the readiness signal, so a caller that wakes on the signal observes the
// valid status.
func (f *FDv2) completeInitialization(closeWhenReady chan struct{}) {
	f.UpdateStatus(interfaces.DataSourceStateValid, interfaces.DataSourceErrorInfo{})
	f.readyOnce.Do(func() {
		close(closeWhenReady)
	})
}

func (f *FDv2) runSynchronizers(ctx context.Context, closeWhenReady chan struct{}) {
	// If no synchronizer can become available, close ready channel and return
	now := time.Now()
	_, pending := f.synchronizers.earliestUnparkAt(now)
	if f.synchronizers.eligibleCountAt(now) == 0 && !pending {
		f.readyOnce.Do(func() {
			close(closeWhenReady)
		})
		return
	}

	f.launchTask(func() {
		// Ensure we stop waiting for initialization if we exit, even if initialization fails
		defer f.readyOnce.Do(func() {
			close(closeWhenReady)
		})

		f.synchronizers.next()
		for {
			// Nothing is eligible. Wait for the soonest unpark or fallback end, then start the preferred slot.
			// Read the clock once for both checks. Otherwise a slot that unparks between them is
			// neither eligible nor pending, and the loop would end while it could still run.
			now := time.Now()
			if f.synchronizers.eligibleCountAt(now) == 0 {
				unpark, pending := f.synchronizers.earliestUnparkAt(now)
				if !pending {
					// No slot can become eligible again. Report Off with an error, so that the
					// application can detect that no synchronizer will run.
					f.loggers.Error("No synchronizer can be started; the data source has stopped")
					f.UpdateStatus(interfaces.DataSourceStateOff, interfaces.DataSourceErrorInfo{
						Kind:    interfaces.DataSourceErrorKindUnknown,
						Message: "no synchronizer can be started",
						Time:    time.Now(),
					})
					return
				}
				delay := unpark.Sub(now)
				f.loggers.Warnf("All synchronizers are backing off, the next attempt is in %s", delay)
				select {
				case <-ctx.Done():
					return
				case <-f.sdkKeyChanged:
					// An SDK key change can make the parked synchronizers usable again. Only the
					// Relay Proxy changes the key, with LDClient.LDRelayApplySDKKey.
					f.loggers.Info("SDK key changed, re-enabling synchronizers")
					f.synchronizers.unparkAll()
				case <-time.After(delay):
				}
				if f.synchronizers.maybeEndFDv1Fallback() {
					f.loggers.Info("FDv1 fallback ended, returning to the configured synchronizers")
				}
				f.synchronizers.reset()
				f.synchronizers.next()
				continue
			}

			// Build synchronizer
			sync, err := f.synchronizers.build()
			if err != nil {
				delay := f.synchronizers.parkCurrent()
				f.loggers.Errorf("Failed to build synchronizer at index %d, backing off for %s: %v",
					f.synchronizers.currentIndex(), delay, err)
				if !f.waitFailoverDelay(ctx) {
					return
				}
				f.synchronizers.next()
				continue
			}

			f.loggers.Infof("Synchronizer at index %d (%s) is starting", f.synchronizers.currentIndex(), sync.Name())
			f.syncStartedAt = time.Now()
			resultChan := sync.Sync(f.store)
			action, err := f.consumeSynchronizerResults(ctx, resultChan, closeWhenReady)

			if err := sync.Close(); err != nil {
				f.loggers.Errorf("Synchronizer %s failed to close: %v", sync.Name(), err)
			}

			if errors.Is(err, context.Canceled) {
				return
			}

			// Handle action based on conditions
			switch action {
			case syncFDv1:
				ttl := jittered(f.defaultFDv1FallbackTTL)
				if f.synchronizers.hasFDv1Fallback() {
					f.loggers.Warnf("Falling back to FDv1 protocol, retrying the configured synchronizers in %s", ttl)
				} else {
					f.loggers.Warnf(
						"Synchronizer requested FDv1 fallback but none configured, retrying the configured synchronizers in %s",
						ttl)
					f.UpdateStatus(interfaces.DataSourceStateInterrupted, f.getStatus().LastError)
				}
				// Exclude every FDv2 synchronizer and make the FDv1 fallback synchronizer available, if there is one.
				f.synchronizers.fallBackToFDv1(ttl)
				f.synchronizers.next()
				continue
			case syncPark:
				delay := f.synchronizers.parkCurrent()
				f.loggers.Warnf("Synchronizer %s is backing off for %s after an unexpected error (%s)",
					sync.Name(), delay, f.getStatus().LastError)
				// Always wait a minimal amount after parking before starting anything else.
				if !f.waitFailoverDelay(ctx) {
					return
				}
				f.synchronizers.next()
				continue
			case syncRestart:
				// The synchronizer failed after an SDK key change. Like a recovery, return to the
				// first eligible synchronizer, which uses the new key.
				f.loggers.Infof("Synchronizer %s failed after the SDK key changed, returning to first synchronizer",
					sync.Name())
				f.synchronizers.reset()
				f.synchronizers.next()
			case syncRecover:
				// Recovery: return to the first available synchronizer
				f.loggers.Info("Recovery condition met, returning to first synchronizer")
				f.synchronizers.reset()
				f.synchronizers.next()
			case syncFDv1FallbackEnded:
				f.loggers.Info("FDv1 fallback ended, returning to the configured synchronizers")
				f.synchronizers.reset()
				f.synchronizers.next()
			case syncFallback:
				// Fallback: move to the next available synchronizer
				f.loggers.Info("Fallback condition met, trying next synchronizer")
				f.synchronizers.next()
			}

			// Check for cancellation before next iteration
			select {
			case <-ctx.Done():
				return
			default:
			}
		}
	})
}

type syncAction int

const (
	syncNone syncAction = iota
	syncFallback
	syncRecover
	syncPark
	syncFDv1
	syncRestart
	syncFDv1FallbackEnded
)

// conditionAction returns the action the configured conditions call for, or syncNone. Recovery
// is checked first, so it takes precedence when both conditions hold.
func (f *FDv2) conditionAction(status interfaces.DataSourceStatus) syncAction {
	// The conditions measure from the later of the last state change and the start of the current synchronizer.
	if f.syncStartedAt.After(status.StateSince) {
		status.StateSince = f.syncStartedAt
	}
	if !f.synchronizers.isCurrentFirstEligible() && f.recoveryCond(status) {
		f.loggers.Debugf("Recovery condition met")
		return syncRecover
	}
	if f.fallbackCond(status) {
		f.loggers.Debugf("Fallback condition met")
		return syncFallback
	}
	return syncNone
}

// waitFailoverDelay waits a short, jittered delay after a park. It returns false if ctx ends first.
func (f *FDv2) waitFailoverDelay(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(f.synchronizers.failoverDelay()):
		return true
	}
}

func (f *FDv2) consumeSynchronizerResults(
	ctx context.Context,
	resultChan <-chan subsystems.DataSynchronizerResult,
	closeWhenReady chan<- struct{},
) (action syncAction, err error) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	// True if the SDK key changed while this synchronizer ran.
	keyChanged := false

	for {
		select {
		case <-ctx.Done():
			return syncFallback, ctx.Err()
		case <-f.sdkKeyChanged:
			// The current synchronizer keeps running. The unparked synchronizers become
			// available for fallback and recovery.
			f.loggers.Info("SDK key changed, re-enabling synchronizers")
			f.synchronizers.unparkAll()
			keyChanged = true
		case result, ok := <-resultChan:
			if !ok {
				// The synchronizer closed its result channel on its own. Treat it as an unexpected failure.
				f.UpdateStatus(interfaces.DataSourceStateInterrupted, interfaces.DataSourceErrorInfo{
					Kind:    interfaces.DataSourceErrorKindUnknown,
					Message: "synchronizer closed its result channel",
					Time:    time.Now(),
				})
				if keyChanged {
					return syncRestart, nil
				}
				return syncPark, nil
			}

			if result.EnvironmentID.IsDefined() {
				f.environmentIDProvider.SetEnvironmentID(result.EnvironmentID)
			}

			if result.ResetThresholdMet {
				f.synchronizers.resetCurrentBackoff()
			}

			switch result.State {
			case interfaces.DataSourceStateValid:
				applied := result.ChangeSet != nil && f.store.Apply(*result.ChangeSet, true)
				if applied {
					f.dataApplied.Set(true)
				}

				// Report the valid state before the readiness signal. A caller that wakes on
				// the signal must observe the updated status.
				f.UpdateStatus(result.State, result.Error)

				if applied && result.ChangeSet.IntentCode() == subsystems.IntentTransferFull {
					f.readyOnce.Do(func() {
						close(closeWhenReady)
					})
				}
			case interfaces.DataSourceStateInterrupted:
				f.UpdateStatus(result.State, result.Error)
			case interfaces.DataSourceStateOff:
				// A synchronizer must not report Off. Treat it as an unexpected failure.
				f.UpdateStatus(interfaces.DataSourceStateInterrupted, result.Error)
				result.UnexpectedFailure = true
			}

			// A directive to fall back to FDv1 can come with a Valid or Interrupted result. The
			// branches above already applied any ChangeSet and updated the status.
			if result.FallbackToFDv1 {
				if f.synchronizers.isCurrentFDv1Fallback() {
					// The FDv1 fallback synchronizer is already running. Do not restart it.
					// Refresh the fallback TTL instead.
					ttl := jittered(f.defaultFDv1FallbackTTL)
					f.synchronizers.extendFDv1Fallback(ttl)
					f.loggers.Debugf("FDv1 fallback requested again, retrying the configured synchronizers in %s", ttl)
					if !result.UnexpectedFailure {
						continue
					}
					// An unexpected failure parks the FDv1 fallback synchronizer, as below.
				} else {
					// An unexpected failure parks the FDv2 synchronizer before the fallback starts.
					// After a key change, do not hold the failure against the synchronizer.
					// fallBackToFDv1 clears the current slot, so park the slot here.
					if result.UnexpectedFailure && !keyChanged {
						delay := f.synchronizers.parkCurrent()
						f.loggers.Warnf("Synchronizer at index %d is backing off for %s after an unexpected error (%s)",
							f.synchronizers.currentIndex(), delay, f.getStatus().LastError)
					}
					return syncFDv1, nil
				}
			}

			// An unexpected failure moves the data system on at once, without a fallback condition.
			if result.UnexpectedFailure {
				if keyChanged {
					// The key changed after this synchronizer started, so return to the first one instead of parking.
					return syncRestart, nil
				}
				return syncPark, nil
			}
		case <-ticker.C:
			if f.synchronizers.maybeEndFDv1Fallback() {
				return syncFDv1FallbackEnded, nil
			}

			// If there's only one available synchronizer, don't check conditions
			if f.synchronizers.eligibleCount() == 1 {
				continue
			}

			status := f.getStatus()
			f.loggers.Debugf("Data source status used to evaluate condition: %s", status.String())

			if action := f.conditionAction(status); action != syncNone {
				return action, nil
			}

			f.loggers.Debugf("No condition met, continue with current synchronizer")
		}
	}
}

// SDKKeyChanged tells the data system that the SDK key has changed.
//
// An unexpected failure, such as a 401 response, might be due to the SDK key.
// This method signals that the key changed, so that synchronizers in an extended backoff
// regime can unpark and be used again. If no synchronizer is running, the data system
// starts the first available synchronizer. A running synchronizer is not interrupted.
//
// SDKKeyChanged is safe to call from any goroutine. It does not block.
func (f *FDv2) SDKKeyChanged() {
	select {
	case f.sdkKeyChanged <- struct{}{}:
	default:
		// A signal is already pending. One signal is sufficient.
	}
}

// Stop shuts down the data system. It will close any active synchronizers. If initialization is in progress,
// it will cancel the process gracefully.
func (f *FDv2) Stop() error {
	if f.overrideSource != nil {
		_ = f.overrideSource.Close()
	}
	if f.cancel != nil {
		f.cancel()
	}
	f.wg.Wait()
	status, _ := f.maybeUpdateStatus(interfaces.DataSourceStateOff, interfaces.DataSourceErrorInfo{})
	_ = f.store.Close()
	f.broadcasters.Close(status)

	return nil
}

//nolint:revive // DataSystem method.
func (f *FDv2) Store() subsystems.ReadOnlyStore {
	if f.overlay != nil {
		return f.overlay
	}
	return f.store
}

// OverrideSourceConfigured reports whether the data system was built with an override source.
// The value is fixed at construction.
func (f *FDv2) OverrideSourceConfigured() bool {
	return f.overrideSource != nil
}

// OverrideItems returns the entries of the given kind that the override layer holds, without
// LaunchDarkly data. It returns nil when no override source is configured.
func (f *FDv2) OverrideItems(kind ldstoretypes.DataKind) []ldstoretypes.KeyedItemDescriptor {
	if f.overrideLayer == nil {
		return nil
	}
	entries := f.overrideLayer.All(kind)
	items := make([]ldstoretypes.KeyedItemDescriptor, 0, len(entries))
	for key, item := range entries {
		items = append(items, ldstoretypes.KeyedItemDescriptor{Key: key, Item: item})
	}
	return items
}

// OverrideItem returns the entry of the given kind and key that the override layer holds, without
// LaunchDarkly data. It reports false when the layer does not hold the key or when no override
// source is configured.
func (f *FDv2) OverrideItem(kind ldstoretypes.DataKind, key string) (ldstoretypes.ItemDescriptor, bool) {
	if f.overrideLayer == nil {
		return ldstoretypes.ItemDescriptor{}, false
	}
	return f.overrideLayer.Get(kind, key)
}

//nolint:revive // DataSystem method.
func (f *FDv2) DataAvailability() DataAvailability {
	if f.store.Selector().IsDefined() {
		return Refreshed
	}

	if !f.configuredWithDataSources || f.store.IsInitialized() {
		return Cached
	}

	return Defaults
}

//nolint:revive // DataSystem method.
func (f *FDv2) InitializationSucceeded() bool {
	// Initialization requires that a data source provided data that was applied to the store.
	// Data already present in a persistent store does not count: a store is not a data source.
	// That data still counts as available for evaluations and for DataAvailability.
	// A configuration with no data sources cannot receive data, so it is successful as-is.
	if !f.configuredWithDataSources {
		return true
	}
	return f.dataApplied.Get()
}

//nolint:revive // DataSystem method.
func (f *FDv2) DataSourceStatusProvider() interfaces.DataSourceStatusProvider {
	return f.dataSourceStatusProvider
}

//nolint:revive // DataSystem method.
func (f *FDv2) DataStoreStatusProvider() interfaces.DataStoreStatusProvider {
	return f.dataStoreStatusProvider
}

//nolint:revive // DataSystem method.
func (f *FDv2) EnvironmentIDProvider() internal.EnvironmentIDProvider {
	return f.environmentIDProvider
}

//nolint:revive // DataSystem method.
func (f *FDv2) FlagChangeEventBroadcaster() *internal.Broadcaster[interfaces.FlagChangeEvent] {
	return f.broadcasters.flagChangeEvent
}

//nolint:revive // DataSystem method.
func (f *FDv2) Offline() bool {
	return f.disabled
}

//nolint:revive // DataSourceStatusReporter method.
func (f *FDv2) UpdateStatus(state interfaces.DataSourceState, err interfaces.DataSourceErrorInfo) {
	if status, changed := f.maybeUpdateStatus(state, err); changed {
		f.broadcasters.dataSourceStatus.Broadcast(status)
	}
}

func (f *FDv2) maybeUpdateStatus(
	state interfaces.DataSourceState, err interfaces.DataSourceErrorInfo,
) (interfaces.DataSourceStatus, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()

	changed := false
	if state != f.status.State {
		f.status.State = state
		f.status.StateSince = time.Now()
		changed = true
	}

	if err != f.status.LastError {
		f.status.LastError = err
		changed = true
	}

	return f.status, changed
}

func (f *FDv2) getStatus() interfaces.DataSourceStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status
}

type dataStatusProvider struct {
	system *FDv2
}

func (d *dataStatusProvider) GetStatus() interfaces.DataSourceStatus {
	return d.system.getStatus()
}

func (d *dataStatusProvider) AddStatusListener() <-chan interfaces.DataSourceStatus {
	return d.system.broadcasters.dataSourceStatus.AddListener()
}

func (d *dataStatusProvider) RemoveStatusListener(listener <-chan interfaces.DataSourceStatus) {
	d.system.broadcasters.dataSourceStatus.RemoveListener(listener)
}

func (d *dataStatusProvider) WaitFor(desiredState interfaces.DataSourceState, timeout time.Duration) bool {
	ch := d.AddStatusListener()
	defer d.RemoveStatusListener(ch)

	switch d.system.getStatus().State {
	case desiredState:
		return true
	case interfaces.DataSourceStateOff:
		return false
	}

	deadline := time.After(timeout)

	for {
		select {
		case status, ok := <-ch:
			if !ok {
				return false
			}
			if status.State == desiredState {
				return true
			}
		case <-deadline:
			return false
		}
	}
}

var _ interfaces.DataSourceStatusProvider = (*dataStatusProvider)(nil)

type environmentIDProvider struct {
	environmentID internal.EnvironmentIDHolder
}

func (e *environmentIDProvider) GetEnvironmentID() ldvalue.OptionalString {
	return e.environmentID.Get()
}

func (e *environmentIDProvider) SetEnvironmentID(environmentID ldvalue.OptionalString) {
	e.environmentID.Set(environmentID)
}

var _ internal.EnvironmentIDProvider = (*environmentIDProvider)(nil)
