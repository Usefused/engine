package cmd

import (
	"context"
	"errors"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/engine/worker"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
)

var errBackgroundStoreCapability = errors.New("background database capability is unavailable")

// backgroundDatabaseGate prevents independently scheduled maintenance jobs
// from opening multiple connections at the same instant. Foreground request
// paths deliberately keep the original store so traffic can expand the pool.
type backgroundDatabaseGate struct {
	available chan struct{}
}

// newBackgroundDatabaseGate constructs a single-permit semaphore gate for background probes.
func newBackgroundDatabaseGate() *backgroundDatabaseGate {
	available := make(chan struct{}, 1)
	available <- struct{}{}
	return &backgroundDatabaseGate{available: available}
}

// run executes operation while holding the shared single-permit probe gate.
func (g *backgroundDatabaseGate) run(ctx context.Context, operation func() error) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-g.available:
	}
	defer func() { g.available <- struct{}{} }()
	return operation()
}

// backgroundDatabaseValue runs a value-returning probe inside the shared serialization gate.
func backgroundDatabaseValue[T any](ctx context.Context, gate *backgroundDatabaseGate, operation func() (T, error)) (T, error) {
	var result T
	err := gate.run(ctx, func() error {
		var err error
		result, err = operation()
		return err
	})
	return result, err
}

// serializedBackgroundStore gates only short scheduled probes. Once a worker
// finds real work, its mutations and Registry calls bypass the gate. Historical
// insight discovery also bypasses it: finding distinct unprojected services can
// scan the full receipt history even when the resulting service page is small.
type serializedBackgroundStore struct {
	store.Store
	gate           *backgroundDatabaseGate
	revisionLoader accesscontrol.AuthorizationRevisionLoader
	usageReports   worker.RuntimeUsageReportStore
	authRefresh    worker.ConnectedAuthRefreshStore
}

// newSerializedBackgroundStore discovers optional worker capabilities once and
// applies one shared gate only to their short scheduled database probes.
func newSerializedBackgroundStore(source store.Store) *serializedBackgroundStore {
	revisionLoader, _ := source.(accesscontrol.AuthorizationRevisionLoader)
	usageReports, _ := source.(worker.RuntimeUsageReportStore)
	authRefresh, _ := source.(worker.ConnectedAuthRefreshStore)
	return &serializedBackgroundStore{
		Store: source, gate: newBackgroundDatabaseGate(), revisionLoader: revisionLoader,
		usageReports: usageReports, authRefresh: authRefresh,
	}
}

// connectedAuthRefreshCapability returns the gated claim view only when the
// wrapped Engine store can actually persist cross-replica refresh leases.
func (s *serializedBackgroundStore) connectedAuthRefreshCapability() (worker.ConnectedAuthRefreshStore, error) {
	// Fail startup rather than silently deferring missing refresh lease persistence.
	if s == nil || s.authRefresh == nil {
		return nil, errBackgroundStoreCapability
	}
	return s, nil
}

// LoadAuthorizationRevision polls the current workspace RBAC revision through the probe gate.
func (s *serializedBackgroundStore) LoadAuthorizationRevision(ctx context.Context) (int64, error) {
	// Reject polling when the backing store cannot report revisions.
	if s.revisionLoader == nil {
		return 0, errBackgroundStoreCapability
	}
	return backgroundDatabaseValue(ctx, s.gate, func() (int64, error) {
		return s.revisionLoader.LoadAuthorizationRevision(ctx)
	})
}

// ListPendingRuntimeUsageReports fetches pending usage reports through the probe gate.
func (s *serializedBackgroundStore) ListPendingRuntimeUsageReports(ctx context.Context, limit int) ([]models.EngineUsageReport, error) {
	// Fail cleanly when usage reporting storage is unavailable.
	if s.usageReports == nil {
		return nil, errBackgroundStoreCapability
	}
	return backgroundDatabaseValue(ctx, s.gate, func() ([]models.EngineUsageReport, error) {
		return s.usageReports.ListPendingRuntimeUsageReports(ctx, limit)
	})
}

// MarkRuntimeUsageReportsFlushed marks flushed usage records outside the probe gate.
func (s *serializedBackgroundStore) MarkRuntimeUsageReportsFlushed(ctx context.Context, reportIDs []uuid.UUID, flushedAt time.Time) error {
	// Fail cleanly when usage reporting storage is unavailable.
	if s.usageReports == nil {
		return errBackgroundStoreCapability
	}
	return s.usageReports.MarkRuntimeUsageReportsFlushed(ctx, reportIDs, flushedAt)
}

// ClaimAuthConnectionsForRefresh serializes only the due-row discovery and
// lease claim; token-provider calls and completion writes bypass this gate.
func (s *serializedBackgroundStore) ClaimAuthConnectionsForRefresh(ctx context.Context, cutoff, passStartedAt, now, leaseExpiresAt time.Time, limit int) ([]store.AuthConnectionRefreshClaim, error) {
	// Fail cleanly when connected-auth refresh lease persistence is unavailable.
	if s.authRefresh == nil {
		return nil, errBackgroundStoreCapability
	}
	return backgroundDatabaseValue(ctx, s.gate, func() ([]store.AuthConnectionRefreshClaim, error) {
		return s.authRefresh.ClaimAuthConnectionsForRefresh(ctx, cutoff, passStartedAt, now, leaseExpiresAt, limit)
	})
}

// ListUnprojectedPublicInsightServiceIDs keeps the potentially long history scan
// outside the short-probe gate so it cannot exhaust usage reporting's deadline
// or delay authorization polling. The shared database pool still bounds connections.
func (s *serializedBackgroundStore) ListUnprojectedPublicInsightServiceIDs(ctx context.Context, before time.Time, limit int) ([]uuid.UUID, error) {
	return s.Store.ListUnprojectedPublicInsightServiceIDs(ctx, before, limit)
}

// ListPendingPublicServiceInsightReports fetches pending insight rows through the probe gate.
func (s *serializedBackgroundStore) ListPendingPublicServiceInsightReports(ctx context.Context, limit int, now time.Time) ([]models.PublicServiceInsightReport, error) {
	return backgroundDatabaseValue(ctx, s.gate, func() ([]models.PublicServiceInsightReport, error) {
		return s.Store.ListPendingPublicServiceInsightReports(ctx, limit, now)
	})
}
