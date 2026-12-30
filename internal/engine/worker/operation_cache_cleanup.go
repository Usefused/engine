package worker

import (
	"context"
	"log/slog"
	"time"
)

const (
	// defaultOperationCacheCleanupInterval governs how frequently expired fused_operation_cache rows are pruned.
	defaultOperationCacheCleanupInterval = time.Minute
	// defaultOperationCacheCleanupBatchSize bounds each delete statement to prevent long table locks.
	defaultOperationCacheCleanupBatchSize = 500
)

// operationCacheCleanupStore deletes expired durable operation cache entries in bounded batches.
type operationCacheCleanupStore interface {
	DeleteExpiredOperationCacheEntries(context.Context, time.Time, int) (int64, error)
}

// OperationCacheCleanupWorker periodically prunes expired rows from fused_operation_cache
// so stale encrypted responses do not accumulate unboundedly in PostgreSQL.
type OperationCacheCleanupWorker struct {
	lifecycle *workerLifecycle
}

// StartOperationCacheCleanupWorker starts periodic bounded pruning of expired durable
// operation cache rows using default interval and batch size when non-positive values are passed.
func StartOperationCacheCleanupWorker(
	ctx context.Context,
	store operationCacheCleanupStore,
	interval time.Duration,
	batchSize int,
) *OperationCacheCleanupWorker {
	// Skip worker startup cleanly when no durable operation cache store is configured.
	if store == nil {
		return nil
	}
	// Apply safe default sweep interval when callers omit or pass a non-positive duration.
	if interval <= 0 {
		interval = defaultOperationCacheCleanupInterval
	}
	// Apply bounded default batch size to keep per-sweep delete transactions short.
	if batchSize <= 0 {
		batchSize = defaultOperationCacheCleanupBatchSize
	}
	workerCtx, lifecycle := newStartedLifecycle(ctx)
	w := &OperationCacheCleanupWorker{lifecycle: lifecycle}
	go w.run(workerCtx, store, interval, batchSize)
	return w
}

// Stop cancels periodic cache cleanup passes and waits for any in-flight batch to finish.
func (w *OperationCacheCleanupWorker) Stop(ctx context.Context) {
	// Guard against nil receivers when cache cleanup was skipped during startup.
	if w == nil {
		return
	}
	w.lifecycle.stop(ctx)
}

// run performs an immediate initial pruning sweep and then repeats on each tick until cancelled.
func (w *OperationCacheCleanupWorker) run(
	ctx context.Context,
	store operationCacheCleanupStore,
	interval time.Duration,
	batchSize int,
) {
	defer close(w.lifecycle.done)
	cleanupExpiredOperationCachePass(ctx, store, time.Now().UTC(), batchSize)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			cleanupExpiredOperationCachePass(ctx, store, now.UTC(), batchSize)
		}
	}
}

// cleanupExpiredOperationCachePass drains all expired operation cache rows in bounded batches
// without recording encrypted response details or aborting future sweeps on transient DB errors.
func cleanupExpiredOperationCachePass(
	ctx context.Context,
	store operationCacheCleanupStore,
	now time.Time,
	batchSize int,
) {
	drainRetentionBatches(
		ctx,
		"engine.operation_cache.cleanup",
		"operation_cache.deleted_count",
		batchSize,
		func(batchCtx context.Context) (int64, error) {
			return store.DeleteExpiredOperationCacheEntries(batchCtx, now, batchSize)
		},
		func(batchCtx context.Context, err error) bool {
			slog.WarnContext(batchCtx, "Failed to delete expired operation cache entries", slog.Any("error", err))
			return false
		},
	)
}
