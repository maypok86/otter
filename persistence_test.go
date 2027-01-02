// Copyright (c) 2025 Alexey Mayshev and contributors. All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package otter

import (
	"bytes"
	"encoding/gob"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSaveLoadCache(t *testing.T) {
	t.Parallel()

	t.Run("not_found", func(t *testing.T) {
		t.Parallel()

		c := Must(&Options[int, int]{})

		err := LoadCacheFromFile(c, "not-found.gob")
		require.ErrorIs(t, err, os.ErrNotExist)
	})
	t.Run("ok", func(t *testing.T) {
		t.Parallel()

		const (
			maximum          = 5
			expiresAfter     = time.Hour
			refreshableAfter = 30 * time.Minute
			filePath         = "./ololo/ok.gob"
		)
		fs := &fakeSource{}
		c := Must(&Options[int, int]{
			MaximumSize:       maximum,
			ExpiryCalculator:  ExpiryWriting[int, int](expiresAfter),
			RefreshCalculator: RefreshWriting[int, int](refreshableAfter),
			Clock:             fs,
		})

		for i := 0; i < maximum; i++ {
			c.Set(i, -i)
		}

		err := SaveCacheToFile(c, filePath)
		require.Nil(t, err)
		t.Cleanup(func() {
			os.RemoveAll(filepath.Dir(filePath))
		})

		fs.Sleep(time.Hour + time.Minute)
		// Keep the first cache reachable until Sleep returns. Otherwise the GC may
		// collect it mid-Sleep, stop its cleanup goroutine, and the fake clock
		// would block forever trying to deliver ticks nobody reads.
		runtime.KeepAlive(c)

		c = Must(&Options[int, int]{
			MaximumSize:       maximum + 1,
			ExpiryCalculator:  ExpiryWriting[int, int](expiresAfter - 1),
			RefreshCalculator: RefreshWriting[int, int](refreshableAfter + 1),
			Clock:             fs,
		})

		err = LoadCacheFromFile(c, filePath)
		require.Nil(t, err)
		require.Equal(t, 0, c.EstimatedSize())

		for i := 0; i < maximum; i++ {
			c.Set(i, -i)
		}

		err = SaveCacheToFile(c, filePath)
		require.Nil(t, err)

		sl := 20 * time.Minute
		fs.Sleep(sl)

		c.InvalidateAll()
		err = LoadCacheFromFile(c, filePath)
		require.Nil(t, err)

		for k, v := range c.All() {
			require.Equal(t, k, -v)
			require.Less(t, k, maximum)
			require.GreaterOrEqual(t, k, 0)

			entry, ok := c.GetEntryQuietly(k)
			require.True(t, ok)
			require.Equal(t, k, entry.Key)
			require.Equal(t, v, entry.Value)
			require.Equal(t, uint32(1), entry.Weight)
			require.Equal(t, expiresAfter-1-sl, entry.ExpiresAfter())
			require.Equal(t, refreshableAfter+1-sl, entry.RefreshableAfter())
		}
	})
}

func TestSaveCacheTo_KeysReplacedDuringIt(t *testing.T) {
	t.Parallel()

	// SaveCacheTo may run concurrently with writes: a key replaced while the cache is saved is
	// saved too. The first update of a string replaces its node.
	const keys = 100
	for _, opts := range []*Options[int, string]{
		{ExpiryCalculator: ExpiryWriting[int, string](time.Hour)},
		{MaximumSize: 1000, ExpiryCalculator: ExpiryWriting[int, string](time.Hour)},
	} {
		// several rounds, see TestCache_IterationVisitsKeysReplacedDuringIt
		for round := range 10 {
			c := Must(opts)
			for k := range keys {
				c.Set(k, "a")
			}
			w := &updatingWriter{update: func() {
				for k := range keys {
					c.Set(k, "b")
				}
			}}
			require.NoError(t, SaveCacheTo(c, w))

			loaded := Must(&Options[int, string]{})
			require.NoError(t, LoadCacheFrom(loaded, &w.buf))
			require.Equal(t, keys, loaded.EstimatedSize(), "MaximumSize=%d, round %d", opts.MaximumSize, round)
		}
	}
}

// updatingWriter calls update before its second write: the first one is the maximum, which
// SaveCacheTo writes before it iterates over the cache.
type updatingWriter struct {
	buf    bytes.Buffer
	update func()
	writes int
}

func (w *updatingWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes == 2 {
		w.update()
	}
	return w.buf.Write(p)
}

// A snapshot loaded into a cache of the same configuration restores every entry with the value,
// weight, deadline and refresh time it was saved with. LoadCacheFrom credits the restored entries
// to the eviction policy as reads, but they are not reads of the caller: they record no hits, and
// under ExpiryAccessing they keep the remaining lifetime the snapshot restored instead of getting
// a full one.
func TestLoadCacheFrom_RestoresTheSnapshot(t *testing.T) {
	t.Parallel()

	spec := cacheSpec{population: []populationKind{partialCache, fullCache}, executor: allExecutors}
	forEachSpec(t, spec, func(t *testing.T, cc *cacheContext) {
		cc.advance(10 * time.Second)
		// The entries are taken before the save, so that a save that counted as a read of them
		// would not change them on both sides.
		saved := make(map[int]Entry[int, int], len(cc.original))
		for _, key := range cc.keys() {
			e, ok := cc.cache.GetEntryQuietly(key)
			require.True(t, ok)
			saved[key] = e
		}
		var buf bytes.Buffer
		require.NoError(t, cc.cache.SaveTo(&buf))

		cc.advance(5 * time.Second)
		loaded := cc.sibling(t)
		require.NoError(t, loaded.cache.LoadFrom(&buf))
		require.Equal(t, len(cc.original), loaded.cache.EstimatedSize())
		for key, want := range saved {
			got, ok := loaded.cache.GetEntryQuietly(key)
			require.True(t, ok, "key %d", key)
			got.SnapshotAtNano = want.SnapshotAtNano
			require.Equal(t, want, got, "key %d", key)
		}
		require.Zero(t, loaded.stats.Snapshot().Hits)
	})
}

// An entry is expired at its deadline, as the cache's own entries are, so a load at that instant
// does not restore it.
func TestLoadCacheFrom_SkipsEntryAtItsDeadline(t *testing.T) {
	t.Parallel()

	spec := cacheSpec{expiry: withExpiry, population: []populationKind{partialCache, fullCache}}
	forEachSpec(t, spec, func(t *testing.T, cc *cacheContext) {
		cc.advance(specExpiry / 2)
		var buf bytes.Buffer
		require.NoError(t, cc.cache.SaveTo(&buf))

		cc.advance(specExpiry / 2) // the deadline of every entry
		loaded := cc.sibling(t)
		require.NoError(t, loaded.cache.LoadFrom(&buf))
		require.Zero(t, loaded.cache.EstimatedSize())
	})
}

// An entry keeps the deadlines it was saved with even if the clock moves while it is restored.
func TestLoadCacheFrom_KeepsDeadlinesWhileTheClockMoves(t *testing.T) {
	t.Parallel()

	saved := Must(&Options[int, int]{
		Clock:             newNonTickingClock(),
		ExpiryCalculator:  ExpiryWriting[int, int](time.Minute),
		RefreshCalculator: RefreshWriting[int, int](time.Minute),
	})
	saved.Set(1, 1)
	want, ok := saved.GetEntryQuietly(1)
	require.True(t, ok)
	var buf bytes.Buffer
	require.NoError(t, SaveCacheTo(saved, &buf))

	clock := newNonTickingClock()
	loaded := Must(&Options[int, int]{
		Clock: clock,
		ExpiryCalculator: ExpiryWritingFunc[int, int](func(Entry[int, int]) time.Duration {
			clock.Sleep(time.Second)
			return time.Hour
		}),
		RefreshCalculator: RefreshWriting[int, int](time.Hour),
	})
	require.NoError(t, LoadCacheFrom(loaded, &buf))
	got, ok := loaded.GetEntryQuietly(1)
	require.True(t, ok)
	require.Equal(t, want.ExpiresAtNano, got.ExpiresAtNano)
	require.Equal(t, want.RefreshableAtNano, got.RefreshableAtNano)
}

// A save that fails leaves the file it would have replaced as it was, and no temporary file
// behind.
func TestSaveCacheToFile_FailureKeepsPreviousFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	filePath := filepath.Join(dir, "cache.gob")
	c := Must(&Options[int, any]{MaximumSize: 10})
	c.Set(1, 1)
	require.NoError(t, SaveCacheToFile(c, filePath))
	saved, err := os.ReadFile(filePath)
	require.NoError(t, err)

	// gob cannot encode a function
	c.Set(1, func() {})
	require.Error(t, SaveCacheToFile(c, filePath))

	got, err := os.ReadFile(filePath)
	require.NoError(t, err)
	require.Equal(t, saved, got)
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, files, 1)
}

// A save replaces the file a link points to, not the link, and the file keeps its permissions,
// as when it was written in place.
func TestSaveCacheToFile_KeepsLinkAndMode(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("symbolic links and Unix permissions")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "data", "cache.gob")
	require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
	require.NoError(t, os.WriteFile(target, nil, 0o600))
	link := filepath.Join(dir, "cache.gob")
	require.NoError(t, os.Symlink(target, link))

	c := Must(&Options[int, int]{MaximumSize: 10})
	c.Set(1, 1)
	require.NoError(t, SaveCacheToFile(c, link))

	info, err := os.Lstat(link)
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeSymlink, "the link was replaced")
	info, err = os.Stat(target)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	loaded := Must(&Options[int, int]{MaximumSize: 10})
	require.NoError(t, LoadCacheFromFile(loaded, target))
	v, ok := loaded.GetIfPresent(1)
	require.True(t, ok)
	require.Equal(t, 1, v)
}

// A snapshot and the cache it is loaded into may count their maxima in different units: entries
// or weight. The cache is filled up to its own maximum.
func TestLoadCacheFrom_FillsInTheCacheUnits(t *testing.T) {
	t.Parallel()

	weighted := Must(&Options[int, int]{
		MaximumWeight: 10_000,
		Weigher:       func(int, int) uint32 { return 100 },
	})
	for i := range 50 {
		weighted.Set(i, i)
	}
	var buf bytes.Buffer
	require.NoError(t, SaveCacheTo(weighted, &buf))

	sized := Must(&Options[int, int]{MaximumSize: 1000})
	require.NoError(t, LoadCacheFrom(sized, &buf))
	require.Equal(t, 50, sized.EstimatedSize())
}

// The warm-up reaches the frequency sketch of a cache without InitialCapacity, which sizes its
// sketch only once it is half full: the hottest quarter of the snapshot ends up more frequent than
// the coldest one. Quarters are compared, not single keys, because a key's frequency is an
// estimate that a collision in the sketch, whose hash seed is random, can raise by one.
func TestLoadCacheFrom_WarmUpReachesTheSketch(t *testing.T) {
	t.Parallel()

	const maximumSize = 100
	saved := Must(&Options[int, int]{MaximumSize: maximumSize})
	for i := range maximumSize {
		saved.Set(i, i)
	}
	var order []int
	for e := range saved.Hottest() {
		order = append(order, e.Key)
	}
	var buf bytes.Buffer
	require.NoError(t, SaveCacheTo(saved, &buf))

	loaded := Must(&Options[int, int]{MaximumSize: maximumSize})
	require.NoError(t, LoadCacheFrom(loaded, &buf))
	validateCache(t, loaded)

	ci := loaded.cache
	ci.evictionMutex.Lock()
	defer ci.evictionMutex.Unlock()
	quarter := len(order) / 4
	var hottest, coldest uint64
	for i := range quarter {
		hottest += ci.evictionPolicy.sketch.frequency(order[i])
		coldest += ci.evictionPolicy.sketch.frequency(order[len(order)-1-i])
	}
	require.Greater(t, hottest, coldest)
}

func TestLoadCacheFrom_NonReflexiveKey(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	enc := gob.NewEncoder(&buf)
	require.NoError(t, enc.Encode(uint64(10)))
	require.NoError(t, enc.Encode(Entry[float64, int]{Key: math.NaN(), Value: 1}))
	c := Must(&Options[float64, int]{MaximumSize: 10})
	require.ErrorContains(t, LoadCacheFrom(c, &buf), "key must compare equal to itself")
	require.Zero(t, c.EstimatedSize())
}

// A snapshot that cannot be decoded fails the load, whether it ends before the maximum or in the
// middle of an entry.
func TestLoadCacheFrom_BrokenSnapshot(t *testing.T) {
	t.Parallel()

	saved := Must(&Options[int, int]{MaximumSize: 10})
	saved.Set(1, 1)
	var buf bytes.Buffer
	require.NoError(t, SaveCacheTo(saved, &buf))
	data := buf.Bytes()

	c := Must(&Options[int, int]{MaximumSize: 10})
	err := LoadCacheFrom(c, bytes.NewReader(nil))
	require.ErrorIs(t, err, io.EOF)
	require.ErrorContains(t, err, "otter: decode maximum")

	err = LoadCacheFrom(c, bytes.NewReader(data[:len(data)-1]))
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.ErrorContains(t, err, "otter: decode entry")
}

type failingWriter struct {
	err error
}

func (w failingWriter) Write([]byte) (int, error) {
	return 0, w.err
}

func TestSaveCacheTo_WriterError(t *testing.T) {
	t.Parallel()

	c := Must(&Options[int, int]{MaximumSize: 10})
	c.Set(1, 1)
	errWrite := errors.New("write failed")
	err := SaveCacheTo(c, failingWriter{err: errWrite})
	require.ErrorIs(t, err, errWrite)
	require.ErrorContains(t, err, "otter: encode maximum")
}

// A save that cannot reach the directory, create the temporary file or replace the file fails
// with the step that failed, and leaves no temporary file behind.
func TestSaveCacheToFile_Errors(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("Unix permissions")
	}
	c := Must(&Options[int, int]{MaximumSize: 10})
	c.Set(1, 1)

	t.Run("directory under a file", func(t *testing.T) {
		t.Parallel()

		file := filepath.Join(t.TempDir(), "file")
		require.NoError(t, os.WriteFile(file, nil, 0o600))
		err := SaveCacheToFile(c, filepath.Join(file, "dir", "cache.gob"))
		require.ErrorContains(t, err, "otter: stat")
	})
	t.Run("file is a directory", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		target := filepath.Join(dir, "cache.gob")
		require.NoError(t, os.MkdirAll(filepath.Join(target, "child"), 0o755))
		err := SaveCacheToFile(c, target)
		require.ErrorContains(t, err, "otter: rename")
		files, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Len(t, files, 1)
	})
	t.Run("read-only directory", func(t *testing.T) {
		t.Parallel()

		if os.Geteuid() == 0 {
			t.Skip("root ignores permissions")
		}
		dir := filepath.Join(t.TempDir(), "ro")
		require.NoError(t, os.Mkdir(dir, 0o500))
		err := SaveCacheToFile(c, filepath.Join(dir, "sub", "cache.gob"))
		require.ErrorContains(t, err, "otter: create dir")
		err = SaveCacheToFile(c, filepath.Join(dir, "cache.gob"))
		require.ErrorContains(t, err, "otter: create file")
	})
}

// A full cache can still hold zero-weight entries. Saving and loading must keep
// them even when the entry that fills the cache comes first in eviction order.
func TestLoadCacheFrom_ZeroWeightAtCapacity(t *testing.T) {
	t.Parallel()

	opts := Options[int, uint32]{
		MaximumWeight: 10,
		Weigher:       func(_ int, value uint32) uint32 { return value },
	}
	saved := Must(&opts)
	for i := range 100 {
		saved.Set(i, 0)
	}
	saved.Set(100, 10)
	var buf bytes.Buffer
	require.NoError(t, SaveCacheTo(saved, &buf))
	loaded := Must(&opts)
	require.NoError(t, LoadCacheFrom(loaded, &buf))
	require.Equal(t, 101, loaded.EstimatedSize())
}

// Encode the snapshot directly so the entry that fills the cache comes first,
// independent of eviction order. Only the destination charges for key 2.
func TestLoadCacheFrom_DifferentWeightsAtCapacity(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	enc := gob.NewEncoder(&buf)
	require.NoError(t, enc.Encode(uint64(10)))
	for i, weight := range []uint32{10, 0, 0} {
		require.NoError(t, enc.Encode(Entry[int, uint32]{Key: i + 1, Value: weight, Weight: weight}))
	}

	loaded := Must(&Options[int, uint32]{
		MaximumWeight: 10,
		Weigher: func(key int, value uint32) uint32 {
			if key == 2 {
				return 5
			}
			return value
		},
	})
	require.NoError(t, LoadCacheFrom(loaded, &buf))
	_, first := loaded.GetIfPresent(1)
	_, second := loaded.GetIfPresent(2)
	_, third := loaded.GetIfPresent(3)
	require.True(t, first)
	require.False(t, second)
	require.True(t, third)
}

func TestSaveCacheTo_DoesNotDuplicateOrDropEntriesWithRetiredDuplicate(t *testing.T) {
	t.Parallel()

	var blockNext atomic.Bool
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unlock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unlock()

	exec := &trackingExecutor{}
	weigher := func(_ int, v string) uint32 {
		return uint32(len(v))
	}
	opts := Options[int, string]{
		MaximumWeight: 4,
		Weigher:       weigher,
		OnDeletion:    func(DeletionEvent[int, string]) {},
		Executor: func(fn func()) {
			if blockNext.CompareAndSwap(true, false) {
				close(entered)
				<-release
			}
			exec.execute(fn)
		},
	}
	saved := Must(&opts)

	// Key 1 starts at weight 0 so its retired node occupies no capacity when key 1 is
	// re-inserted at weight 2 alongside key 2 (weight 2).
	saved.Set(1, "")
	saved.Set(2, "bb")
	saved.CleanUp()

	// Pause Invalidate(1) after retiring key 1's node and before its delete task reaches the
	// write buffer.
	blockNext.Store(true)
	done := make(chan struct{})
	go func() {
		defer close(done)
		saved.Invalidate(1)
	}()
	<-entered

	// Re-insert key 1 at weight 2. Both the new node and the retired node are in the policy
	// when SaveCacheTo iterates Hottest; encoding key 1 twice would charge weight 4 and drop
	// key 2 from the snapshot.
	saved.Set(1, "aa")
	saved.CleanUp()
	// Promote key 1 to protected so both nodes for key 1 are visited before key 2.
	saved.GetIfPresent(1)
	saved.GetIfPresent(1)

	var buf bytes.Buffer
	require.NoError(t, SaveCacheTo(saved, &buf))

	unlock()
	<-done
	exec.wg.Wait()

	// Verify the raw gob stream has no duplicate keys and kept key 2.
	dec := gob.NewDecoder(bytes.NewReader(buf.Bytes()))
	var maxWeight uint64
	require.NoError(t, dec.Decode(&maxWeight))
	counts := make(map[int]int)
	for {
		var entry Entry[int, string]
		err := dec.Decode(&entry)
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		counts[entry.Key]++
	}
	require.Equal(t, map[int]int{1: 1, 2: 1}, counts)

	loaded := Must(&Options[int, string]{MaximumWeight: 4, Weigher: weigher})
	require.NoError(t, LoadCacheFrom(loaded, &buf))
	v1, ok1 := loaded.GetIfPresent(1)
	v2, ok2 := loaded.GetIfPresent(2)
	require.True(t, ok1)
	require.Equal(t, "aa", v1)
	require.True(t, ok2)
	require.Equal(t, "bb", v2)
	validateCache(t, saved)
}
