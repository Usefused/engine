package db

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestEngineSchemaDefinesOperationCacheTables locks the Stage 6.2 table definitions,
// freshness window constraint, generation primary key, and indexes, and verifies
// DDL execution against PostgreSQL when DATABASE_URL is provided.
func TestEngineSchemaDefinesOperationCacheTables(t *testing.T) {
	queries := engineSchemaQueries()
	schema := strings.Join(queries, "\n")

	cacheTable := engineSchemaTable(t, "fused_operation_cache")
	assertSchemaContainsAll(t, cacheTable, "fused_operation_cache schema missing %q", []string{
		"cache_key_digest     text PRIMARY KEY",
		"account_id           uuid NOT NULL",
		"app_family_id        uuid NOT NULL",
		"app_id               uuid NOT NULL",
		"service_id           uuid NOT NULL",
		"endpoint_id          uuid NOT NULL",
		"connection_scope_key text NOT NULL",
		"policy_digest        text NOT NULL",
		"generation           bigint NOT NULL",
		"response_status      integer NOT NULL",
		"response_media_type  text NOT NULL DEFAULT 'json'",
		"encrypted_dek        text NOT NULL",
		"encrypted_response   text NOT NULL",
		"byte_count           integer NOT NULL",
		"fresh_until          timestamptz NOT NULL",
		"stale_until          timestamptz NOT NULL",
		"refresh_lease_owner  text",
		"refresh_lease_until  timestamptz",
		"CONSTRAINT chk_fused_operation_cache_window CHECK (stale_until >= fresh_until)",
		"CONSTRAINT chk_fused_operation_cache_lease CHECK ((refresh_lease_owner IS NULL) = (refresh_lease_until IS NULL))",
	})

	genTable := engineSchemaTable(t, "fused_operation_cache_generations")
	assertSchemaContainsAll(t, genTable, "fused_operation_cache_generations schema missing %q", []string{
		"connection_scope_key text NOT NULL",
		"operation_key        text NOT NULL",
		"generation           bigint NOT NULL DEFAULT 1",
		"PRIMARY KEY (connection_scope_key, operation_key)",
	})

	assertSchemaContainsAll(t, schema, "operation cache index missing %q", []string{
		"ON fused_operation_cache(stale_until, cache_key_digest)",
		"idx_fused_operation_cache_conn_scope",
	})

	dbURL := os.Getenv("DATABASE_URL")
	// Skip live DDL assertion only when no test database is configured.
	if dbURL == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool, err := InitEnginePostgres(ctx, dbURL)
	if err != nil {
		t.Fatalf("InitEnginePostgres: %v", err)
	}
	defer pool.Close()

	// Verify the window CHECK constraint rejects stale_until < fresh_until.
	keyDigest := strings.Repeat("f", 64)
	now := time.Now().UTC()
	_, err = pool.Exec(ctx, `
		INSERT INTO fused_operation_cache (
			cache_key_digest, account_id, app_family_id, app_id, service_id, endpoint_id,
			connection_scope_key, policy_digest, generation, response_status, response_media_type,
			encrypted_dek, encrypted_response, byte_count, fresh_until, stale_until
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,1,200,'json','dek','ct',2,$9,$10)`,
		keyDigest, uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(),
		strings.Repeat("a", 64), strings.Repeat("b", 64), now.Add(time.Minute), now,
	)
	// Clean up if a broken schema unexpectedly accepted the invalid window row.
	if err == nil {
		_, _ = pool.Exec(ctx, `DELETE FROM fused_operation_cache WHERE cache_key_digest = $1`, keyDigest)
		t.Fatal("expected chk_fused_operation_cache_window to reject stale_until < fresh_until")
	}

	// Verify the paired lease CHECK constraint rejects partial lease state (owner without expiry or vice versa).
	leaseCases := []struct {
		name  string
		owner any
		until any
	}{
		{name: "owner_without_until", owner: "replica-a", until: nil},
		{name: "until_without_owner", owner: nil, until: now.Add(time.Minute)},
	}
	for _, tc := range leaseCases {
		_, err = pool.Exec(ctx, `
			INSERT INTO fused_operation_cache (
				cache_key_digest, account_id, app_family_id, app_id, service_id, endpoint_id,
				connection_scope_key, policy_digest, generation, response_status, response_media_type,
				encrypted_dek, encrypted_response, byte_count, fresh_until, stale_until,
				refresh_lease_owner, refresh_lease_until
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,1,200,'json','dek','ct',2,$9,$10,$11,$12)`,
			keyDigest, uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(),
			strings.Repeat("a", 64), strings.Repeat("b", 64), now, now.Add(time.Minute),
			tc.owner, tc.until,
		)
		// Clean up if a broken schema accepted an unpaired lease row.
		if err == nil {
			_, _ = pool.Exec(ctx, `DELETE FROM fused_operation_cache WHERE cache_key_digest = $1`, keyDigest)
			t.Fatalf("expected chk_fused_operation_cache_lease to reject %s", tc.name)
		}
	}
}
