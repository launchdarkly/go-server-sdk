package datastore

import (
	"errors"
	"sort"
	"testing"
	"time"

	"github.com/launchdarkly/go-server-sdk/v7/internal/sharedtest/mocks"

	"github.com/launchdarkly/go-server-sdk/v7/interfaces"
	"github.com/launchdarkly/go-server-sdk/v7/internal"
	"github.com/launchdarkly/go-server-sdk/v7/internal/datakinds"
	s "github.com/launchdarkly/go-server-sdk/v7/internal/sharedtest"
	"github.com/launchdarkly/go-server-sdk/v7/subsystems"
	st "github.com/launchdarkly/go-server-sdk/v7/subsystems/ldstoretypes"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testCacheMode string

const (
	testUncached           testCacheMode = "uncached"
	testCached             testCacheMode = "cached"
	testCachedIndefinitely testCacheMode = "cached indefinitely"
)

func (m testCacheMode) isCached() bool {
	return m != testUncached
}

func (m testCacheMode) ttl() time.Duration {
	switch m {
	case testCached:
		return 30 * time.Second
	case testCachedIndefinitely:
		return -1
	default:
		return 0
	}
}

func (m testCacheMode) isInfiniteTTL() bool {
	return m.ttl() < 0
}

func makePersistentDataStoreWrapper(
	t *testing.T,
	mode testCacheMode,
	core subsystems.PersistentDataStore,
) subsystems.DataStore {
	broadcaster := internal.NewBroadcaster[interfaces.DataStoreStatus]()
	dataStoreUpdates := NewDataStoreUpdateSinkImpl(broadcaster)
	return NewPersistentDataStoreWrapper(core, dataStoreUpdates, mode.ttl(), s.NewTestLoggers(), datakinds.DeserializeOptions{})
}

func TestPersistentDataStoreWrapper(t *testing.T) {
	allCacheModes := []testCacheMode{testUncached, testCached, testCachedIndefinitely}
	cachedOnly := []testCacheMode{testCached, testCachedIndefinitely}

	runTests := func(
		name string,
		test func(t *testing.T, mode testCacheMode),
		forModes ...testCacheMode,
	) {
		if len(forModes) == 0 {
			require.Fail(t, "didn't specify any testCacheModes")
		}
		t.Run(name, func(t *testing.T) {
			for _, mode := range forModes {
				t.Run(string(mode), func(t *testing.T) {
					test(t, mode)
				})
			}
		})
	}

	runTests("Get", testPersistentDataStoreWrapperGet, allCacheModes...)
	runTests("GetAll", testPersistentDataStoreWrapperGetAll, allCacheModes...)
	runTests("Upsert", testPersistentDataStoreWrapperUpsert, allCacheModes...)
	runTests("Delete", testPersistentDataStoreWrapperDelete, allCacheModes...)
	runTests("IsInitialized", testPersistentDataStoreWrapperIsInitialized, allCacheModes...)
	runTests("update failures with cache", testPersistentDataStoreWrapperUpdateFailuresWithCache, cachedOnly...)

	runTests("IsStatusMonitoringEnabled", func(t *testing.T, mode testCacheMode) {
		testWithMockPersistentDataStore(t, "is always true", mode, func(t *testing.T, core *mocks.MockPersistentDataStore, w subsystems.DataStore) {
			assert.True(t, w.IsStatusMonitoringEnabled())
		})
	}, allCacheModes...)
}

func testWithMockPersistentDataStore(
	t *testing.T,
	name string,
	mode testCacheMode,
	action func(t *testing.T, core *mocks.MockPersistentDataStore, w subsystems.DataStore),
) {
	t.Run(name, func(t *testing.T) {
		core := mocks.NewMockPersistentDataStore()
		w := makePersistentDataStoreWrapper(t, mode, core)
		defer w.Close()
		action(t, core, w)
	})
}

func testPersistentDataStoreWrapperGet(t *testing.T, mode testCacheMode) {
	testWithMockPersistentDataStore(t, "existing item", mode, func(t *testing.T, core *mocks.MockPersistentDataStore, w subsystems.DataStore) {
		itemv1 := mocks.MockDataItem{Key: "item", Version: 1}
		itemv2 := mocks.MockDataItem{Key: itemv1.Key, Version: 2}

		core.ForceSet(mocks.MockData, itemv1.Key, itemv1.ToSerializedItemDescriptor())
		item, err := w.Get(mocks.MockData, itemv1.Key)
		require.NoError(t, err)
		require.Equal(t, itemv1.ToItemDescriptor(), item)

		core.ForceSet(mocks.MockData, itemv1.Key, itemv2.ToSerializedItemDescriptor())
		item, err = w.Get(mocks.MockData, itemv1.Key)
		require.NoError(t, err)
		if mode.isCached() {
			require.Equal(t, itemv1.ToItemDescriptor(), item) // returns cached value, does not call getter
		} else {
			require.Equal(t, itemv2.ToItemDescriptor(), item) // no caching, calls getter
		}
	})

	testWithMockPersistentDataStore(t, "unknown item", mode, func(t *testing.T, core *mocks.MockPersistentDataStore, w subsystems.DataStore) {
		itemv1 := mocks.MockDataItem{Key: "key", Version: 1}

		item, err := w.Get(mocks.MockData, itemv1.Key)
		require.NoError(t, err)
		require.Equal(t, st.ItemDescriptor{}.NotFound(), item)

		core.ForceSet(mocks.MockData, itemv1.Key, itemv1.ToSerializedItemDescriptor())
		item, err = w.Get(mocks.MockData, itemv1.Key)
		require.NoError(t, err)
		if mode.isCached() {
			require.Equal(t, st.ItemDescriptor{}.NotFound(), item) // the cache retains a nil result
		} else {
			require.Equal(t, itemv1.ToItemDescriptor(), item) // no caching, calls getter
		}
	})

	testWithMockPersistentDataStore(t, "deleted item", mode, func(t *testing.T, core *mocks.MockPersistentDataStore, w subsystems.DataStore) {
		key := "item"
		deletedItemDesc := st.ItemDescriptor{Version: 1}
		serializedDeletedItemDesc := st.SerializedItemDescriptor{Version: 1}
		itemv2 := mocks.MockDataItem{Key: key, Version: 2}

		core.ForceSet(mocks.MockData, key, serializedDeletedItemDesc)
		item, err := w.Get(mocks.MockData, key)
		require.NoError(t, err)
		assert.Equal(t, deletedItemDesc, item)

		core.ForceSet(mocks.MockData, key, itemv2.ToSerializedItemDescriptor())
		item, err = w.Get(mocks.MockData, key)
		require.NoError(t, err)
		if mode.isCached() {
			require.Equal(t, deletedItemDesc, item) // it used the cached deleted item rather than calling the getter
		} else {
			require.Equal(t, itemv2.ToItemDescriptor(), item) // no caching, calls getter
		}
	})

	testWithMockPersistentDataStore(t, "item that fails to deserialize", mode, func(t *testing.T, core *mocks.MockPersistentDataStore, w subsystems.DataStore) {
		key := "item"
		core.ForceSet(mocks.MockData, key, st.SerializedItemDescriptor{Version: 1, SerializedItem: []byte("BAD!")})

		_, err := w.Get(mocks.MockData, key)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not a valid MockDataItem") // the error that our mock item deserializer returns
	})

	if mode.isCached() {
		t.Run("cached", func(t *testing.T) {
			testWithMockPersistentDataStore(t, "uses values from Init", mode, func(t *testing.T, core *mocks.MockPersistentDataStore, w subsystems.DataStore) {
				itemv1 := mocks.MockDataItem{Key: "item", Version: 1}
				itemv2 := mocks.MockDataItem{Key: itemv1.Key, Version: 2}

				require.NoError(t, w.Init(mocks.MakeMockDataSet(itemv1)))

				core.ForceSet(mocks.MockData, itemv1.Key, itemv2.ToSerializedItemDescriptor())
				result, err := w.Get(mocks.MockData, itemv1.Key)
				require.NoError(t, err)
				require.Equal(t, itemv1.ToItemDescriptor(), result)
			})

			testWithMockPersistentDataStore(t, "coalesces requests for same key", mode, func(t *testing.T, core *mocks.MockPersistentDataStore, w subsystems.DataStore) {
				queryStartedCh := core.EnableInstrumentedQueries(200 * time.Millisecond)

				item := mocks.MockDataItem{Key: "key", Version: 9}
				core.ForceSet(mocks.MockData, item.Key, item.ToSerializedItemDescriptor())

				resultCh := make(chan int, 2)
				go func() {
					result, _ := w.Get(mocks.MockData, item.Key)
					resultCh <- result.Version
				}()
				// We can't actually *guarantee* that our second query will start while the first one is still
				// in progress, but the combination of waiting on queryStartedCh and the built-in delay in
				// MockCoreWithInstrumentedQueries should make it extremely likely.
				<-queryStartedCh
				go func() {
					result, _ := w.Get(mocks.MockData, item.Key)
					resultCh <- result.Version
				}()

				result1 := <-resultCh
				result2 := <-resultCh
				assert.Equal(t, item.Version, result1)
				assert.Equal(t, item.Version, result2)

				assert.Len(t, queryStartedCh, 0) // core only received 1 query
			})
		})
	}

	testWithMockPersistentDataStore(t, "item whose version number doesn't come from the serialized data",
		mode, func(t *testing.T, core *mocks.MockPersistentDataStore, w subsystems.DataStore) {
			// This is a condition that currently can't happen, but if we ever move away from always putting the
			// version number in the serialized JSON (i.e. if every persistent data store implementation has a
			// separate place to keep the version) then PersistentDataStoreWrapper should be able to handle it.
			item := mocks.MockDataItem{Key: "key", Version: 1}

			sid := item.ToSerializedItemDescriptor()
			sid.Version = 2

			core.ForceSet(mocks.MockData, item.Key, sid)

			id := item.ToItemDescriptor()
			id.Version = 2

			result, err := w.Get(mocks.MockData, item.Key)
			assert.NoError(t, err)
			assert.Equal(t, id, result)
		})
}

func testPersistentDataStoreWrapperGetAll(t *testing.T, mode testCacheMode) {
	testWithMockPersistentDataStore(t, "gets only items of one kind", mode, func(t *testing.T, core *mocks.MockPersistentDataStore, w subsystems.DataStore) {
		item1 := mocks.MockDataItem{Key: "item1", Version: 1}
		item2 := mocks.MockDataItem{Key: "item2", Version: 1}
		otherItem1 := mocks.MockDataItem{Key: "item1", Version: 3, IsOtherKind: true}

		core.ForceSet(mocks.MockData, item1.Key, item1.ToSerializedItemDescriptor())
		core.ForceSet(mocks.MockData, item2.Key, item2.ToSerializedItemDescriptor())
		core.ForceSet(mocks.MockOtherData, otherItem1.Key, otherItem1.ToSerializedItemDescriptor())

		items, err := w.GetAll(mocks.MockData)
		require.NoError(t, err)
		require.Equal(t, 2, len(items))
		sort.Slice(items, func(i, j int) bool { return items[i].Key < items[j].Key })
		assert.Equal(t, []st.KeyedItemDescriptor{item1.ToKeyedItemDescriptor(), item2.ToKeyedItemDescriptor()}, items)

		items, err = w.GetAll(mocks.MockOtherData)
		require.NoError(t, err)
		require.Equal(t, 1, len(items))
		assert.Equal(t, []st.KeyedItemDescriptor{otherItem1.ToKeyedItemDescriptor()}, items)
	})

	testWithMockPersistentDataStore(t, "item that fails to deserialize", mode, func(t *testing.T, core *mocks.MockPersistentDataStore, w subsystems.DataStore) {
		item1 := mocks.MockDataItem{Key: "item1", Version: 1}
		core.ForceSet(mocks.MockData, item1.Key, item1.ToSerializedItemDescriptor())
		core.ForceSet(mocks.MockData, "item2", st.SerializedItemDescriptor{Version: 1, SerializedItem: []byte("BAD!")})

		_, err := w.GetAll(mocks.MockData)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not a valid MockDataItem") // the error that our mock item deserializer returns
	})

	if mode.isCached() {
		t.Run("cached", func(t *testing.T) {
			testWithMockPersistentDataStore(t, "uses values from Init", mode, func(t *testing.T, core *mocks.MockPersistentDataStore, w subsystems.DataStore) {
				item1 := mocks.MockDataItem{Key: "item1", Version: 1}
				item2 := mocks.MockDataItem{Key: "item2", Version: 1}

				require.NoError(t, w.Init(mocks.MakeMockDataSet(item1, item2)))

				core.ForceRemove(mocks.MockData, item2.Key)

				items, err := w.GetAll(mocks.MockData)
				require.NoError(t, err)
				assert.Len(t, items, 2)
			})

			t.Run("uses fresh values if there has been an update", func(t *testing.T) {
				core := mocks.NewMockPersistentDataStore()
				w := makePersistentDataStoreWrapper(t, mode, core)
				defer w.Close()

				item1v1 := mocks.MockDataItem{Key: "item1", Version: 1}
				item1v2 := mocks.MockDataItem{Key: "item1", Version: 2}
				item2v1 := mocks.MockDataItem{Key: "item2", Version: 1}
				item2v2 := mocks.MockDataItem{Key: "item2", Version: 2}

				require.NoError(t, w.Init(mocks.MakeMockDataSet(item1v1, item2v2)))

				// make a change to item1 using the wrapper - this should flush the cache
				_, err := w.Upsert(mocks.MockData, item1v1.Key, item1v2.ToItemDescriptor())
				require.NoError(t, err)

				// make a change to item2 that bypasses the cache
				core.ForceSet(mocks.MockData, item2v1.Key, item2v2.ToSerializedItemDescriptor())

				// we should now see both changes since the cache was flushed
				items, err := w.GetAll(mocks.MockData)
				require.NoError(t, err)
				sort.Slice(items, func(i, j int) bool { return items[i].Key < items[j].Key })
				require.Equal(t, 2, items[1].Item.Version)
			})

			testWithMockPersistentDataStore(t, "uses values from Init", mode, func(t *testing.T, core *mocks.MockPersistentDataStore, w subsystems.DataStore) {
				queryStartedCh := core.EnableInstrumentedQueries(200 * time.Millisecond)

				item := mocks.MockDataItem{Key: "key", Version: 9}
				core.ForceSet(mocks.MockData, item.Key, item.ToSerializedItemDescriptor())

				resultCh := make(chan int, 2)
				go func() {
					result, _ := w.GetAll(mocks.MockData)
					resultCh <- len(result)
				}()
				// We can't actually *guarantee* that our second query will start while the first one is still
				// in progress, but the combination of waiting on queryStartedCh and the built-in delay in
				// MockCoreWithInstrumentedQueries should make it extremely likely.
				<-queryStartedCh
				go func() {
					result, _ := w.GetAll(mocks.MockData)
					resultCh <- len(result)
				}()

				result1 := <-resultCh
				result2 := <-resultCh
				assert.Equal(t, 1, result1)
				assert.Equal(t, 1, result2)

				assert.Len(t, queryStartedCh, 0) // core only received 1 query
			})
		})
	}
}

func testPersistentDataStoreWrapperUpsert(t *testing.T, mode testCacheMode) {
	testWithMockPersistentDataStore(t, "successful", mode, func(t *testing.T, core *mocks.MockPersistentDataStore, w subsystems.DataStore) {
		key := "item"
		itemv1 := mocks.MockDataItem{Key: key, Version: 1}
		itemv2 := mocks.MockDataItem{Key: key, Version: 2}

		updated, err := w.Upsert(mocks.MockData, key, itemv1.ToItemDescriptor())
		require.NoError(t, err)
		assert.True(t, updated)
		require.Equal(t, itemv1.ToSerializedItemDescriptor(), core.ForceGet(mocks.MockData, key))

		updated, err = w.Upsert(mocks.MockData, key, itemv2.ToItemDescriptor())
		require.NoError(t, err)
		assert.True(t, updated)
		require.Equal(t, itemv2.ToSerializedItemDescriptor(), core.ForceGet(mocks.MockData, key))

		// if we have a cache, verify that the new item is now cached by writing a different value
		// to the underlying data - Get should still return the cached item
		if mode.isCached() {
			itemv3 := mocks.MockDataItem{Key: key, Version: 3}
			core.ForceSet(mocks.MockData, key, itemv3.ToSerializedItemDescriptor())
		}

		result, err := w.Get(mocks.MockData, key)
		require.NoError(t, err)
		assert.Equal(t, itemv2.ToItemDescriptor(), result)
	})

	testWithMockPersistentDataStore(t, "unsuccessful - lower version", mode, func(t *testing.T, core *mocks.MockPersistentDataStore, w subsystems.DataStore) {
		key := "item"
		itemv1 := mocks.MockDataItem{Key: key, Version: 1}
		itemv2 := mocks.MockDataItem{Key: key, Version: 2}

		updated, err := w.Upsert(mocks.MockData, key, itemv2.ToItemDescriptor())
		require.NoError(t, err)
		assert.True(t, updated)
		require.Equal(t, itemv2.ToSerializedItemDescriptor(), core.ForceGet(mocks.MockData, key))

		// In a cached store, we need to verify that after an unsuccessful upsert it will refresh the
		// cache using the very latest data from the store - so here we'll sneak a higher-versioned
		// item directly into the store.
		itemv3 := mocks.MockDataItem{Key: key, Version: 3}
		core.ForceSet(mocks.MockData, key, itemv3.ToSerializedItemDescriptor())

		updated, err = w.Upsert(mocks.MockData, key, itemv1.ToItemDescriptor())
		require.NoError(t, err)
		assert.False(t, updated)

		result, err := w.Get(mocks.MockData, key)
		require.NoError(t, err)
		assert.Equal(t, itemv3.ToItemDescriptor(), result)
	})
}

func testPersistentDataStoreWrapperDelete(t *testing.T, mode testCacheMode) {
	testWithMockPersistentDataStore(t, "successful", mode, func(t *testing.T, core *mocks.MockPersistentDataStore, w subsystems.DataStore) {
		key := "item"
		itemv1 := mocks.MockDataItem{Key: key, Version: 1}
		deletedv2 := st.ItemDescriptor{Version: 2}

		updated, err := w.Upsert(mocks.MockData, key, itemv1.ToItemDescriptor())
		require.NoError(t, err)
		assert.True(t, updated)
		require.Equal(t, itemv1.ToSerializedItemDescriptor(), core.ForceGet(mocks.MockData, key))

		updated, err = w.Upsert(mocks.MockData, key, deletedv2)
		require.NoError(t, err)
		assert.True(t, updated)

		// if we have a cache, verify that the new item is now cached by writing a different value
		// to the underlying data - Get should still return the cached item
		if mode.isCached() {
			itemv3 := mocks.MockDataItem{Key: key, Version: 3}
			core.ForceSet(mocks.MockData, key, itemv3.ToSerializedItemDescriptor())
		}

		result, err := w.Get(mocks.MockData, itemv1.Key)
		require.NoError(t, err)
		assert.Equal(t, deletedv2, result)
	})

	testWithMockPersistentDataStore(t, "unsuccessful - lower version", mode, func(t *testing.T, core *mocks.MockPersistentDataStore, w subsystems.DataStore) {
		key := "item"
		itemv2 := mocks.MockDataItem{Key: key, Version: 2}
		deletedv1 := st.ItemDescriptor{Version: 1}

		updated, err := w.Upsert(mocks.MockData, key, itemv2.ToItemDescriptor())
		require.NoError(t, err)
		assert.True(t, updated)
		require.Equal(t, itemv2.ToSerializedItemDescriptor(), core.ForceGet(mocks.MockData, key))

		updated, err = w.Upsert(mocks.MockData, key, deletedv1)
		require.NoError(t, err)
		assert.False(t, updated)

		result, err := w.Get(mocks.MockData, itemv2.Key)
		require.NoError(t, err)
		assert.Equal(t, itemv2.ToItemDescriptor(), result)
	})
}

func testPersistentDataStoreWrapperIsInitialized(t *testing.T, mode testCacheMode) {
	testWithMockPersistentDataStore(t, "won't call underlying IsInitialized if Init has been called", mode, func(t *testing.T, core *mocks.MockPersistentDataStore, w subsystems.DataStore) {
		assert.False(t, w.IsInitialized())
		assert.Equal(t, 1, core.InitQueriedCount)

		require.NoError(t, w.Init(mocks.MakeMockDataSet()))

		assert.True(t, w.IsInitialized())
		assert.Equal(t, 1, core.InitQueriedCount)
	})

	if mode.isCached() {
		testWithMockPersistentDataStore(t, "can cache true result", mode, func(t *testing.T, core *mocks.MockPersistentDataStore, w subsystems.DataStore) {
			assert.Equal(t, 0, core.InitQueriedCount)

			core.ForceSetInited(true)

			assert.True(t, w.IsInitialized())
			assert.Equal(t, 1, core.InitQueriedCount)

			core.ForceSetInited(false)

			assert.True(t, w.IsInitialized())
			assert.Equal(t, 1, core.InitQueriedCount)
		})

		testWithMockPersistentDataStore(t, "can cache false result", mode, func(t *testing.T, core *mocks.MockPersistentDataStore, w subsystems.DataStore) {
			assert.False(t, w.IsInitialized())
			assert.Equal(t, 1, core.InitQueriedCount)

			core.ForceSetInited(true)

			assert.False(t, w.IsInitialized())
			assert.Equal(t, 1, core.InitQueriedCount)
		})
	}
}

func testPersistentDataStoreWrapperUpdateFailuresWithCache(t *testing.T, mode testCacheMode) {
	if mode.isInfiniteTTL() {
		t.Run("infinite TTL", func(t *testing.T) {
			testWithMockPersistentDataStore(t, "will update cache even if core Upsert fails", mode, func(t *testing.T, core *mocks.MockPersistentDataStore, w subsystems.DataStore) {
				key := "key"
				itemv1 := mocks.MockDataItem{Key: key, Version: 1}
				itemv2 := mocks.MockDataItem{Key: key, Version: 2}

				require.NoError(t, w.Init(mocks.MakeMockDataSet(itemv1)))
				assert.Equal(t, itemv1.ToSerializedItemDescriptor(), core.ForceGet(mocks.MockData, key))

				myError := errors.New("sorry")
				core.SetFakeError(myError)
				_, err := w.Upsert(mocks.MockData, key, itemv2.ToItemDescriptor())
				assert.Equal(t, myError, err)
				assert.Equal(t, itemv1.ToSerializedItemDescriptor(), core.ForceGet(mocks.MockData, key)) // underlying store still has old item

				core.SetFakeError(nil)
				item, err := w.Get(mocks.MockData, key)
				require.NoError(t, err)
				require.Equal(t, itemv2.ToItemDescriptor(), item) // cache has new item
			})

			testWithMockPersistentDataStore(t, "won't replace a newer cached item if core Upsert fails", mode, func(t *testing.T, core *mocks.MockPersistentDataStore, w subsystems.DataStore) {
				key := "key"
				itemv1 := mocks.MockDataItem{Key: key, Version: 1}
				itemv2 := mocks.MockDataItem{Key: key, Version: 2}

				require.NoError(t, w.Init(mocks.MakeMockDataSet(itemv2)))

				myError := errors.New("sorry")
				core.SetFakeError(myError)
				_, err := w.Upsert(mocks.MockData, key, itemv1.ToItemDescriptor())
				assert.Equal(t, myError, err)

				item, err := w.Get(mocks.MockData, key)
				require.NoError(t, err)
				assert.Equal(t, itemv2.ToItemDescriptor(), item)
			})

			testWithMockPersistentDataStore(t, "keeps all items cached after an upsert loses a race", mode, func(t *testing.T, core *mocks.MockPersistentDataStore, w subsystems.DataStore) {
				item1v1 := mocks.MockDataItem{Key: "item1", Version: 1}
				item1v2 := mocks.MockDataItem{Key: "item1", Version: 2}
				item2v1 := mocks.MockDataItem{Key: "item2", Version: 1}

				require.NoError(t, w.Init(mocks.MakeMockDataSet(item1v1, item2v1)))
				// Another writer to the same store gets the same update in first, so ours is refused.
				core.ForceSet(mocks.MockData, item1v2.Key, item1v2.ToSerializedItemDescriptor())
				updated, err := w.Upsert(mocks.MockData, item1v2.Key, item1v2.ToItemDescriptor())
				require.NoError(t, err)
				require.False(t, updated)

				// With the store down, GetAll must still be answered from the cache.
				core.SetFakeError(errors.New("sorry"))
				items, err := w.GetAll(mocks.MockData)
				require.NoError(t, err)
				assert.ElementsMatch(t, []st.KeyedItemDescriptor{
					{Key: item1v2.Key, Item: item1v2.ToItemDescriptor()},
					{Key: item2v1.Key, Item: item2v1.ToItemDescriptor()},
				}, items)
			})

			testWithMockPersistentDataStore(t, "keeps an item in all items if core Upsert fails and the item was only read", mode, func(t *testing.T, core *mocks.MockPersistentDataStore, w subsystems.DataStore) {
				item1 := mocks.MockDataItem{Key: "item1", Version: 1}
				item2 := mocks.MockDataItem{Key: "item2", Version: 1}

				require.NoError(t, w.Init(mocks.MakeMockDataSet(item1)))
				// Another writer to the same store creates item2, and we read it before our own update
				// of it arrives, so it is in the item cache but not in the "all items" entry.
				core.ForceSet(mocks.MockData, item2.Key, item2.ToSerializedItemDescriptor())
				_, err := w.Get(mocks.MockData, item2.Key)
				require.NoError(t, err)

				core.SetFakeError(errors.New("sorry"))
				_, err = w.Upsert(mocks.MockData, item2.Key, item2.ToItemDescriptor())
				require.Error(t, err)

				items, err := w.GetAll(mocks.MockData)
				require.NoError(t, err)
				assert.ElementsMatch(t, []st.KeyedItemDescriptor{
					{Key: item1.Key, Item: item1.ToItemDescriptor()},
					{Key: item2.Key, Item: item2.ToItemDescriptor()},
				}, items)
			})

			testWithMockPersistentDataStore(t, "keeps our item in all items if an upsert loses a race and the refetch fails", mode, func(t *testing.T, core *mocks.MockPersistentDataStore, w subsystems.DataStore) {
				item1v1 := mocks.MockDataItem{Key: "item1", Version: 1}
				item1v2 := mocks.MockDataItem{Key: "item1", Version: 2}
				item2v1 := mocks.MockDataItem{Key: "item2", Version: 1}

				require.NoError(t, w.Init(mocks.MakeMockDataSet(item1v1)))
				// Another writer to the same store gets the same updates in first: a new version of item1
				// and a new item2. Our upserts of both are refused, and reading the store fails right after.
				core.ForceSet(mocks.MockData, item1v2.Key, item1v2.ToSerializedItemDescriptor())
				core.ForceSet(mocks.MockData, item2v1.Key, item2v1.ToSerializedItemDescriptor())
				core.SetFakeReadError(errors.New("sorry"))
				for _, item := range []mocks.MockDataItem{item1v2, item2v1} {
					updated, err := w.Upsert(mocks.MockData, item.Key, item.ToItemDescriptor())
					require.NoError(t, err)
					require.False(t, updated)
				}

				items, err := w.GetAll(mocks.MockData)
				require.NoError(t, err)
				assert.ElementsMatch(t, []st.KeyedItemDescriptor{
					{Key: item1v2.Key, Item: item1v2.ToItemDescriptor()},
					{Key: item2v1.Key, Item: item2v1.ToItemDescriptor()},
				}, items)
			})

			testWithMockPersistentDataStore(t, "won't put an older item in all items after an out-of-order update", mode, func(t *testing.T, core *mocks.MockPersistentDataStore, w subsystems.DataStore) {
				// Each item gets an update older than the newest version we know of. Each takes a
				// different path through Upsert.
				refused := mocks.MockDataItem{Key: "refused", Version: 1}
				refusedReadFails := mocks.MockDataItem{Key: "refusedReadFails", Version: 3}
				failed := mocks.MockDataItem{Key: "failed", Version: 3}
				require.NoError(t, w.Init(mocks.MakeMockDataSet(refused, refusedReadFails, failed)))

				// The store refuses the update, and the refetch returns the store's newer version.
				refusedStored := mocks.MockDataItem{Key: refused.Key, Version: 3}
				core.ForceSet(mocks.MockData, refused.Key, refusedStored.ToSerializedItemDescriptor())
				updated, err := w.Upsert(mocks.MockData, refused.Key, mocks.MockDataItem{Key: refused.Key, Version: 2}.ToItemDescriptor())
				require.NoError(t, err)
				require.False(t, updated)

				// The store refuses the update, and the refetch fails, so the newer cached item stays.
				core.SetFakeReadError(errors.New("sorry"))
				updated, err = w.Upsert(mocks.MockData, refusedReadFails.Key, mocks.MockDataItem{Key: refusedReadFails.Key, Version: 2}.ToItemDescriptor())
				require.NoError(t, err)
				require.False(t, updated)
				core.SetFakeReadError(nil)

				// The store fails the update, and the newer cached item stays.
				core.SetFakeError(errors.New("sorry"))
				_, err = w.Upsert(mocks.MockData, failed.Key, mocks.MockDataItem{Key: failed.Key, Version: 2}.ToItemDescriptor())
				require.Error(t, err)

				items, err := w.GetAll(mocks.MockData)
				require.NoError(t, err)
				assert.ElementsMatch(t, []st.KeyedItemDescriptor{
					{Key: refused.Key, Item: refusedStored.ToItemDescriptor()},
					{Key: refusedReadFails.Key, Item: refusedReadFails.ToItemDescriptor()},
					{Key: failed.Key, Item: failed.ToItemDescriptor()},
				}, items)
			})

			testWithMockPersistentDataStore(t, "will update cache even if core Init fails", mode, func(t *testing.T, core *mocks.MockPersistentDataStore, w subsystems.DataStore) {
				key := "key"
				itemv1 := mocks.MockDataItem{Key: key, Version: 1}

				myError := errors.New("sorry")
				core.SetFakeError(myError)
				err := w.Init(mocks.MakeMockDataSet(itemv1))
				assert.Equal(t, myError, err)
				assert.Equal(t, st.SerializedItemDescriptor{}.NotFound(), core.ForceGet(mocks.MockData, key)) // underlying store does not have data

				core.SetFakeError(nil)
				result, err := w.GetAll(mocks.MockData)
				require.NoError(t, err)
				require.Len(t, result, 1) // cache does have data
			})
		})
	} else {
		t.Run("finite TTL", func(t *testing.T) {
			testWithMockPersistentDataStore(t, "won't update cache if core Upsert fails", mode, func(t *testing.T, core *mocks.MockPersistentDataStore, w subsystems.DataStore) {
				key := "key"
				itemv1 := mocks.MockDataItem{Key: key, Version: 1}
				itemv2 := mocks.MockDataItem{Key: key, Version: 2}

				require.NoError(t, w.Init(mocks.MakeMockDataSet(itemv1)))
				assert.Equal(t, itemv1.ToSerializedItemDescriptor(), core.ForceGet(mocks.MockData, key))

				myError := errors.New("sorry")
				core.SetFakeError(myError)
				_, err := w.Upsert(mocks.MockData, key, itemv2.ToItemDescriptor())
				assert.Equal(t, myError, err)
				assert.Equal(t, itemv1.ToSerializedItemDescriptor(), core.ForceGet(mocks.MockData, key)) // underlying store still has old item

				core.SetFakeError(nil)
				item, err := w.Get(mocks.MockData, key)
				require.NoError(t, err)
				require.Equal(t, itemv1.ToItemDescriptor(), item) // cache still has old item too
			})

			testWithMockPersistentDataStore(t, "won't update cache if core Init fails", mode, func(t *testing.T, core *mocks.MockPersistentDataStore, w subsystems.DataStore) {
				key := "key"
				itemv1 := mocks.MockDataItem{Key: key, Version: 1}

				myError := errors.New("sorry")
				core.SetFakeError(myError)
				err := w.Init(mocks.MakeMockDataSet(itemv1))
				assert.Equal(t, myError, err)
				assert.Equal(t, st.SerializedItemDescriptor{}.NotFound(), core.ForceGet(mocks.MockData, key)) // underlying store does not have data

				core.SetFakeError(nil)
				result, err := w.GetAll(mocks.MockData)
				require.NoError(t, err)
				require.Len(t, result, 0) // cache does not have data either
			})
		})
	}
}

func TestCacheDrop(t *testing.T) {
	t.Run("DropCache flushes the cache and prevents future cache hits", func(t *testing.T) {
		core := mocks.NewMockPersistentDataStore()
		w := makePersistentDataStoreWrapper(t, testCached, core)
		defer w.Close()

		// Prime the cache by reading a v1 item through the wrapper.
		itemV1 := mocks.MockDataItem{Key: "item", Version: 1}
		core.ForceSet(mocks.MockData, itemV1.Key, itemV1.ToSerializedItemDescriptor())
		got, err := w.Get(mocks.MockData, itemV1.Key)
		require.NoError(t, err)
		require.Equal(t, itemV1.ToItemDescriptor(), got)

		// Drop the cache.
		w.(*persistentDataStoreWrapper).DropCache()

		// Bypass the wrapper to put a v2 directly into the core. If the cache had
		// still been live, the next Get would have served the stale v1.
		itemV2 := mocks.MockDataItem{Key: "item", Version: 2}
		core.ForceSet(mocks.MockData, itemV1.Key, itemV2.ToSerializedItemDescriptor())

		got, err = w.Get(mocks.MockData, itemV1.Key)
		require.NoError(t, err)
		assert.Equal(t, itemV2.ToItemDescriptor(), got)
	})

	t.Run("DropCache is idempotent", func(t *testing.T) {
		core := mocks.NewMockPersistentDataStore()
		w := makePersistentDataStoreWrapper(t, testCached, core)
		defer w.Close()

		ww := w.(*persistentDataStoreWrapper)
		ww.DropCache()
		ww.DropCache()
		ww.DropCache()
		assert.Nil(t, ww.cache.Load())
	})

	t.Run("DropCache on a wrapper with no cache is a safe no-op", func(t *testing.T) {
		core := mocks.NewMockPersistentDataStore()
		w := makePersistentDataStoreWrapper(t, testUncached, core)
		defer w.Close()

		require.NotPanics(t, func() {
			w.(*persistentDataStoreWrapper).DropCache()
		})
	})

	t.Run("Upsert after DropCache writes through to the core", func(t *testing.T) {
		core := mocks.NewMockPersistentDataStore()
		w := makePersistentDataStoreWrapper(t, testCached, core)
		defer w.Close()

		w.(*persistentDataStoreWrapper).DropCache()

		item := mocks.MockDataItem{Key: "item", Version: 1}
		updated, err := w.Upsert(mocks.MockData, item.Key, item.ToItemDescriptor())
		require.NoError(t, err)
		assert.True(t, updated)
		assert.Equal(t, item.ToSerializedItemDescriptor(), core.ForceGet(mocks.MockData, item.Key))
	})

	t.Run("Init after DropCache writes through to the core", func(t *testing.T) {
		core := mocks.NewMockPersistentDataStore()
		w := makePersistentDataStoreWrapper(t, testCached, core)
		defer w.Close()

		w.(*persistentDataStoreWrapper).DropCache()

		item := mocks.MockDataItem{Key: "item", Version: 1}
		require.NoError(t, w.Init(mocks.MakeMockDataSet(item)))
		assert.Equal(t, item.ToSerializedItemDescriptor(), core.ForceGet(mocks.MockData, item.Key))
	})
}

// Run an update after the core takes its snapshot but before the wrapper can cache it.
type storeWithReadHook struct {
	subsystems.PersistentDataStore
	afterRead func()
}

func (s *storeWithReadHook) Get(kind st.DataKind, key string) (st.SerializedItemDescriptor, error) {
	item, err := s.PersistentDataStore.Get(kind, key)
	s.afterRead()
	return item, err
}

func (s *storeWithReadHook) GetAll(kind st.DataKind) ([]st.KeyedSerializedItemDescriptor, error) {
	items, err := s.PersistentDataStore.GetAll(kind)
	s.afterRead()
	return items, err
}

func TestPersistentDataStoreWrapperReadOverlapsUpsert(t *testing.T) {
	for _, mode := range []testCacheMode{testCached, testCachedIndefinitely} {
		for _, method := range []string{"Get", "GetAll"} {
			t.Run(string(mode)+"/"+method, func(t *testing.T) {
				core := mocks.NewMockPersistentDataStore()
				old := mocks.MockDataItem{Key: "item", Version: 1}
				next := mocks.MockDataItem{Key: old.Key, Version: 2}
				core.ForceSet(mocks.MockData, old.Key, old.ToSerializedItemDescriptor())
				store := &storeWithReadHook{PersistentDataStore: core}
				w := makePersistentDataStoreWrapper(t, mode, store)
				defer w.Close()

				store.afterRead = func() {
					store.afterRead = func() {}
					updated, err := w.Upsert(mocks.MockData, next.Key, next.ToItemDescriptor())
					require.NoError(t, err)
					require.True(t, updated)
				}
				read := func() st.ItemDescriptor {
					if method == "GetAll" {
						items, err := w.GetAll(mocks.MockData)
						require.NoError(t, err)
						require.Len(t, items, 1)
						return items[0].Item
					}
					item, err := w.Get(mocks.MockData, old.Key)
					require.NoError(t, err)
					return item
				}

				require.Equal(t, old.ToItemDescriptor(), read())
				require.Equal(t, next.ToItemDescriptor(), read())
			})
		}
	}
}
