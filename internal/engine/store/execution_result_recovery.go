package store

import (
	"context"
	"errors"
	"time"

	"go.opentelemetry.io/otel"
)

// ExecutionResultRecoveryStore marks abandoned accepted work without rerunning provider effects.
type ExecutionResultRecoveryStore interface {
	RecoverStaleExecutionResults(context.Context, time.Time, int) (int64, error)
}

// RecoverStaleExecutionResults finalizes abandoned rows while preserving queued or leased recovery work.
func (s *postgresStore) RecoverStaleExecutionResults(ctx context.Context, before time.Time, limit int) (int64, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.execution_result.recover_stale")
	defer span.End()
	// A fixed batch bound protects live execution writes from maintenance work.
	if limit < 1 || limit > 1000 {
		return 0, ErrExecutionResultInvalid
	}
	// Crash completion uses the same retention policy as an ordinary terminal result.
	// Abandoned running runs (or a fence already marked running before StartExecutionResult
	// committed) become indeterminate/unresolved with expires_at=NULL so a write fence is never released.
	tag, err := s.db.Exec(ctx, `WITH abandoned AS (
		SELECT id, status AS previous_status FROM fused_unified_app_results
		WHERE status IN ('queued','running') AND updated_at<$1
AND NOT EXISTS(SELECT 1 FROM fused_unified_app_recovery c WHERE c.execution_id=fused_unified_app_results.id AND c.current AND (c.ready OR c.lease_until>clock_timestamp()))
		ORDER BY updated_at, id LIMIT $2 FOR UPDATE SKIP LOCKED
	), fenced_requests AS (
		UPDATE fused_app_requests req SET
			status=CASE WHEN req.status='running' OR abandoned.previous_status='running' THEN 'unresolved' ELSE 'failed' END,
			error_code=CASE WHEN req.status='running' OR abandoned.previous_status='running' THEN 'execution_interrupted' ELSE 'runtime_unavailable' END,
			error_message='capability execution did not complete successfully',
			updated_at=NOW(),
			completed_at=CASE WHEN req.status='running' OR abandoned.previous_status='running' THEN req.completed_at ELSE NOW() END,
			expires_at=CASE WHEN req.status='running' OR abandoned.previous_status='running' THEN NULL ELSE NOW()+INTERVAL '24 hours' END
		FROM abandoned
		WHERE req.execution_id=abandoned.id AND req.status IN ('queued','running')
	)
	UPDATE fused_unified_app_results result SET
		status=CASE WHEN result.status='running' THEN 'indeterminate' ELSE 'failed' END,
		error_code=CASE WHEN result.status='running' THEN 'execution_interrupted' ELSE 'runtime_unavailable' END,
		error_message='capability execution did not complete successfully',
		updated_at=NOW(), completed_at=NOW(), expires_at=CASE WHEN $3::int=0 THEN NULL ELSE NOW()+make_interval(days=>$3) END
	FROM abandoned WHERE result.id=abandoned.id`, before, limit, s.resultRetentionDays())
	if err != nil {
		return 0, err
	}
	recovered := tag.RowsAffected()
	remaining := limit - int(recovered)
	// Stop early once the per-batch recovery budget is saturated by function execution rows.
	if remaining <= 0 {
		return recovered, nil
	}
	// Recover stale native request fences (execution_id IS NULL) into unresolved with expires_at=NULL
	// so crashed native writes preserve the write-fence invariant instead of hanging in_progress forever.
	nativeTag, err := s.db.Exec(ctx, `WITH abandoned_native AS (
		SELECT id FROM fused_app_requests
		WHERE execution_id IS NULL AND status IN ('queued','running') AND updated_at<$1
		ORDER BY updated_at, id LIMIT $2 FOR UPDATE SKIP LOCKED
	)
	UPDATE fused_app_requests req SET
		status='unresolved',
		error_code='execution_interrupted',
		error_message='capability execution did not complete successfully',
		updated_at=NOW(),
		expires_at=NULL
	FROM abandoned_native
	WHERE req.id=abandoned_native.id`, before, remaining)
	if err != nil {
		return recovered, err
	}
	return recovered + nativeTag.RowsAffected(), nil
}

// RecoverStaleExecutionResults delegates recovery only to stores with durable execution rows.
func (s *cachedStore) RecoverStaleExecutionResults(ctx context.Context, before time.Time, limit int) (int64, error) {
	repository, ok := s.Store.(ExecutionResultRecoveryStore)
	// A cache-only store cannot infer which provider effects might already have happened.
	if !ok {
		return 0, errors.New("execution result recovery is unavailable")
	}
	return repository.RecoverStaleExecutionResults(ctx, before, limit)
}

var _ ExecutionResultRecoveryStore = (*postgresStore)(nil)
var _ ExecutionResultRecoveryStore = (*cachedStore)(nil)
