package filesystem

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A walk that fails part of the way through has only counted some of the files,
// so it must not lower the cached usage.
func TestFailedDiskUsageWalkDoesNotLowerUsage(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })

	fs.unixFS.SetUsage(12345)
	require.NoError(t, os.RemoveAll(filepath.Join(rfs.root, "server")))

	_, err := fs.DiskUsage(false)
	require.Error(t, err)
	assert.Equal(t, int64(12345), fs.CachedUsage())
}

// A caller that found the cache stale and waited for another walk to finish
// uses that walk's result instead of walking the disk again.
func TestQueuedDiskUsageLookupUsesRefreshedCache(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })

	require.NoError(t, rfs.CreateServerFile("a", randomData(t, 4096)))

	// Hold the lookup lock so that the caller sees a stale cache and waits.
	fs.lookupMu.Lock()
	done := make(chan error, 1)
	go func() {
		_, err := fs.DiskUsage(false)
		done <- err
	}()
	time.Sleep(100 * time.Millisecond)

	// While the caller waits, another walk finishes and refreshes the cache.
	fs.lastLookupTime.Set(time.Now())
	fs.unixFS.SetUsage(12345)
	fs.lookupMu.Unlock()

	require.NoError(t, <-done)
	assert.Equal(t, int64(12345), fs.CachedUsage())
}

// Gobia: a cached usage that is too high (files removed outside Wings since the last walk) must not refuse a check that
// needs an accurate answer, such as a server start: the disk is counted again and the cache corrected.
func TestStaleHighUsageIsRecountedBeforeRefusing(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })
	fs.SetDiskLimit(1 << 20)

	require.NoError(t, rfs.CreateServerFile("big", randomData(t, 2<<20)))
	_, err := fs.updateCachedDiskUsage()
	require.NoError(t, err)
	require.False(t, fs.HasSpaceAvailable(true), "2 MiB over a 1 MiB limit")

	// Removed outside Wings, still inside disk_check_interval: the cache says 2 MiB.
	require.NoError(t, os.Remove(filepath.Join(rfs.root, "server", "big")))
	fs.lastLookupTime.Set(time.Now().Add(-10 * time.Second))
	require.False(t, fs.HasSpaceAvailable(true), "a stale value may still refuse callers that accept one")

	require.NoError(t, fs.HasSpaceErr(false))
	assert.Equal(t, int64(0), fs.CachedUsage(), "the recount corrects the cache")
	assert.True(t, fs.HasSpaceAvailable(true))
}

// A server that really is over its limit is still refused after the recount, and a refusal right after a walk does not
// walk again.
func TestRealOverLimitStillRefusedAndRecountIsThrottled(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })
	fs.SetDiskLimit(1 << 20)

	require.NoError(t, rfs.CreateServerFile("big", randomData(t, 2<<20)))
	fs.lastLookupTime.Set(time.Now().Add(-10 * time.Second))
	fs.unixFS.SetUsage(2 << 20)
	require.Error(t, fs.HasSpaceErr(false))
	walked := fs.lastLookupTime.Get()
	require.WithinDuration(t, time.Now(), walked, time.Second, "the refusal recounted")

	require.Error(t, fs.HasSpaceErr(false))
	assert.Equal(t, walked, fs.lastLookupTime.Get(), "no second walk within the recount interval")
}
