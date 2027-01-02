package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/shared/db"
	"github.com/google/uuid"
)

// openOperationCacheTestStore connects to DATABASE_URL, returns a store and test master key,
// and registers pool closure. Fixture deletion is handled separately by cleanupOperationCacheRows.
func openOperationCacheTestStore(t *testing.T) (*postgresStore, []byte) {
	t.Helper()
	dbURL := os.Getenv("DATABASE_URL")
	// Skip only when DATABASE_URL is absent in offline unit runs.
	if dbURL == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool, err := db.InitEnginePostgres(ctx, dbURL)
	// Abort if PostgreSQL bootstrap cannot complete.
	if err != nil {
		t.Fatalf("InitEnginePostgres: %v", err)
	}
	t.Cleanup(pool.Close)
	repo := NewPostgresStore(pool).(*postgresStore)
	key := bytes.Repeat([]byte{9}, 32)
	return repo, key
}

// newTestOperationCacheEntry builds a valid encrypted service-level cache fixture entry.
func newTestOperationCacheEntry(keyDigest, scopeKey string, now time.Time, ttl, stale time.Duration, body string) OperationCacheEntry {
	return OperationCacheEntry{
		CacheKeyDigest:     keyDigest,
		AccountID:          uuid.New(),
		ServiceID:          uuid.New(),
		EndpointID:         uuid.New(),
		ConnectionScopeKey: scopeKey,
		PolicyDigest:       strings.Repeat("b", 64),
		ResponseStatus:     200,
		ResponseMediaType:  "json",
		Response:           json.RawMessage(body),
		FreshUntil:         now.Add(ttl),
		StaleUntil:         now.Add(ttl + stale),
	}
}

// cleanupOperationCacheRows deletes fixture cache entries and generation rows after a test completes.
func cleanupOperationCacheRows(t *testing.T, repo *postgresStore, keyDigests []string, scopeKey string) {
	t.Helper()
	t.Cleanup(func() {
		ctx := context.Background()
		for _, d := range keyDigests {
			_, _ = repo.db.Exec(ctx, `DELETE FROM fused_operation_cache WHERE cache_key_digest = $1`, d)
		}
		_, _ = repo.db.Exec(ctx, `DELETE FROM fused_operation_cache_generations WHERE connection_scope_key = $1`, scopeKey)
	})
}

// TestOperationCacheWriteValidation verifies offline validation catches missing keys, invalid digests,
// missing UUIDs, non-positive generations, reversed freshness windows, and empty responses.
func TestOperationCacheWriteValidation(t *testing.T) {
	now := time.Now().UTC()
	validDigest := strings.Repeat("a", 64)
	masterKey := bytes.Repeat([]byte{5}, 32)
	valid := newTestOperationCacheEntry(validDigest, "scope-1", now, time.Minute, time.Minute, `{"ok":true}`)

	// Valid service-level cache entry must pass write validation cleanly.
	if err := validateOperationCacheWrite(valid, 1, "svc:get", masterKey); err != nil {
		t.Fatalf("expected valid entry to pass, got %v", err)
	}
	// Missing master key must fail closed with ErrOperationCacheKeyRequired.
	if err := validateOperationCacheWrite(valid, 1, "svc:get", nil); !errors.Is(err, ErrOperationCacheKeyRequired) {
		t.Fatalf("missing key err = %v, want ErrOperationCacheKeyRequired", err)
	}

	badUpper := valid
	badUpper.CacheKeyDigest = strings.Repeat("A", 64)
	badAccount := valid
	badAccount.AccountID = uuid.Nil
	badWindow := valid
	badWindow.StaleUntil = valid.FreshUntil.Add(-time.Second)
	badBody := valid
	badBody.Response = nil

	for _, tc := range []struct {
		name  string
		entry OperationCacheEntry
		gen   int64
		opKey string
	}{
		{name: "uppercase_digest", entry: badUpper, gen: 1, opKey: "svc:get"},
		{name: "nil_account", entry: badAccount, gen: 1, opKey: "svc:get"},
		{name: "zero_generation", entry: valid, gen: 0, opKey: "svc:get"},
		{name: "empty_op_key", entry: valid, gen: 1, opKey: "   "},
		{name: "reversed_window", entry: badWindow, gen: 1, opKey: "svc:get"},
		{name: "empty_body", entry: badBody, gen: 1, opKey: "svc:get"},
	} {
		// Every invalid field combination must fail closed with ErrOperationCacheInvalid.
		if err := validateOperationCacheWrite(tc.entry, tc.gen, tc.opKey, masterKey); !errors.Is(err, ErrOperationCacheInvalid) {
			t.Fatalf("%s: got %v, want ErrOperationCacheInvalid", tc.name, err)
		}
	}
}

// TestOperationCacheStore_EncryptAndGenerationCAS verifies DEK encryption, fail-closed key handling,
// cachedStore delegation, and that a stale write cannot repopulate cache after a generation advance.
func TestOperationCacheStore_EncryptAndGenerationCAS(t *testing.T) {
	repo, masterKey := openOperationCacheTestStore(t)
	cached := NewCachedStore(repo, nil).(OperationCacheStore)
	ctx := context.Background()

	scopeKey := "scope-" + uuid.NewString()
	opKey := "svc:getIssue"
	// Use a valid 64-hex digest derived deterministically from a UUID pair.
	keyDigest := strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
	cleanupOperationCacheRows(t, repo, []string{keyDigest}, scopeKey)

	// Missing key must fail closed on both read and write.
	if _, err := cached.GetOperationCacheEntry(ctx, keyDigest, nil); !errors.Is(err, ErrOperationCacheKeyRequired) {
		t.Fatalf("expected ErrOperationCacheKeyRequired on read, got %v", err)
	}
	if _, err := cached.GetOperationCacheEntry(ctx, keyDigest, masterKey); !errors.Is(err, ErrOperationCacheMiss) {
		t.Fatalf("expected ErrOperationCacheMiss on cold read, got %v", err)
	}

	// Implicit generation before any row exists is 1.
	gen, err := cached.GetOperationCacheGeneration(ctx, scopeKey, opKey)
	if err != nil || gen != 1 {
		t.Fatalf("expected implicit generation 1, got %d err=%v", gen, err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	entry := newTestOperationCacheEntry(keyDigest, scopeKey, now, time.Minute, 2*time.Minute, `{"secret":"tok_live_xyz"}`)
	written, err := cached.PutOperationCacheEntryIfGenerationMatches(ctx, entry, 1, opKey, masterKey)
	if err != nil || !written {
		t.Fatalf("expected generation-1 write to succeed, written=%v err=%v", written, err)
	}

	// Raw ciphertext persisted in PostgreSQL must not expose plaintext response content.
	var storedCipher, storedDEK string
	if err := repo.db.QueryRow(ctx, `SELECT encrypted_dek, encrypted_response FROM fused_operation_cache WHERE cache_key_digest = $1`, keyDigest).Scan(&storedDEK, &storedCipher); err != nil {
		t.Fatalf("inspect raw ciphertext: %v", err)
	}
	if strings.Contains(storedCipher, "tok_live_xyz") || strings.Contains(storedDEK, "tok_live_xyz") {
		t.Fatal("operation cache stored plaintext response data")
	}

	// Decrypting with the right key succeeds; wrong key fails closed.
	got, err := cached.GetOperationCacheEntry(ctx, keyDigest, masterKey)
	if err != nil {
		t.Fatalf("GetOperationCacheEntry: %v", err)
	}
	if got.Generation != 1 || string(got.Response) != `{"secret":"tok_live_xyz"}` {
		t.Fatalf("unexpected decrypted entry: gen=%d body=%s", got.Generation, got.Response)
	}
	if _, err := cached.GetOperationCacheEntry(ctx, keyDigest, bytes.Repeat([]byte{3}, 32)); err == nil {
		t.Fatal("wrong master key must fail decryption")
	}

	// First bump moves directly from implicit 1 to 2.
	bumped, err := cached.AdvanceOperationCacheGeneration(ctx, scopeKey, []string{opKey, opKey})
	if err != nil {
		t.Fatalf("AdvanceOperationCacheGeneration: %v", err)
	}
	if bumped[opKey] != 2 {
		t.Fatalf("expected first generation bump to 2, got %d", bumped[opKey])
	}

	// Stale reader that started at generation 1 must NOT repopulate after generation moved to 2.
	staleEntry := newTestOperationCacheEntry(keyDigest, scopeKey, now, time.Minute, 2*time.Minute, `{"stale":"old"}`)
	wroteStale, err := cached.PutOperationCacheEntryIfGenerationMatches(ctx, staleEntry, 1, opKey, masterKey)
	if err != nil || wroteStale {
		t.Fatalf("stale generation write must be rejected, wrote=%v err=%v", wroteStale, err)
	}
	afterReject, err := cached.GetOperationCacheEntry(ctx, keyDigest, masterKey)
	if err != nil || string(afterReject.Response) != `{"secret":"tok_live_xyz"}` {
		t.Fatalf("rejected stale write modified stored entry: %v %s", err, afterReject.Response)
	}

	// Reader starting at current generation 2 commits cleanly.
	freshEntry := newTestOperationCacheEntry(keyDigest, scopeKey, now, time.Minute, 2*time.Minute, `{"fresh":"new"}`)
	wroteFresh, err := cached.PutOperationCacheEntryIfGenerationMatches(ctx, freshEntry, 2, opKey, masterKey)
	if err != nil || !wroteFresh {
		t.Fatalf("current generation write must succeed, wrote=%v err=%v", wroteFresh, err)
	}
	afterFresh, err := cached.GetOperationCacheEntry(ctx, keyDigest, masterKey)
	if err != nil || afterFresh.Generation != 2 || string(afterFresh.Response) != `{"fresh":"new"}` {
		t.Fatalf("expected gen=2 fresh value, got gen=%d body=%s err=%v", afterFresh.Generation, afterFresh.Response, err)
	}
}

// TestOperationCacheStore_RefreshLeaseAndExpiry verifies atomic single-owner refresh leases,
// owner-scoped release, expired-lease takeover, and bounded expired-row deletion.
func TestOperationCacheStore_RefreshLeaseAndExpiry(t *testing.T) {
	repo, masterKey := openOperationCacheTestStore(t)
	ctx := context.Background()

	scopeKey := "lease-scope-" + uuid.NewString()
	opKey := "svc:listItems"
	keyDigest := strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
	expiredDigest := strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
	cleanupOperationCacheRows(t, repo, []string{keyDigest, expiredDigest}, scopeKey)

	now := time.Now().UTC()
	entry := newTestOperationCacheEntry(keyDigest, scopeKey, now, time.Minute, 5*time.Minute, `{"ok":true}`)
	if ok, err := repo.PutOperationCacheEntryIfGenerationMatches(ctx, entry, 1, opKey, masterKey); err != nil || !ok {
		t.Fatalf("seed lease entry: ok=%v err=%v", ok, err)
	}

	// Two concurrent replicas race for the refresh lease; exactly one must win.
	var wg sync.WaitGroup
	wins := make(chan string, 2)
	for _, owner := range []string{"replica-a", "replica-b"} {
		wg.Add(1)
		go func(o string) {
			defer wg.Done()
			won, err := repo.TryAcquireOperationCacheRefreshLease(ctx, keyDigest, o, now, now.Add(30*time.Second))
			if err != nil {
				t.Errorf("lease acquire %s: %v", o, err)
				return
			}
			if won {
				wins <- o
			}
		}(owner)
	}
	wg.Wait()
	close(wins)
	var winners []string
	for w := range wins {
		winners = append(winners, w)
	}
	if len(winners) != 1 {
		t.Fatalf("expected exactly 1 lease winner, got %v", winners)
	}
	winner := winners[0]
	loser := "replica-b"
	if winner == "replica-b" {
		loser = "replica-a"
	}

	// Non-owner release must not clear the active lease.
	if err := repo.ReleaseOperationCacheRefreshLease(ctx, keyDigest, loser); err != nil {
		t.Fatalf("loser release: %v", err)
	}
	if won, err := repo.TryAcquireOperationCacheRefreshLease(ctx, keyDigest, loser, now.Add(5*time.Second), now.Add(35*time.Second)); err != nil || won {
		t.Fatalf("non-owner release must not steal active lease, won=%v err=%v", won, err)
	}

	// Once expired, another replica may acquire the lease cleanly.
	if won, err := repo.TryAcquireOperationCacheRefreshLease(ctx, keyDigest, loser, now.Add(31*time.Second), now.Add(61*time.Second)); err != nil || !won {
		t.Fatalf("expired lease must be acquirable, won=%v err=%v", won, err)
	}

	// Seed an expired row beyond stale_until and verify bounded deletion removes only expired rows.
	expiredEntry := newTestOperationCacheEntry(expiredDigest, scopeKey, now.Add(-10*time.Minute), time.Minute, time.Minute, `{"old":true}`)
	if ok, err := repo.PutOperationCacheEntryIfGenerationMatches(ctx, expiredEntry, 1, opKey, masterKey); err != nil || !ok {
		t.Fatalf("seed expired entry: ok=%v err=%v", ok, err)
	}
	if _, err := repo.DeleteExpiredOperationCacheEntries(ctx, now, 0); !errors.Is(err, ErrOperationCacheInvalid) {
		t.Fatalf("expected invalid limit error for 0, got %v", err)
	}
	deleted, err := repo.DeleteExpiredOperationCacheEntries(ctx, now, 100)
	if err != nil || deleted < 1 {
		t.Fatalf("expected expired entry deletion >= 1, got deleted=%d err=%v", deleted, err)
	}
	if _, err := repo.GetOperationCacheEntry(ctx, expiredDigest, masterKey); !errors.Is(err, ErrOperationCacheMiss) {
		t.Fatalf("expected expired row deleted, got err=%v", err)
	}
	if _, err := repo.GetOperationCacheEntry(ctx, keyDigest, masterKey); err != nil {
		t.Fatalf("expected unexpired row retained, got err=%v", err)
	}
}

// TestOperationCacheStore_TrimmingAndZeroLengthLease verifies that padded scope/operation/owner
// strings are trimmed before SQL and zero-length refresh leases (leaseUntil == now) are rejected.
func TestOperationCacheStore_TrimmingAndZeroLengthLease(t *testing.T) {
	repo, masterKey := openOperationCacheTestStore(t)
	ctx := context.Background()

	scopeKey := "trim-scope-" + uuid.NewString()
	opKey := "svc:getTrim"
	keyDigest := strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
	cleanupOperationCacheRows(t, repo, []string{keyDigest}, scopeKey)

	now := time.Now().UTC().Truncate(time.Microsecond)
	entry := newTestOperationCacheEntry(keyDigest, "  "+scopeKey+"  ", now, time.Minute, 5*time.Minute, `{"trimmed":true}`)
	written, err := repo.PutOperationCacheEntryIfGenerationMatches(ctx, entry, 1, "  "+opKey+"  ", masterKey)
	if err != nil || !written {
		t.Fatalf("expected trimmed put to succeed, written=%v err=%v", written, err)
	}
	got, err := repo.GetOperationCacheEntry(ctx, keyDigest, masterKey)
	if err != nil || got.ConnectionScopeKey != scopeKey {
		t.Fatalf("expected persisted trimmed scope %q, got %q err=%v", scopeKey, got.ConnectionScopeKey, err)
	}

	// Advancing with padded scope and operation keys must hit the exact same generation row (1 -> 2).
	bumped, err := repo.AdvanceOperationCacheGeneration(ctx, " "+scopeKey+"\t", []string{" " + opKey + " "})
	if err != nil || bumped[opKey] != 2 {
		t.Fatalf("expected trimmed bump to 2, got %v err=%v", bumped, err)
	}
	gen, err := repo.GetOperationCacheGeneration(ctx, " "+scopeKey+" ", "\t"+opKey+" ")
	if err != nil || gen != 2 {
		t.Fatalf("expected trimmed generation lookup to return 2, got %d err=%v", gen, err)
	}

	// Zero-length lease (leaseUntil == now) must fail validation instead of writing an already-expired lease.
	if won, err := repo.TryAcquireOperationCacheRefreshLease(ctx, keyDigest, "replica-z", now, now); !errors.Is(err, ErrOperationCacheInvalid) || won {
		t.Fatalf("expected ErrOperationCacheInvalid for zero-length lease, won=%v err=%v", won, err)
	}

	// Padded owner on acquire and release must resolve to the same canonical owner string.
	if won, err := repo.TryAcquireOperationCacheRefreshLease(ctx, keyDigest, "  replica-trim  ", now, now.Add(30*time.Second)); err != nil || !won {
		t.Fatalf("expected padded owner acquire to succeed, won=%v err=%v", won, err)
	}
	if err := repo.ReleaseOperationCacheRefreshLease(ctx, keyDigest, "replica-trim"); err != nil {
		t.Fatalf("expected trimmed owner release to succeed, err=%v", err)
	}
	// Another replica must acquire immediately because trimmed release cleared the lease.
	if won, err := repo.TryAcquireOperationCacheRefreshLease(ctx, keyDigest, "replica-other", now.Add(time.Second), now.Add(31*time.Second)); err != nil || !won {
		t.Fatalf("expected lease to be free after trimmed release, won=%v err=%v", won, err)
	}
}

// TestOperationCacheCachedStoreFailsClosedWithoutCapability verifies cachedStore fails closed
// when its underlying delegate does not implement OperationCacheStore.
func TestOperationCacheCachedStoreFailsClosedWithoutCapability(t *testing.T) {
	wrapped := NewCachedStore(nil, nil).(OperationCacheStore)
	if _, err := wrapped.GetOperationCacheGeneration(context.Background(), "s", "op"); err == nil {
		t.Fatal("expected cachedStore without OperationCacheStore delegate to fail closed")
	}
}
