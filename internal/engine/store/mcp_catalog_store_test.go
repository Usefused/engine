package store

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/mcpcatalog"
	"github.com/google/uuid"
)

// TestMCPCatalogPersistence exercises real PostgreSQL bucket-scoped promotion, isolation, expiry, retry, and concurrent apply.
func TestMCPCatalogPersistence(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	// PostgreSQL integration tests require an explicit disposable database supplied by the test runner.
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx := context.Background()
	pool := isolatedBootstrapPool(t, ctx, dsn)
	defer pool.Close()
	repository := NewPostgresStore(pool)
	catalogs := repository.(MCPCatalogStore)

	bucketA, err := repository.CreateBucket(ctx, "team-a", false)
	// Abort setup if fixture bucket A cannot be created.
	if err != nil {
		t.Fatal(err)
	}
	bucketB, err := repository.CreateBucket(ctx, "team-b", false)
	// Abort setup if fixture bucket B cannot be created.
	if err != nil {
		t.Fatal(err)
	}

	scope := MCPCatalogScope{BucketID: bucketA.ID, ServiceID: uuid.New(), VersionID: uuid.New()}
	// Ensure active workspace service version exists before saving drafts.
	if err := repository.AddWorkspaceServiceVersion(ctx, scope.ServiceID, "fixture", "1", scope.VersionID, "Fixture", uuid.Nil); err != nil {
		t.Fatal(err)
	}
	draft := catalogTestDraft()
	// Save initial unpromoted draft for bucket A.
	if err := catalogs.SaveMCPCatalogDraft(ctx, scope, draft); err != nil {
		t.Fatal(err)
	}
	// Discovery alone must not change the saved bucket catalog.
	if got, err := catalogs.GetMCPCatalog(ctx, scope); err != nil || got != nil {
		t.Fatalf("preview published prematurely: %+v %v", got, err)
	}
	foreign := scope
	foreign.BucketID = bucketB.ID
	// An opaque draft ID must never cross bucket isolation boundaries.
	if _, err := catalogs.GetMCPCatalogDraft(ctx, foreign, draft.ID); !errors.Is(err, ErrMCPCatalogConflict) {
		t.Fatalf("foreign bucket draft visible: %v", err)
	}
	saved, err := catalogs.ApplyMCPCatalogDraft(ctx, scope, draft.ID)
	// Applying the reviewed draft promotes it for bucket A.
	if err != nil || saved.ID != draft.ID {
		t.Fatalf("apply=%+v %v", saved, err)
	}
	fresh := NewPostgresStore(pool).(MCPCatalogStore)
	// Fresh store instances confirm durability across restarts.
	if got, err := fresh.GetMCPCatalog(ctx, scope); err != nil || got == nil || got.ID != draft.ID {
		t.Fatalf("reload=%+v %v", got, err)
	}
	// Bucket B must remain isolated with no catalog.
	if got, err := fresh.GetMCPCatalog(ctx, foreign); err != nil || got != nil {
		t.Fatalf("foreign bucket catalog=%+v %v", got, err)
	}
	// ListBucketMCPCatalogs enumerates synced bucket snapshots cleanly.
	listed, err := fresh.ListBucketMCPCatalogs(ctx, scope.ServiceID, scope.VersionID)
	if err != nil || len(listed) != 1 || listed[0].BucketID != bucketA.ID {
		t.Fatalf("listed=%+v err=%v", listed, err)
	}
	// Retrying the current approval must be idempotent.
	if _, err := fresh.ApplyMCPCatalogDraft(ctx, scope, draft.ID); err != nil {
		t.Fatalf("idempotent retry=%v", err)
	}
	expired := catalogTestDraft()
	expired.BaseID = &draft.ID
	expired.ExpiresAt = time.Now().Add(-time.Minute)
	// Expired draft saves cleanly for test verification.
	if err := catalogs.SaveMCPCatalogDraft(ctx, scope, expired); err != nil {
		t.Fatal(err)
	}
	// Applying an expired draft must fail closed with ErrMCPCatalogConflict.
	if _, err := catalogs.ApplyMCPCatalogDraft(ctx, scope, expired.ID); !errors.Is(err, ErrMCPCatalogConflict) {
		t.Fatalf("expired apply=%v", err)
	}
	next := catalogTestDraft()
	next.BaseID = &draft.ID
	// Save valid successor draft.
	if err := catalogs.SaveMCPCatalogDraft(ctx, scope, next); err != nil {
		t.Fatal(err)
	}
	var wait sync.WaitGroup
	errs := make(chan error, 2)
	// Concurrent promotion of the same draft resolves deterministically.
	for range 2 {
		wait.Add(1)
		go func() { defer wait.Done(); _, applyErr := catalogs.ApplyMCPCatalogDraft(ctx, scope, next.ID); errs <- applyErr }()
	}
	wait.Wait()
	close(errs)
	for applyErr := range errs {
		// Both concurrent callers must observe success.
		if applyErr != nil {
			t.Fatal(applyErr)
		}
	}
	// Re-applying superseded draft must fail closed.
	if _, err := catalogs.ApplyMCPCatalogDraft(ctx, scope, draft.ID); !errors.Is(err, ErrMCPCatalogConflict) {
		t.Fatalf("old draft rolled back head: %v", err)
	}
	stale := catalogTestDraft()
	stale.BaseID = &draft.ID
	// Saving a draft against a superseded base must fail closed.
	if err := catalogs.SaveMCPCatalogDraft(ctx, scope, stale); !errors.Is(err, ErrMCPCatalogConflict) {
		t.Fatalf("stale discovery=%v", err)
	}
}

// catalogTestDraft supplies bounded credential-free definitions with a valid review lifetime.
func catalogTestDraft() MCPCatalogDraft {
	return MCPCatalogDraft{
		MCPCatalogSnapshot: MCPCatalogSnapshot{
			ID:        uuid.New(),
			URL:       "https://example.com/mcp",
			CreatedAt: time.Now(),
			Catalog: mcpcatalog.Catalog{
				ProtocolVersion: "2026-07-28",
				Server:          mcpcatalog.ServerInfo{Name: "fixture", Version: "1"},
			},
		},
		ExpiresAt: time.Now().Add(time.Minute),
	}
}
