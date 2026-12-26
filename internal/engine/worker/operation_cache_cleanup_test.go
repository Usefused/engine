package worker

import (
	"context"
	"errors"
	"testing"
	"time"
)

// fakeCleanupStoreWithOperationCache implements both core cleanup and optional operation cache sweeps.
type fakeCleanupStoreWithOperationCache struct {
	cacheCalls int
	cacheErr   error
}

// RecoverStaleExecutionResults is a no-op stub for testing optional cache sweep wiring.
func (f *fakeCleanupStoreWithOperationCache) RecoverStaleExecutionResults(context.Context, time.Time, int) (int64, error) {
	return 0, nil
}

// DeleteExpiredReplayEvidence is a no-op stub for testing optional cache sweep wiring.
func (f *fakeCleanupStoreWithOperationCache) DeleteExpiredReplayEvidence(context.Context, time.Time, int) (int64, error) {
	return 0, nil
}

// DeleteExpiredExecutionResults is a no-op stub for testing optional cache sweep wiring.
func (f *fakeCleanupStoreWithOperationCache) DeleteExpiredExecutionResults(context.Context, time.Time, int) (int64, error) {
	return 0, nil
}

// DeleteExpiredOperationCacheEntries records invocation and returns the configured error.
func (f *fakeCleanupStoreWithOperationCache) DeleteExpiredOperationCacheEntries(context.Context, time.Time, int) (int64, error) {
	f.cacheCalls++
	return 0, f.cacheErr
}

// TestOperationCacheCleanupNonFatal verifies the cleanup pass invokes expired cache sweeping
// and stays non-fatal when the cache sweep returns an error.
func TestOperationCacheCleanupNonFatal(t *testing.T) {
	repo := &fakeCleanupStoreWithOperationCache{cacheErr: errors.New("cache sweep failure")}
	cleanupUnifiedAppPass(context.Background(), repo, time.Now().UTC())
	if repo.cacheCalls != 1 {
		t.Fatalf("expected 1 operation cache cleanup call, got %d", repo.cacheCalls)
	}
}
