package datasystem

import (
	"bytes"
	"slices"
	"sync"

	"github.com/launchdarkly/go-server-sdk/v7/internal"
	"github.com/launchdarkly/go-server-sdk/v7/internal/datakinds"
	"github.com/launchdarkly/go-server-sdk/v7/internal/datastore"
	"github.com/launchdarkly/go-server-sdk/v7/internal/toposort"

	"github.com/launchdarkly/go-server-sdk/v7/internal/memorystorev2"

	"github.com/launchdarkly/go-sdk-common/v3/ldlog"
	"github.com/launchdarkly/go-server-sdk/v7/interfaces"
	"github.com/launchdarkly/go-server-sdk/v7/subsystems"
	"github.com/launchdarkly/go-server-sdk/v7/subsystems/ldstoretypes"
)

// Store is a dual-mode persistent/in-memory store that serves requests for data from the evaluation
// algorithm.
//
// At any given moment one of two stores is active: in-memory, or persistent. This doesn't preclude a caller
// from holding on to a reference to the persistent store even when we swap to the in-memory store.
//
// Once the in-memory store has data (either from initializers or a synchronizer), the persistent
// store is no longer read from. From that point forward, calls to Get will serve data from the memory
// store.
//
// One motivation behind using persistent stores is to offer a way to immediately start evaluating
// flags before a connection is made to LD (or even in the moment before an initializer has run).
//
// The persistent store has TTL caching logic which can result in inconsistent/stale date being returned. Therefore,
// once we have fresh data from LD, we don't want to use the persistent store for reads any longer.
//
// One complication is that persistent stores have historically operated in multiple regimes. The first, "daemon mode",
// is when the SDK is effectively using the store in read-only mode, with the store being populated by Relay
// or another SDK.
//
// The second is normal persistent store mode, where it is both read and written to. In the FDv2 system, we explicitly
// differentiate these cases using a read/read-write mode switch. In all cases, the in-memory store is used once it
// has data available, although in read-write mode the persistent store may still be written to when data updates
// arrive, even though the memory store is serving reads.
//
// This contrasts from FDv1 where even if data from LD is available, that data may fall out of memory due to the
// persistent store's caching logic ("sparse mode", when the TTL is non-infinite). This was because the SDK's main Store
// implementation was a wrapper around the persistent store, rather than entirely independent.
//
// We have found the previous behavior to almost always be undesirable for users. By keeping the persistent and memory
// stores distinct, it should be much clearer where exactly data is coming from and the behavior should be more
// predictable at runtime.
type Store struct {
	// Source of truth for flag evals (before initialization), or permanently if there are
	// no initializers/synchronizers configured. Optional; if not defined, only memoryStore is used.
	persistentStore *persistentStore

	// Source of truth for flag evaluations (once initialized). Before initialization,
	// the persistentStore may be used if configured.
	memoryStore *memorystorev2.Store

	// Used to track dependencies between items in the store. This helps ensure
	// we trigger the correct flag change notifications.
	dependencyTracker *toposort.DependencyTracker

	// Dependencies of definitions the store does not hold. The override layer supplies its
	// entries' dependencies, so that a change to a LaunchDarkly item also notifies the overridden
	// flags that reference it. Nil when no override source is configured.
	externalDependencies externalDependencySource

	// Broadcaster for flag change events.
	flagChangeEvent *internal.Broadcaster[interfaces.FlagChangeEvent]

	// Broadcaster for changesets being applied to this store. These events will
	// fire after the changes have been applied to the in memory and persistence
	// stores, if configured.
	changeSetBroadcaster *internal.Broadcaster[subsystems.ChangeSet]

	// True if the data in the memory store may be persisted to the persistent store.
	//
	// This may be false if an initializer/synchronizer has received data that shouldn't propagate memory to the
	// persistent store, such as another database or untrusted file.
	//
	// Generally only LD data sources should request data persistence.
	persist bool

	// Points to the active store. Swapped upon initialization.
	active subsystems.ReadOnlyStore

	// Identifies the current data.
	selector subsystems.Selector

	// If the configured persistent store carries an in-process cache, this lets
	// us tell it to drop that cache once the in-memory store becomes the source
	// of truth. nil if the persistent store is not a wrapper with a cache, or if
	// no persistent store is configured.
	cacheDropper interface{ DropCache() }

	// applyMu makes Apply calls sequential. Apply holds applyMu across the state
	// mutation and the broadcasts that follow, so concurrent Apply calls deliver
	// their events in changeset order. Readers do not take applyMu, so a listener
	// can read from the store while a broadcast is in progress.
	applyMu sync.Mutex

	// mu guards the store state. applyChangeSet sends no flag change or changeset
	// events. Apply sends them after applyChangeSet releases mu.
	mu sync.RWMutex

	loggers ldlog.Loggers
}

type persistentStore struct {
	// Contains the actual store implementation.
	impl subsystems.DataStore
	// The persistentStore is read-only, or read-write. In read-only mode, the store
	// is *never* written to, and only read before the in-memory store is initialized.
	// This is equivalent to the concept of "daemon mode".
	//
	// In read-write mode, data from initializers/synchronizers is written to the store
	// as it is received. This is equivalent to the normal "persistent store" configuration
	// that an SDK can use to collaborate with zero or more other SDKs with a (possibly shared) database.
	mode subsystems.DataStoreMode
	// This exists as a quirk of the DataSourceUpdateSink interface, which store implements. The DataSourceUpdateSink
	// has a method to return a DataStoreStatusProvider so that a DataSource can monitor the state of the store. This
	// was originally used in fdv1 to know when the store went offline/online, so that data could be committed back
	// to the store when it came back online. In fdv2 system, this is handled by the FDv2 struct itself, so the
	// data source doesn't need any knowledge of it. We can delete this piece of infrastructure when we no longer
	// need to support fdv1 (or we could refactor the fdv2 data sources to use a different set of interfaces that don't
	// require this.)
	statusProvider interfaces.DataStoreStatusProvider
}

func (p *persistentStore) writable() bool {
	return p != nil && p.mode == subsystems.DataStoreModeReadWrite
}

// externalDependencySource knows dependency edges that live outside the LaunchDarkly data, such
// as those of the override layer's entries. Given an item, it adds the item and everything that
// depends on it through those edges.
type externalDependencySource interface {
	AddAffectedItems(itemsOut toposort.Neighbors, item toposort.Vertex)
}

// NewStore creates a new store. If a persistent store needs to be configured, call WithPersistence before any other
// method is called.
func NewStore(
	loggers ldlog.Loggers,
	flagChangeEvent *internal.Broadcaster[interfaces.FlagChangeEvent],
	changeSet *internal.Broadcaster[subsystems.ChangeSet],
) *Store {
	s := &Store{
		persistentStore:      nil,
		memoryStore:          memorystorev2.New(loggers),
		dependencyTracker:    toposort.NewDependencyTracker(),
		flagChangeEvent:      flagChangeEvent,
		changeSetBroadcaster: changeSet,
		loggers:              loggers,
		selector:             subsystems.NoSelector(),
		persist:              false,
	}
	s.active = s.memoryStore
	return s
}

// WithPersistence exists to accommodate the SDK's configuration builders. We need a ClientContext
// before we can call Build to actually get the persistent store. That ClientContext requires the
// DataDestination, which is what this store struct implements. Therefore, the call to NewStore and
// WithPersistence need to be separate.
func (s *Store) WithPersistence(persistent subsystems.DataStore, mode subsystems.DataStoreMode,
	statusProvider interfaces.DataStoreStatusProvider,
) *Store {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.persistentStore = &persistentStore{
		impl:           persistent,
		mode:           mode,
		statusProvider: statusProvider,
	}
	if dropper, ok := persistent.(interface{ DropCache() }); ok {
		s.cacheDropper = dropper
	}
	if sink, ok := persistent.(interface {
		SetCacheExporter(datastore.CacheExporter)
	}); ok {
		sink.SetCacheExporter(s)
	}

	s.active = s.persistentStore.impl
	return s
}

// Selector returns the current selector.
func (s *Store) Selector() subsystems.Selector {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.selector
}

// Close closes the store. If there is a persistent store configured, it will be closed.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.persistentStore != nil {
		return s.persistentStore.impl.Close()
	}
	return nil
}

// Apply applies a changeset to the store. It reports whether the store received data. It reports
// false when the changeset carries no data, or when the data is malformed. A malformed changeset is
// logged and not applied.
func (s *Store) Apply(changeSet subsystems.ChangeSet, persist bool) bool {
	collections, err := changeSet.Collections()
	if err != nil {
		s.loggers.Errorf("store: couldn't set basis due to malformed data: %v", err)
		return false
	}

	s.applyMu.Lock()
	defer s.applyMu.Unlock()

	affectedItems, applied := s.applyChangeSet(changeSet, collections, persist)
	if !applied {
		return false
	}

	// The broadcasts run after the write lock is released. A send can block until a
	// listener reads from its channel, and a listener can call back into the store.
	s.sendChangeEvents(affectedItems)
	s.changeSetBroadcaster.Broadcast(changeSet)
	return true
}

// applyChangeSet mutates the store state under the write lock. It returns the set of affected
// items, and false when the changeset has intent none. It sends no flag change or changeset
// events. The caller sends them after this method returns and releases the write lock.
func (s *Store) applyChangeSet(
	changeSet subsystems.ChangeSet, collections []ldstoretypes.Collection, persist bool,
) (toposort.Neighbors, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var affectedItems toposort.Neighbors
	switch changeSet.IntentCode() {
	case subsystems.IntentTransferFull:
		affectedItems = s.setBasis(collections, changeSet.Selector(), persist)
	case subsystems.IntentTransferChanges:
		affectedItems = s.applyDelta(collections, changeSet.Selector(), persist)
	case subsystems.IntentNone:
		// Nothing to apply.
		return nil, false
	}
	return affectedItems, true
}

// setBasis sets the basis of the store. Any existing data is discarded. To request data persistence,
// set persist to true. setBasis returns the set of changed items which will be
// broadcasted.
func (s *Store) setBasis(
	collections []ldstoretypes.Collection, selector subsystems.Selector, persist bool,
) toposort.Neighbors {
	collections = withAllKinds(collections)

	var prechangeSnapshot map[ldstoretypes.DataKind]map[string]ldstoretypes.ItemDescriptor
	// Because flag listeners can be added and removed at any time, we need to
	// check at a single point in time if there are listeners. If so, we can
	// take a snapshot of the existing data.
	//
	// Later, instead of checking if there are listeners, we can check if we have a snapshot.
	if s.flagChangeEvent.HasListeners() {
		prechangeSnapshot = make(map[ldstoretypes.DataKind]map[string]ldstoretypes.ItemDescriptor)
		for _, kind := range datakinds.AllDataKinds() {
			if items, err := s.memoryStore.GetAll(kind); err == nil {
				m := make(map[string]ldstoretypes.ItemDescriptor)
				for _, item := range items {
					m[item.Key] = item.Item
				}
				prechangeSnapshot[kind] = m
			} else {
				s.loggers.Errorf("store: couldn't get all items of kind %s: %v", kind, err)
			}
		}
	}

	s.memoryStore.SetBasis(collections)

	s.updateDependencyTrackerFromFullDataSet(collections)
	var affectedItems toposort.Neighbors
	// A snapshot exists only if change listeners were attached when this update began.
	// Compute the changed items now; the caller sends the events after it releases
	// the lock.
	if prechangeSnapshot != nil {
		affectedItems = s.computeChangedItemsForFullDataSet(prechangeSnapshot, fullDataSetToMap(collections))
	}

	s.persist = persist
	s.selector = selector

	s.active = s.memoryStore

	// Drop the persistent-store cache before the persistent Init below: the
	// in-memory store is now the source of truth, and the wrapper's Init would
	// otherwise rebuild the cache we are about to discard.
	if s.cacheDropper != nil {
		s.loggers.Debug("In-memory store initialized; releasing persistent store cache")
		s.cacheDropper.DropCache()
	}

	if s.shouldPersist() {
		//nolint:godox
		// TODO: figure out where to handle/report the error.
		_ = s.persistentStore.impl.Init(toposort.Sort(collections))
	}

	return affectedItems
}

func (s *Store) shouldPersist() bool {
	return s.persist && s.persistentStore.writable()
}

// applyDelta applies a delta update to the store. applyDelta should not be called until setBasis has
// been called. To request data persistence, set persist to true.
// applyDelta returns the set of affected items which will be broadcasted.
func (s *Store) applyDelta(
	collections []ldstoretypes.Collection, selector subsystems.Selector, persist bool,
) toposort.Neighbors {
	s.memoryStore.ApplyDelta(collections)

	hasListeners := s.flagChangeEvent.HasListeners()
	affectedItems := make(toposort.Neighbors)
	for _, collection := range collections {
		for _, item := range collection.Items {
			s.dependencyTracker.UpdateDependenciesFrom(collection.Kind, item.Key, item.Item)
			if hasListeners {
				s.addAffectedItems(affectedItems, toposort.NewVertex(collection.Kind, item.Key))
			}
		}
	}

	s.persist = persist
	s.selector = selector

	// The process for applying the delta to the memory store is different than the persistent store
	// because persistent stores are not yet transactional in regards to payload version. This means
	// we still need to apply a series of upserts, so the state of the store may be inconsistent when that
	// is happening. In practice, we often don't receive more than one event at a time, but this may change
	// in the future.
	if s.shouldPersist() {
		//nolint:godox
		// TODO: figure out where to handle/report the error.
		for _, coll := range toposort.Sort(collections) {
			for _, item := range coll.Items {
				_, err := s.persistentStore.impl.Upsert(coll.Kind, item.Key, item.Item)
				if err != nil {
					s.loggers.Errorf("Failed to apply delta to persistent store: %s", err)
				}
			}
		}
	}
	return affectedItems
}

// setExternalDependencies registers dependency edges that live outside the LaunchDarkly data,
// such as the override layer's. It is called once during construction.
func (s *Store) setExternalDependencies(source externalDependencySource) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.externalDependencies = source
}

// addAffectedItems adds the modified item and everything that depends on it to the set. The
// LaunchDarkly data and the external dependencies each know their own edges, and a chain can
// cross between them in either direction: an overridden flag can reference a LaunchDarkly
// segment, and a LaunchDarkly flag can have an overridden prerequisite. Each newly reached item
// is therefore expanded through both until nothing new is found. Called with the write lock held.
func (s *Store) addAffectedItems(itemsOut toposort.Neighbors, item toposort.Vertex) {
	if s.externalDependencies == nil {
		s.dependencyTracker.AddAffectedItems(itemsOut, item)
		return
	}
	pending := []toposort.Vertex{item}
	for len(pending) > 0 {
		next := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		// Each tracker gets its own set: a tracker skips an item that is already in the set it is
		// given, so sharing one set would stop the second tracker at the starting item.
		viaData := make(toposort.Neighbors)
		s.dependencyTracker.AddAffectedItems(viaData, next)
		viaExternal := make(toposort.Neighbors)
		s.externalDependencies.AddAffectedItems(viaExternal, next)
		for _, reached := range []toposort.Neighbors{viaData, viaExternal} {
			for vertex := range reached {
				if !itemsOut.Contains(vertex) {
					itemsOut.Add(vertex)
					pending = append(pending, vertex)
				}
			}
		}
	}
}

// GetDataStoreStatusProvider returns the status provider for the persistent store, if one is configured, otherwise
// nil.
func (s *Store) GetDataStoreStatusProvider() interfaces.DataStoreStatusProvider {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.persistentStore == nil {
		return nil
	}
	return s.persistentStore.statusProvider
}

// Commit persists the data in the memory store to the persistent store, if configured. The persistent store
// must also be in write mode, and the last call to setBasis or applyDelta must have had persist set to true.
func (s *Store) Commit() error {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.shouldPersist() {
		return s.persistentStore.impl.Init(toposort.Sort(s.memoryStore.GetAllKinds()))
	}
	return nil
}

// ExportTo passes the data in the memory store to write, and reports whether it did.
func (s *Store) ExportTo(write func([]ldstoretypes.Collection) error) (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if !s.shouldPersist() {
		return false, nil
	}
	return true, write(toposort.Sort(s.memoryStore.GetAllKinds()))
}

func (s *Store) getActive() subsystems.ReadOnlyStore {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.active
}

//nolint:revive // Implementation for ReadOnlyDataStore.
func (s *Store) Snapshot() (
	map[ldstoretypes.DataKind][]ldstoretypes.KeyedItemDescriptor, subsystems.Selector, error,
) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	store := s.active
	flags, err := store.GetAll(datakinds.Features)
	if err != nil {
		return nil, subsystems.NoSelector(), err
	}

	segments, err := store.GetAll(datakinds.Segments)
	if err != nil {
		return nil, subsystems.NoSelector(), err
	}

	payload := map[ldstoretypes.DataKind][]ldstoretypes.KeyedItemDescriptor{
		datakinds.Features: flags,
		datakinds.Segments: segments,
	}

	return payload, s.selector, nil
}

//nolint:revive // Implementation for ReadOnlyStore.
func (s *Store) GetAll(kind ldstoretypes.DataKind) ([]ldstoretypes.KeyedItemDescriptor, error) {
	return s.getActive().GetAll(kind)
}

//nolint:revive // Implementation for ReadOnlyStore.
func (s *Store) Get(kind ldstoretypes.DataKind, key string) (ldstoretypes.ItemDescriptor, error) {
	return s.getActive().Get(kind, key)
}

//nolint:revive // Implementation for ReadOnlyStore.
func (s *Store) IsInitialized() bool {
	return s.getActive().IsInitialized()
}

// updateDependencyTrackerFromFullDataSet is a copy of the implementation in
// internal.datasource. This duplication will be removed when FDv1 support is
// removed.
func (s *Store) updateDependencyTrackerFromFullDataSet(allData []ldstoretypes.Collection) {
	s.dependencyTracker.Reset()
	for _, coll := range allData {
		for _, item := range coll.Items {
			s.dependencyTracker.UpdateDependenciesFrom(coll.Kind, item.Key, item.Item)
		}
	}
}

// sendChangeEvents is a copy of the implementation in internal.datasource.
// This duplication will be removed when FDv1 support is removed.
func (s *Store) sendChangeEvents(affectedItems toposort.Neighbors) {
	for item := range affectedItems {
		if item.Kind() == datakinds.Features {
			s.flagChangeEvent.Broadcast(interfaces.FlagChangeEvent{Key: item.Key()})
		}
	}
}

// computeChangedItemsForFullDataSet is a copy of the implementation in
// internal.datasource. This duplication will be removed when FDv1 support is
// removed.
func (s *Store) computeChangedItemsForFullDataSet(
	oldDataMap map[ldstoretypes.DataKind]map[string]ldstoretypes.ItemDescriptor,
	newDataMap map[ldstoretypes.DataKind]map[string]ldstoretypes.ItemDescriptor,
) toposort.Neighbors {
	affectedItems := make(toposort.Neighbors)
	for _, kind := range datakinds.AllDataKinds() {
		oldItems := oldDataMap[kind]
		newItems := newDataMap[kind]
		allKeys := make([]string, 0, len(oldItems)+len(newItems))
		for key := range oldItems {
			allKeys = append(allKeys, key)
		}
		for key := range newItems {
			if _, found := oldItems[key]; !found {
				allKeys = append(allKeys, key)
			}
		}
		for _, key := range allKeys {
			oldItem, haveOld := oldItems[key]
			newItem, haveNew := newItems[key]

			if haveOld || haveNew {
				if !haveOld || !haveNew || itemModifiedInFullDataSet(kind, oldItem, newItem) {
					s.addAffectedItems(affectedItems, toposort.NewVertex(kind, key))
				}
			}
		}
	}
	return affectedItems
}

func itemModifiedInFullDataSet(kind ldstoretypes.DataKind, oldItem, newItem ldstoretypes.ItemDescriptor) bool {
	if oldItem.Version < newItem.Version {
		return true
	}
	if oldItem.Version > newItem.Version {
		return false
	}
	return !bytes.Equal(kind.Serialize(oldItem), kind.Serialize(newItem))
}

// fullDataSetToMap is a copy of the implementation in internal.datasource.
// This duplication will be removed when FDv1 support is removed.
// withAllKinds returns collections with an empty collection added for each data kind it lacks.
// A full transfer replaces the whole dataset, but its collections hold only the kinds that had
// items. The persistent store's Init clears only the kinds it is given, so without this a
// payload with no segments would leave stale segments in Redis or DynamoDB. The memory store
// is seeded too, so that Commit, which persists from it, sends every kind as well.
func withAllKinds(collections []ldstoretypes.Collection) []ldstoretypes.Collection {
	collections = slices.Clip(collections) // don't append into the caller's backing array
	for _, kind := range datakinds.AllDataKinds() {
		if !slices.ContainsFunc(collections, func(c ldstoretypes.Collection) bool { return c.Kind == kind }) {
			collections = append(collections, ldstoretypes.Collection{Kind: kind, Items: []ldstoretypes.KeyedItemDescriptor{}})
		}
	}
	return collections
}

func fullDataSetToMap(
	allData []ldstoretypes.Collection,
) map[ldstoretypes.DataKind]map[string]ldstoretypes.ItemDescriptor {
	ret := make(map[ldstoretypes.DataKind]map[string]ldstoretypes.ItemDescriptor, len(allData))
	for _, coll := range allData {
		m := make(map[string]ldstoretypes.ItemDescriptor, len(coll.Items))
		for _, item := range coll.Items {
			m[item.Key] = item.Item
		}
		ret[coll.Kind] = m
	}
	return ret
}
