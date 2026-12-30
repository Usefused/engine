package worker

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/tidwall/gjson"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/entitlement"
	"github.com/Usefused/engine/internal/engine/executionevent"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/config"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/Usefused/engine/internal/shared/signaturepolicy"
	"github.com/Usefused/engine/internal/shared/webhooklifecycle"
	webhooklifecyclefixtures "github.com/Usefused/engine/internal/testcontract/webhooklifecycle"
)

// e2eClock provides a thread-safe injectable UTC clock shared by workers, coordinator, and store.
type e2eClock struct {
	mu  sync.RWMutex
	now time.Time
}

// newE2EClock creates a deterministic clock initialized to start in UTC.
func newE2EClock(start time.Time) *e2eClock {
	return &e2eClock{now: start.UTC()}
}

// Now returns the current simulated UTC timestamp.
func (c *e2eClock) Now() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.now
}

// Advance moves the simulated clock forward by delta.
func (c *e2eClock) Advance(delta time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(delta)
}

// Set replaces the simulated clock with target in UTC.
func (c *e2eClock) Set(target time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = target.UTC()
}

// e2eWebhookLifecycleStore implements store.Store, store.WebhookSubscriptionStore,
// webhook ingress config lookup, and pinned service contract lookup entirely in memory.
type e2eWebhookLifecycleStore struct {
	store.Store
	mu    sync.Mutex
	clock *e2eClock

	webhooksByID   map[uuid.UUID]*store.BucketWebhook
	webhooksBySlug map[string]*store.BucketWebhook
	subs           map[uuid.UUID]*store.WebhookSubscription
	connections    map[uuid.UUID]*store.AuthConnection
	metadata       map[uuid.UUID]*fusedobject.ServiceMetadata
	endpoints      map[string]*fusedobject.Endpoint
	secrets        []store.WorkspaceSecret
}

// newE2EWebhookLifecycleStore initializes empty in-memory maps backed by clock.
func newE2EWebhookLifecycleStore(clock *e2eClock) *e2eWebhookLifecycleStore {
	return &e2eWebhookLifecycleStore{
		clock:          clock,
		webhooksByID:   make(map[uuid.UUID]*store.BucketWebhook),
		webhooksBySlug: make(map[string]*store.BucketWebhook),
		subs:           make(map[uuid.UUID]*store.WebhookSubscription),
		connections:    make(map[uuid.UUID]*store.AuthConnection),
		metadata:       make(map[uuid.UUID]*fusedobject.ServiceMetadata),
		endpoints:      make(map[string]*fusedobject.Endpoint),
	}
}

// effectiveNow prefers the shared E2E clock when wired so ingress and worker views stay aligned.
func (s *e2eWebhookLifecycleStore) effectiveNow(fallback time.Time) time.Time {
	// Use the deterministic E2E clock whenever configured so grace windows follow clock advances.
	if s.clock != nil {
		return s.clock.Now()
	}
	return fallback.UTC()
}

// seedWebhook stores a bucket webhook registration indexed by ID and slug.
func (s *e2eWebhookLifecycleStore) seedWebhook(bw store.BucketWebhook) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := bw
	s.webhooksByID[bw.ID] = &cp
	s.webhooksBySlug[bw.Slug] = &cp
}

// seedContract stores one service metadata document and its pinned operation endpoints.
func (s *e2eWebhookLifecycleStore) seedContract(meta *fusedobject.ServiceMetadata, endpoints ...*fusedobject.Endpoint) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.metadata[meta.ServiceVersionID] = meta
	for _, ep := range endpoints {
		s.endpoints[meta.ServiceVersionID.String()+":"+ep.Name] = ep
	}
}

// seedConnection registers one encrypted OAuth connection for connection-scoped dispatch.
func (s *e2eWebhookLifecycleStore) seedConnection(conn store.AuthConnection) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := conn
	s.connections[conn.ID] = &cp
}

// seedSecrets stores encrypted static bucket secrets for workspace-scoped dispatch.
func (s *e2eWebhookLifecycleStore) seedSecrets(secrets ...store.WorkspaceSecret) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.secrets = append(s.secrets, secrets...)
}

// getSubscription returns a copy of one subscription row by ID.
func (s *e2eWebhookLifecycleStore) getSubscription(id uuid.UUID) (store.WebhookSubscription, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sub, ok := s.subs[id]
	if !ok || sub == nil {
		return store.WebhookSubscription{}, false
	}
	return cloneWebhookSubscription(*sub), true
}

// listSubscriptions returns deterministic copies of all subscriptions for a webhook.
func (s *e2eWebhookLifecycleStore) listSubscriptions(webhookID uuid.UUID) []store.WebhookSubscription {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]store.WebhookSubscription, 0, len(s.subs))
	for _, sub := range s.subs {
		// Restrict listing to the requested webhook registration.
		if sub.WebhookID == webhookID {
			out = append(out, cloneWebhookSubscription(*sub))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID.String() < out[j].ID.String()
	})
	return out
}

// cloneWebhookSubscription creates a defensive copy of a subscription row including slice/pointer fields.
func cloneWebhookSubscription(in store.WebhookSubscription) store.WebhookSubscription {
	cp := in
	if in.AuthConnectionID != nil {
		id := *in.AuthConnectionID
		cp.AuthConnectionID = &id
	}
	if in.SecretCiphertext != nil {
		cp.SecretCiphertext = append([]byte(nil), in.SecretCiphertext...)
	}
	if in.State != nil {
		cp.State = append(json.RawMessage(nil), in.State...)
	}
	if in.ExpiresAt != nil {
		t := *in.ExpiresAt
		cp.ExpiresAt = &t
	}
	if in.LeaseExpiresAt != nil {
		t := *in.LeaseExpiresAt
		cp.LeaseExpiresAt = &t
	}
	if in.LastErrorAt != nil {
		t := *in.LastErrorAt
		cp.LastErrorAt = &t
	}
	if in.HydrateLeaseExpiresAt != nil {
		t := *in.HydrateLeaseExpiresAt
		cp.HydrateLeaseExpiresAt = &t
	}
	if in.SupersededBy != nil {
		id := *in.SupersededBy
		cp.SupersededBy = &id
	}
	if in.DrainUntil != nil {
		t := *in.DrainUntil
		cp.DrainUntil = &t
	}
	return cp
}

// isPrimarySubscriptionStatus reports whether status participates in the primary uniqueness constraint.
func isPrimarySubscriptionStatus(status store.WebhookSubscriptionStatus) bool {
	switch status {
	case store.WebhookSubscriptionStatusPending,
		store.WebhookSubscriptionStatusActive,
		store.WebhookSubscriptionStatusRotating,
		store.WebhookSubscriptionStatusRenewFailed,
		store.WebhookSubscriptionStatusReconnectRequired:
		return true
	default:
		return false
	}
}

// sameOptionalUUID compares two nullable UUID pointers by value.
func sameOptionalUUID(a, b *uuid.UUID) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

// BucketWebhooks exposes the in-memory store as a store.BucketWebhookRepository for ingress resolution.
func (s *e2eWebhookLifecycleStore) BucketWebhooks() store.BucketWebhookRepository {
	return s
}

// UpsertBucketWebhook stores a bucket webhook in memory for BucketWebhookRepository completeness.
func (s *e2eWebhookLifecycleStore) UpsertBucketWebhook(_ context.Context, bw store.BucketWebhook) (*store.BucketWebhook, error) {
	s.seedWebhook(bw)
	cp := bw
	return &cp, nil
}

// GetBucketWebhook resolves one bucket webhook by (bucket_id, id).
func (s *e2eWebhookLifecycleStore) GetBucketWebhook(_ context.Context, bucketID, webhookID uuid.UUID) (*store.BucketWebhook, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	bw, ok := s.webhooksByID[webhookID]
	if !ok || bw == nil || bw.BucketID != bucketID {
		return nil, store.ErrBucketWebhookNotFound
	}
	cp := *bw
	return &cp, nil
}

// GetBucketWebhookBySlug resolves an inbound bucket webhook registration by slug.
func (s *e2eWebhookLifecycleStore) GetBucketWebhookBySlug(_ context.Context, slug string) (*store.BucketWebhook, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	bw, ok := s.webhooksBySlug[slug]
	// Missing slugs must return the canonical not-found sentinel for 404 handling.
	if !ok || bw == nil {
		return nil, store.ErrBucketWebhookNotFound
	}
	cp := *bw
	return &cp, nil
}

// GetBucketWebhookByKey resolves a bucket webhook registration by (bucket_id, service_id, name).
func (s *e2eWebhookLifecycleStore) GetBucketWebhookByKey(_ context.Context, bucketID, serviceID uuid.UUID, name string) (*store.BucketWebhook, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, bw := range s.webhooksByID {
		if bw.BucketID == bucketID && bw.ServiceID == serviceID && bw.Name == name {
			cp := *bw
			return &cp, nil
		}
	}
	return nil, store.ErrBucketWebhookNotFound
}

// ListBucketWebhooks lists all seeded bucket webhooks for bucketID.
func (s *e2eWebhookLifecycleStore) ListBucketWebhooks(_ context.Context, bucketID uuid.UUID) ([]store.BucketWebhook, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.BucketWebhook
	for _, bw := range s.webhooksByID {
		if bw.BucketID == bucketID {
			out = append(out, *bw)
		}
	}
	return out, nil
}

// DeleteBucketWebhook removes a seeded bucket webhook for BucketWebhookRepository completeness.
func (s *e2eWebhookLifecycleStore) DeleteBucketWebhook(_ context.Context, bucketID, webhookID uuid.UUID, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	bw, ok := s.webhooksByID[webhookID]
	if !ok || bw == nil || bw.BucketID != bucketID {
		return store.ErrBucketWebhookNotFound
	}
	delete(s.webhooksByID, webhookID)
	delete(s.webhooksBySlug, bw.Slug)
	return nil
}

// GetServiceContractMetadata returns pinned service metadata for lifecycle and hydrate execution.
func (s *e2eWebhookLifecycleStore) GetServiceContractMetadata(_ context.Context, _, serviceVersionID uuid.UUID) (*fusedobject.ServiceMetadata, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	meta, ok := s.metadata[serviceVersionID]
	// Missing service metadata fails closed so coordinator reports contract_unavailable.
	if !ok || meta == nil {
		return nil, errors.New("service contract metadata not found")
	}
	return meta, nil
}

// GetServiceContractEndpointByName returns one pinned OpenAPI operation for lifecycle or hydrate dispatch.
func (s *e2eWebhookLifecycleStore) GetServiceContractEndpointByName(_ context.Context, _, serviceVersionID uuid.UUID, name string) (*fusedobject.Endpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ep, ok := s.endpoints[serviceVersionID.String()+":"+name]
	// Unknown operation IDs must fail closed rather than dispatching arbitrary paths.
	if !ok || ep == nil {
		return nil, errors.New("service contract endpoint not found")
	}
	return ep, nil
}

// GetAuthConnectionByIDForBuckets loads a connected user's OAuth grant within authorized buckets.
func (s *e2eWebhookLifecycleStore) GetAuthConnectionByIDForBuckets(_ context.Context, id uuid.UUID, bucketIDs []uuid.UUID) (*store.AuthConnection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	conn, ok := s.connections[id]
	// Return nil when the connection does not exist so coordinator detects missing grants cleanly.
	if !ok || conn == nil {
		return nil, nil
	}
	for _, bid := range bucketIDs {
		if conn.BucketID == bid {
			cp := *conn
			return &cp, nil
		}
	}
	return nil, nil
}

// GetConnectionResourceForExecution returns no custom tenant resource for standard OAuth providers.
func (s *e2eWebhookLifecycleStore) GetConnectionResourceForExecution(_ context.Context, _ uuid.UUID, _ *uuid.UUID) (*store.ConnectionResource, int, error) {
	return nil, 0, nil
}

// GetFirstCompleteSecretSet returns preseeded encrypted bucket secrets for workspace-scoped providers.
func (s *e2eWebhookLifecycleStore) GetFirstCompleteSecretSet(_ context.Context, bucketID, serviceID uuid.UUID, _ []store.SecretKeyAlternative) ([]store.WorkspaceSecret, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]store.WorkspaceSecret, 0, len(s.secrets))
	for _, sec := range s.secrets {
		// Enforce bucket and service scoping identically to PostgreSQL secret resolution.
		if sec.BucketID == bucketID && sec.ServiceID == serviceID {
			out = append(out, sec)
		}
	}
	return out, nil
}

// UpsertPendingWebhookSubscription idempotently creates or updates one primary pending subscription row.
func (s *e2eWebhookLifecycleStore) UpsertPendingWebhookSubscription(_ context.Context, sub store.WebhookSubscription) (*store.WebhookSubscription, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.effectiveNow(time.Now())
	for _, existing := range s.subs {
		// Enforce partial unique index on (webhook_id, auth_connection_id) for primary rows.
		if existing.WebhookID == sub.WebhookID && sameOptionalUUID(existing.AuthConnectionID, sub.AuthConnectionID) && isPrimarySubscriptionStatus(existing.Status) {
			existing.ServiceVersionID = sub.ServiceVersionID
			existing.BucketID = sub.BucketID
			if sub.UserRef != "" {
				existing.UserRef = sub.UserRef
			}
			existing.UpdatedAt = now
			cp := cloneWebhookSubscription(*existing)
			return &cp, nil
		}
	}
	if sub.ID == uuid.Nil {
		sub.ID = uuid.New()
	}
	if strings.TrimSpace(sub.ChannelID) == "" {
		sub.ChannelID = uuid.NewString()
	}
	if sub.NextActionAt.IsZero() {
		sub.NextActionAt = now
	}
	if len(sub.State) == 0 {
		sub.State = json.RawMessage(`{}`)
	}
	sub.Status = store.WebhookSubscriptionStatusPending
	sub.CreatedAt = now
	sub.UpdatedAt = now
	cp := cloneWebhookSubscription(sub)
	s.subs[cp.ID] = &cp
	ret := cloneWebhookSubscription(cp)
	return &ret, nil
}

// BackfillConnectionWebhookSubscriptions satisfies store.WebhookSubscriptionStore.
func (s *e2eWebhookLifecycleStore) BackfillConnectionWebhookSubscriptions(_ context.Context, _, _, _, _ uuid.UUID) (int64, error) {
	return 0, nil
}

// ListManagedConnectionWebhooks satisfies store.WebhookSubscriptionStore.
func (s *e2eWebhookLifecycleStore) ListManagedConnectionWebhooks(_ context.Context, bucketID, serviceID uuid.UUID) ([]store.BucketWebhook, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.BucketWebhook
	for _, bw := range s.webhooksByID {
		// Match only connection-scoped managed registrations bound to this bucket and service.
		if bw.ServiceID == serviceID && bw.BucketID == bucketID &&
			bw.LifecyclePolicy != nil && bw.LifecyclePolicy.Scope == webhooklifecycle.ScopeConnection {
			out = append(out, *bw)
		}
	}
	return out, nil
}

// DrainWebhookSubscriptionsByWebhookID transitions all non-stopped subscriptions for one webhook to immediate draining.
func (s *e2eWebhookLifecycleStore) DrainWebhookSubscriptionsByWebhookID(_ context.Context, webhookID uuid.UUID, now time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var count int64
	for _, sub := range s.subs {
		if sub.WebhookID == webhookID && sub.Status != store.WebhookSubscriptionStatusStopped {
			drainAt := now.UTC()
			sub.Status = store.WebhookSubscriptionStatusDraining
			sub.DrainUntil = &drainAt
			sub.NextActionAt = drainAt
			sub.LeaseOwner = ""
			sub.LeaseExpiresAt = nil
			sub.HydratePending = false
			sub.UpdatedAt = drainAt
			count++
		}
	}
	return count, nil
}

// DrainWebhookSubscriptionsByConnectionID transitions all non-stopped subscriptions for one connection to immediate draining.
func (s *e2eWebhookLifecycleStore) DrainWebhookSubscriptionsByConnectionID(_ context.Context, connectionID uuid.UUID, now time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var count int64
	for _, sub := range s.subs {
		if sub.AuthConnectionID != nil && *sub.AuthConnectionID == connectionID && sub.Status != store.WebhookSubscriptionStatusStopped {
			drainAt := now.UTC()
			sub.Status = store.WebhookSubscriptionStatusDraining
			sub.DrainUntil = &drainAt
			sub.NextActionAt = drainAt
			sub.LeaseOwner = ""
			sub.LeaseExpiresAt = nil
			sub.HydratePending = false
			sub.UpdatedAt = drainAt
			count++
		}
	}
	return count, nil
}

// MarkConnectionWebhookSubscriptionsReconnectRequired pauses keep-alive for a connection's primary subscriptions.
func (s *e2eWebhookLifecycleStore) MarkConnectionWebhookSubscriptionsReconnectRequired(_ context.Context, connectionID uuid.UUID, errorCode string, now time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var count int64
	for _, sub := range s.subs {
		if sub.AuthConnectionID != nil && *sub.AuthConnectionID == connectionID && isPrimarySubscriptionStatus(sub.Status) && sub.Status != store.WebhookSubscriptionStatusReconnectRequired {
			ts := now.UTC()
			sub.Status = store.WebhookSubscriptionStatusReconnectRequired
			sub.LastErrorCode = errorCode
			sub.LastErrorAt = &ts
			sub.LeaseOwner = ""
			sub.LeaseExpiresAt = nil
			sub.UpdatedAt = ts
			count++
		}
	}
	return count, nil
}

// ReopenConnectionWebhookSubscriptions resumes reconnect_required rows back to pending while keeping cursor state.
func (s *e2eWebhookLifecycleStore) ReopenConnectionWebhookSubscriptions(_ context.Context, connectionID uuid.UUID, now time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var count int64
	for _, sub := range s.subs {
		if sub.AuthConnectionID != nil && *sub.AuthConnectionID == connectionID && sub.Status == store.WebhookSubscriptionStatusReconnectRequired {
			ts := now.UTC()
			sub.Status = store.WebhookSubscriptionStatusPending
			sub.NextActionAt = ts
			sub.AttemptCount = 0
			sub.LastErrorCode = ""
			sub.LeaseOwner = ""
			sub.LeaseExpiresAt = nil
			sub.UpdatedAt = ts
			count++
		}
	}
	return count, nil
}

// GetWebhookSubscriptionByChannel enforces active/rotating and grace-window draining channel lookup semantics.
func (s *e2eWebhookLifecycleStore) GetWebhookSubscriptionByChannel(_ context.Context, webhookID uuid.UUID, channelID string, now time.Time) (*store.WebhookSubscription, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	checkNow := s.effectiveNow(now)
	for _, sub := range s.subs {
		if sub.WebhookID != webhookID || sub.ChannelID != channelID {
			continue
		}
		// Active and rotating channels always accept verified deliveries.
		if sub.Status == store.WebhookSubscriptionStatusActive || sub.Status == store.WebhookSubscriptionStatusRotating {
			cp := cloneWebhookSubscription(*sub)
			return &cp, nil
		}
		// Draining channels remain valid only while drain_until is strictly in the future.
		if sub.Status == store.WebhookSubscriptionStatusDraining && sub.DrainUntil != nil && sub.DrainUntil.After(checkNow) {
			cp := cloneWebhookSubscription(*sub)
			return &cp, nil
		}
	}
	return nil, store.ErrWebhookSubscriptionNotFound
}

// GetPrimaryWebhookSubscription returns the primary subscription for a workspace webhook or user connection.
func (s *e2eWebhookLifecycleStore) GetPrimaryWebhookSubscription(_ context.Context, webhookID uuid.UUID, authConnectionID *uuid.UUID) (*store.WebhookSubscription, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sub := range s.subs {
		if sub.WebhookID == webhookID && sameOptionalUUID(sub.AuthConnectionID, authConnectionID) && isPrimarySubscriptionStatus(sub.Status) {
			cp := cloneWebhookSubscription(*sub)
			return &cp, nil
		}
	}
	return nil, store.ErrWebhookSubscriptionNotFound
}

// ClaimDueWebhookSubscriptions leases up to limit due subscriptions matching PostgreSQL SKIP LOCKED eligibility.
func (s *e2eWebhookLifecycleStore) ClaimDueWebhookSubscriptions(_ context.Context, leaseOwner string, now, leaseExpiresAt time.Time, limit int) ([]store.WebhookSubscriptionClaim, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.TrimSpace(leaseOwner) == "" || limit <= 0 || !leaseExpiresAt.After(now) {
		return nil, store.ErrInvalidWebhookSubscriptionClaim
	}
	var candidates []*store.WebhookSubscription
	for _, sub := range s.subs {
		// Only pending, active, renew_failed, and draining rows participate in scheduled lifecycle claims.
		if sub.Status != store.WebhookSubscriptionStatusPending &&
			sub.Status != store.WebhookSubscriptionStatusActive &&
			sub.Status != store.WebhookSubscriptionStatusRenewFailed &&
			sub.Status != store.WebhookSubscriptionStatusDraining {
			continue
		}
		// Skip rows scheduled in the future or currently leased by another worker.
		if sub.NextActionAt.After(now) {
			continue
		}
		if sub.LeaseExpiresAt != nil && sub.LeaseExpiresAt.After(now) {
			continue
		}
		candidates = append(candidates, sub)
	}
	sort.Slice(candidates, func(i, j int) bool {
		if !candidates[i].NextActionAt.Equal(candidates[j].NextActionAt) {
			return candidates[i].NextActionAt.Before(candidates[j].NextActionAt)
		}
		return candidates[i].ID.String() < candidates[j].ID.String()
	})
	if len(candidates) > limit {
		candidates = candidates[:limit]
	}
	claims := make([]store.WebhookSubscriptionClaim, 0, len(candidates))
	for _, sub := range candidates {
		ww := s.webhooksByID[sub.WebhookID]
		if ww == nil {
			continue
		}
		exp := leaseExpiresAt.UTC()
		sub.LeaseOwner = leaseOwner
		sub.LeaseExpiresAt = &exp
		sub.UpdatedAt = now.UTC()
		claims = append(claims, store.WebhookSubscriptionClaim{
			Subscription: cloneWebhookSubscription(*sub),
			Webhook:      *ww,
		})
	}
	return claims, nil
}

// CompleteWebhookSubscriptionRegistration commits remote channel metadata and secret ciphertext under lease CAS.
func (s *e2eWebhookLifecycleStore) CompleteWebhookSubscriptionRegistration(
	_ context.Context,
	id uuid.UUID,
	leaseOwner, remoteID, resourceID string,
	secretCiphertext []byte,
	state json.RawMessage,
	expiresAt *time.Time,
	nextActionAt, now time.Time,
) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sub, ok := s.subs[id]
	// Reject completions whose lease owner no longer matches the stored row.
	if !ok || sub == nil || sub.LeaseOwner != leaseOwner {
		return false, nil
	}
	sub.Status = store.WebhookSubscriptionStatusActive
	sub.RemoteID = remoteID
	sub.ResourceID = resourceID
	sub.SecretCiphertext = append([]byte(nil), secretCiphertext...)
	sub.State = append(json.RawMessage(nil), state...)
	if expiresAt != nil {
		t := expiresAt.UTC()
		sub.ExpiresAt = &t
	} else {
		sub.ExpiresAt = nil
	}
	sub.NextActionAt = nextActionAt.UTC()
	sub.LeaseOwner = ""
	sub.LeaseExpiresAt = nil
	sub.AttemptCount = 0
	sub.LastErrorCode = ""
	sub.LastErrorAt = nil
	sub.UpdatedAt = now.UTC()
	return true, nil
}

// CompleteWebhookSubscriptionRenewal commits an in-place patch renewal under lease CAS.
func (s *e2eWebhookLifecycleStore) CompleteWebhookSubscriptionRenewal(_ context.Context, id uuid.UUID, leaseOwner string, expiresAt *time.Time, nextActionAt, now time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sub, ok := s.subs[id]
	if !ok || sub == nil || sub.LeaseOwner != leaseOwner {
		return false, nil
	}
	sub.Status = store.WebhookSubscriptionStatusActive
	if expiresAt != nil {
		t := expiresAt.UTC()
		sub.ExpiresAt = &t
	}
	sub.NextActionAt = nextActionAt.UTC()
	sub.LeaseOwner = ""
	sub.LeaseExpiresAt = nil
	sub.AttemptCount = 0
	sub.LastErrorCode = ""
	sub.LastErrorAt = nil
	sub.UpdatedAt = now.UTC()
	return true, nil
}

// RotateWebhookSubscription atomically promotes a replacement channel and drains the predecessor with superseded_by.
func (s *e2eWebhookLifecycleStore) RotateWebhookSubscription(
	_ context.Context,
	oldID uuid.UUID,
	leaseOwner string,
	replacement store.WebhookSubscription,
	drainUntil, now time.Time,
) (*store.WebhookSubscription, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	oldSub, ok := s.subs[oldID]
	// Fail CAS cleanly if another replica reclaimed the predecessor lease.
	if !ok || oldSub == nil || oldSub.LeaseOwner != leaseOwner {
		return nil, false, nil
	}
	carryHydrate := replacement.HydratePending || oldSub.HydratePending
	drainAt := drainUntil.UTC()
	oldSub.Status = store.WebhookSubscriptionStatusDraining
	oldSub.DrainUntil = &drainAt
	oldSub.NextActionAt = drainAt
	oldSub.LeaseOwner = ""
	oldSub.LeaseExpiresAt = nil
	oldSub.HydratePending = false
	oldSub.UpdatedAt = now.UTC()

	newSub := cloneWebhookSubscription(replacement)
	if newSub.ID == uuid.Nil {
		newSub.ID = uuid.New()
	}
	newSub.Status = store.WebhookSubscriptionStatusActive
	newSub.HydratePending = carryHydrate
	newSub.CreatedAt = now.UTC()
	newSub.UpdatedAt = now.UTC()
	s.subs[newSub.ID] = &newSub

	supID := newSub.ID
	oldSub.SupersededBy = &supID

	ret := cloneWebhookSubscription(newSub)
	return &ret, true, nil
}

// MarkWebhookSubscriptionStopped finalizes teardown under lease CAS and wipes secret_ciphertext.
func (s *e2eWebhookLifecycleStore) MarkWebhookSubscriptionStopped(_ context.Context, id uuid.UUID, leaseOwner string, now time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sub, ok := s.subs[id]
	if !ok || sub == nil || sub.LeaseOwner != leaseOwner {
		return false, nil
	}
	sub.Status = store.WebhookSubscriptionStatusStopped
	sub.SecretCiphertext = nil
	sub.LeaseOwner = ""
	sub.LeaseExpiresAt = nil
	sub.HydratePending = false
	sub.HydrateLeaseOwner = ""
	sub.HydrateLeaseExpiresAt = nil
	sub.UpdatedAt = now.UTC()
	return true, nil
}

// RecordWebhookSubscriptionFailure persists classified retry backoff under lease CAS.
func (s *e2eWebhookLifecycleStore) RecordWebhookSubscriptionFailure(_ context.Context, id uuid.UUID, leaseOwner string, nextStatus store.WebhookSubscriptionStatus, errorCode string, nextActionAt, now time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sub, ok := s.subs[id]
	if !ok || sub == nil || sub.LeaseOwner != leaseOwner {
		return false, nil
	}
	ts := now.UTC()
	sub.Status = nextStatus
	sub.LastErrorCode = errorCode
	sub.LastErrorAt = &ts
	sub.NextActionAt = nextActionAt.UTC()
	sub.AttemptCount++
	sub.LeaseOwner = ""
	sub.LeaseExpiresAt = nil
	sub.UpdatedAt = ts
	return true, nil
}

// FlagWebhookSubscriptionHydratePending sets hydrate_pending on the active channel,
// routing grace-window draining channel pings onto their superseded_by replacement row.
func (s *e2eWebhookLifecycleStore) FlagWebhookSubscriptionHydratePending(_ context.Context, webhookID uuid.UUID, channelID string, now time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	checkNow := s.effectiveNow(now)
	var matched *store.WebhookSubscription
	for _, sub := range s.subs {
		if sub.WebhookID != webhookID || sub.ChannelID != channelID {
			continue
		}
		if sub.Status == store.WebhookSubscriptionStatusActive || sub.Status == store.WebhookSubscriptionStatusRotating ||
			(sub.Status == store.WebhookSubscriptionStatusDraining && sub.DrainUntil != nil && sub.DrainUntil.After(checkNow)) {
			matched = sub
			break
		}
	}
	if matched == nil {
		return false, nil
	}
	target := matched
	// Route pings on a superseded draining channel to the active successor so cursor writes stay single-writer.
	if matched.SupersededBy != nil {
		if successor, ok := s.subs[*matched.SupersededBy]; ok && successor != nil {
			target = successor
		}
	}
	if target.Status != store.WebhookSubscriptionStatusActive &&
		target.Status != store.WebhookSubscriptionStatusRotating &&
		target.Status != store.WebhookSubscriptionStatusDraining {
		return false, nil
	}
	target.HydratePending = true
	target.UpdatedAt = checkNow
	return true, nil
}

// ClaimPendingWebhookHydrations leases rows with hydrate_pending = true and resets the flag atomically.
func (s *e2eWebhookLifecycleStore) ClaimPendingWebhookHydrations(_ context.Context, leaseOwner string, now, leaseExpiresAt time.Time, limit int) ([]store.WebhookHydrationClaim, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.TrimSpace(leaseOwner) == "" || limit <= 0 || !leaseExpiresAt.After(now) {
		return nil, store.ErrInvalidWebhookSubscriptionClaim
	}
	var candidates []*store.WebhookSubscription
	for _, sub := range s.subs {
		if !sub.HydratePending {
			continue
		}
		if sub.Status != store.WebhookSubscriptionStatusActive &&
			sub.Status != store.WebhookSubscriptionStatusRotating &&
			sub.Status != store.WebhookSubscriptionStatusDraining {
			continue
		}
		if sub.HydrateLeaseExpiresAt != nil && sub.HydrateLeaseExpiresAt.After(now) {
			continue
		}
		candidates = append(candidates, sub)
	}
	if len(candidates) > limit {
		candidates = candidates[:limit]
	}
	claims := make([]store.WebhookHydrationClaim, 0, len(candidates))
	for _, sub := range candidates {
		ww := s.webhooksByID[sub.WebhookID]
		if ww == nil {
			continue
		}
		exp := leaseExpiresAt.UTC()
		sub.HydratePending = false
		sub.HydrateLeaseOwner = leaseOwner
		sub.HydrateLeaseExpiresAt = &exp
		sub.UpdatedAt = now.UTC()
		claims = append(claims, store.WebhookHydrationClaim{
			Subscription: cloneWebhookSubscription(*sub),
			Webhook:      *ww,
		})
	}
	return claims, nil
}

// CompleteWebhookHydrationCursor persists advanced cursor JSON under hydration-lease CAS.
func (s *e2eWebhookLifecycleStore) CompleteWebhookHydrationCursor(_ context.Context, id uuid.UUID, leaseOwner string, state json.RawMessage, morePages bool, now time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sub, ok := s.subs[id]
	if !ok || sub == nil || sub.HydrateLeaseOwner != leaseOwner {
		return false, nil
	}
	sub.State = append(json.RawMessage(nil), state...)
	sub.HydratePending = sub.HydratePending || morePages
	sub.HydrateLeaseOwner = ""
	sub.HydrateLeaseExpiresAt = nil
	sub.UpdatedAt = now.UTC()
	return true, nil
}

// ListWebhookSubscriptionSummaries satisfies store.WebhookSubscriptionStore.
func (s *e2eWebhookLifecycleStore) ListWebhookSubscriptionSummaries(_ context.Context, webhookIDs []uuid.UUID) (map[uuid.UUID]store.WebhookSubscriptionSummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[uuid.UUID]store.WebhookSubscriptionSummary, len(webhookIDs))
	allowed := make(map[uuid.UUID]struct{}, len(webhookIDs))
	for _, id := range webhookIDs {
		allowed[id] = struct{}{}
	}
	for _, sub := range s.subs {
		if _, ok := allowed[sub.WebhookID]; !ok {
			continue
		}
		sum := out[sub.WebhookID]
		switch sub.Status {
		case store.WebhookSubscriptionStatusActive:
			sum.Active++
		case store.WebhookSubscriptionStatusPending:
			sum.Pending++
		case store.WebhookSubscriptionStatusDraining:
			sum.Draining++
		}
		out[sub.WebhookID] = sum
	}
	return out, nil
}

// loadWebhookLifecycleFixture reads and normalizes one Engine-owned frozen contract fixture JSON.
func loadWebhookLifecycleFixture(t *testing.T, filename string) *webhooklifecycle.Config {
	t.Helper()
	raw := webhooklifecyclefixtures.JSON(filename)
	var cfg webhooklifecycle.Config
	// Decode strictly so unknown fields or schema drift fail the E2E test immediately.
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		t.Fatalf("unmarshal fixture %s: %v", filename, err)
	}
	if err := webhooklifecycle.NormalizeAndValidate(&cfg); err != nil {
		t.Fatalf("validate fixture %s: %v", filename, err)
	}
	return &cfg
}

// setupE2EWebhookIngressRouter mounts the real sandbox webhook ingress routes against an embedded JetStream broker.
func setupE2EWebhookIngressRouter(
	t *testing.T,
	memStore *e2eWebhookLifecycleStore,
	masterKey []byte,
	onHydrateWake func(),
) (chi.Router, nats.JetStreamContext) {
	t.Helper()
	// Suppress background schema observation HTTP calls against nil Registry client in self-contained E2E runs.
	t.Setenv("FUSED_ENV", "development")

	prevEnt := entitlement.LiveEntitlement.Load()
	entitlement.LiveEntitlement.Store(models.RuntimeEntitlement{WebhookIngestionEnabled: true})
	// Always restore the process-wide entitlement cache after the test completes.
	t.Cleanup(func() { entitlement.LiveEntitlement.Store(prevEnt) })

	js, natsClient := authEventWebhookTestJetStream(t)
	executionevent.SetPublisher(executionevent.NewPublisher(natsClient))
	router := chi.NewRouter()
	sandbox.InitSandboxRuntime(natsClient, &config.Config{}, nil, nil, nil)
	sandbox.InitWebhookRoutes(router)
	sandbox.SetWebhookConfigStore(memStore)
	sandbox.SetWebhookSubscriptionStore(memStore)
	sandbox.SetWebhookLifecycleMasterKey(masterKey)
	sandbox.SetWebhookHydrateWake(onHydrateWake)
	// Clean package-level webhook globals so sibling tests never inherit E2E fixtures.
	t.Cleanup(func() {
		executionevent.SetPublisher(nil)
		sandbox.SetWebhookConfigStore(nil)
		sandbox.SetWebhookSubscriptionStore(nil)
		sandbox.SetWebhookLifecycleMasterKey(nil)
		sandbox.SetWebhookHydrateWake(nil)
	})
	return router, js
}

// drainJetStreamWebhookMessages reads all currently queued messages from the WEBHOOKS JetStream stream.
func drainJetStreamWebhookMessages(t *testing.T, sub *nats.Subscription, expected int) []*nats.Msg {
	t.Helper()
	msgs := make([]*nats.Msg, 0, expected)
	for i := 0; i < expected; i++ {
		msg, err := sub.NextMsg(2 * time.Second)
		// Failing to receive an expected JetStream message indicates missing publication or wrong subject.
		if err != nil {
			t.Fatalf("expected JetStream webhook message %d/%d: %v", i+1, expected, err)
		}
		msgs = append(msgs, msg)
	}
	return msgs
}

// assertNoJetStreamWebhookMessage verifies no unexpected webhook message was published onto the stream.
func assertNoJetStreamWebhookMessage(t *testing.T, sub *nats.Subscription) {
	t.Helper()
	if msg, err := sub.NextMsg(75 * time.Millisecond); err == nil {
		t.Fatalf("unexpected JetStream webhook message on %q: %s", msg.Subject, string(msg.Data))
	}
}

// driveWatchRegistration captures one mock Google Drive changes.watch request for E2E assertions.
type driveWatchRegistration struct {
	ChannelID  string
	Token      string
	Address    string
	ResourceID string
	PageToken  string
	Expiration int64
}

// driveStopCall captures one mock Google Drive channels.stop teardown request.
type driveStopCall struct {
	ChannelID  string
	ResourceID string
}

// mockGoogleDriveServer simulates Google Drive v3 watch, startPageToken, changes.list, and channels.stop.
type mockGoogleDriveServer struct {
	mu                  sync.Mutex
	expectedAuthHeader  string
	startPageTokenCalls int
	watchRegistrations  []driveWatchRegistration
	listPageTokens      []string
	stopCalls           []driveStopCall
}

// ServeHTTP handles mock Google Drive v3 HTTP requests and enforces OAuth Bearer authentication.
func (m *mockGoogleDriveServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Every Drive API call must carry the connected user's decrypted OAuth access token.
	if r.Header.Get("Authorization") != m.expectedAuthHeader {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":401,"message":"invalid credentials"}}`))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/changes/startPageToken":
		m.handleStartPageToken(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/drive/v3/changes/watch":
		m.handleWatch(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/changes":
		m.handleListChanges(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/drive/v3/channels/stop":
		m.handleStopChannel(w, r)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// handleStartPageToken returns the initial cursor token "100" during prepare.
func (m *mockGoogleDriveServer) handleStartPageToken(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	m.startPageTokenCalls++
	m.mu.Unlock()
	if r.URL.Query().Get("supportsAllDrives") != "true" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"kind":"drive#startPageToken","startPageToken":"100"}`))
}

// handleWatch validates watch registration fields and issues a sequential Drive resourceId.
func (m *mockGoogleDriveServer) handleWatch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID         string `json:"id"`
		Type       string `json:"type"`
		Address    string `json:"address"`
		Token      string `json:"token"`
		Expiration int64  `json:"expiration"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if body.ID == "" || body.Type != "web_hook" || body.Address == "" || body.Token == "" || body.Expiration <= 0 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	m.mu.Lock()
	resourceID := "res-drive-" + strconv.Itoa(len(m.watchRegistrations)+1)
	m.watchRegistrations = append(m.watchRegistrations, driveWatchRegistration{
		ChannelID:  body.ID,
		Token:      body.Token,
		Address:    body.Address,
		ResourceID: resourceID,
		PageToken:  r.URL.Query().Get("pageToken"),
		Expiration: body.Expiration,
	})
	m.mu.Unlock()

	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"kind":       "api#channel",
		"id":         body.ID,
		"resourceId": resourceID,
		"expiration": strconv.FormatInt(body.Expiration, 10),
	})
}

// handleListChanges serves paginated file deltas for pageTokens "100" -> "101" -> "102" -> "103".
func (m *mockGoogleDriveServer) handleListChanges(w http.ResponseWriter, r *http.Request) {
	pageToken := r.URL.Query().Get("pageToken")
	m.mu.Lock()
	m.listPageTokens = append(m.listPageTokens, pageToken)
	m.mu.Unlock()

	switch pageToken {
	case "100":
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{
			"kind":"drive#changeList",
			"nextPageToken":"101",
			"changes":[
				{"changeType":"file","fileId":"file-1","file":{"id":"file-1","name":"Architecture.md","mimeType":"text/markdown"}},
				{"changeType":"file","fileId":"file-2","file":{"id":"file-2","name":"Roadmap.md","mimeType":"text/markdown"}}
			]
		}`))
	case "101":
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{
			"kind":"drive#changeList",
			"newStartPageToken":"102",
			"changes":[
				{"changeType":"file","fileId":"file-3","file":{"id":"file-3","name":"Runbook.md","mimeType":"text/markdown"}}
			]
		}`))
	case "102":
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{
			"kind":"drive#changeList",
			"newStartPageToken":"103",
			"changes":[
				{"changeType":"file","fileId":"file-4","file":{"id":"file-4","name":"GraceWindowDoc.md","mimeType":"text/markdown"}}
			]
		}`))
	default:
		w.WriteHeader(http.StatusBadRequest)
	}
}

// handleStopChannel records channel teardown calls and responds with 204 No Content.
func (m *mockGoogleDriveServer) handleStopChannel(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID         string `json:"id"`
		ResourceID string `json:"resourceId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ID == "" || body.ResourceID == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	m.mu.Lock()
	m.stopCalls = append(m.stopCalls, driveStopCall{ChannelID: body.ID, ResourceID: body.ResourceID})
	m.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// jsonRequestContent constructs the canonical JSON request body contract for POST lifecycle endpoints.
func jsonRequestContent() *fusedobject.RequestContent {
	return &fusedobject.RequestContent{
		DefaultMediaType: "application/json",
		Representations: []fusedobject.RequestRepresentation{{
			MediaType:     "application/json",
			Serialization: models.RequestSerializationJSON,
			Schema: &fusedobject.SchemaContract{
				Projection: fusedobject.Schema{
					Type:                 "object",
					AdditionalProperties: &fusedobject.Schema{},
				},
			},
		}},
	}
}

// buildGoogleDriveServiceContract builds the pinned OpenAPI operations required by v1_googledrive.json.
func buildGoogleDriveServiceContract(serviceID, versionID uuid.UUID, baseURL string) (*fusedobject.ServiceMetadata, []*fusedobject.Endpoint) {
	oauthReq := authrouting.Requirements{{Schemes: []authrouting.Requirement{{Scheme: "oauth2"}}}}
	meta := &fusedobject.ServiceMetadata{
		ID:               serviceID,
		ServiceVersionID: versionID,
		Name:             "googledrive",
		BaseURL:          baseURL,
		AuthConfigs:      fusedobject.AuthConfigs{{Type: "oauth2", Name: "oauth2"}},
	}
	endpoints := []*fusedobject.Endpoint{
		{
			Name:                 "drive.changes.getStartPageToken",
			Method:               http.MethodGet,
			Path:                 "/drive/v3/changes/startPageToken",
			Parameters:           []fusedobject.Parameter{{Name: "supportsAllDrives", In: "query", Type: "boolean"}},
			SecurityRequirements: oauthReq,
		},
		{
			Name:   "drive.changes.watch",
			Method: http.MethodPost,
			Path:   "/drive/v3/changes/watch",
			Parameters: []fusedobject.Parameter{
				{Name: "pageToken", In: "query", Type: "string"},
				{Name: "includeItemsFromAllDrives", In: "query", Type: "boolean"},
				{Name: "supportsAllDrives", In: "query", Type: "boolean"},
			},
			RequestContent:       jsonRequestContent(),
			SecurityRequirements: oauthReq,
		},
		{
			Name:   "drive.changes.list",
			Method: http.MethodGet,
			Path:   "/drive/v3/changes",
			Parameters: []fusedobject.Parameter{
				{Name: "pageToken", In: "query", Type: "string"},
				{Name: "includeItemsFromAllDrives", In: "query", Type: "boolean"},
				{Name: "supportsAllDrives", In: "query", Type: "boolean"},
				{Name: "fields", In: "query", Type: "string"},
			},
			SecurityRequirements: oauthReq,
		},
		{
			Name:                 "drive.channels.stop",
			Method:               http.MethodPost,
			Path:                 "/drive/v3/channels/stop",
			RequestContent:       jsonRequestContent(),
			SecurityRequirements: oauthReq,
		},
	}
	return meta, endpoints
}

// sendDrivePushPing dispatches a header-only POST webhook push notification into the real sandbox ingress router.
func sendDrivePushPing(router chi.Router, slug, channelID, token, resourceID, state string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/webhook/"+slug, nil)
	req.Header.Set("X-Goog-Channel-ID", channelID)
	req.Header.Set("X-Goog-Channel-Token", token)
	req.Header.Set("X-Goog-Resource-ID", resourceID)
	req.Header.Set("X-Goog-Resource-State", state)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

// TestWebhookLifecycleE2E_GoogleDriveV3FullLifecycle exercises the complete Google Drive v3
// watch lifecycle end-to-end: prepare, register, sync ignore, bad-token reject, async paginated
// hydration with user attribution, zero-downtime recreate rotation, grace-window routing on the
// old channel, and post-drain unregister with secret wipe.
func TestWebhookLifecycleE2E_GoogleDriveV3FullLifecycle(t *testing.T) {
	ctx := context.Background()
	masterKey := []byte("0123456789abcdef0123456789abcdef")
	t0 := time.Now().UTC().Truncate(time.Second)
	clock := newE2EClock(t0)

	driveLifecycle := loadWebhookLifecycleFixture(t, "v1_googledrive.json")
	mockDrive := &mockGoogleDriveServer{expectedAuthHeader: "Bearer drive-oauth-access-token"}
	driveServer := httptest.NewServer(mockDrive)
	t.Cleanup(driveServer.Close)

	memStore := newE2EWebhookLifecycleStore(clock)
	var hydrateWakes atomic.Int32
	router, js := setupE2EWebhookIngressRouter(t, memStore, masterKey, func() { hydrateWakes.Add(1) })

	accountID := uuid.New()
	serviceID := uuid.New()
	versionID := uuid.New()
	bucketID := uuid.New()
	connID := uuid.New()
	webhookID := uuid.New()
	const slug = "drivev3e2eslug01"
	callbackURL := "https://engine.example.test/webhook/" + slug

	meta, endpoints := buildGoogleDriveServiceContract(serviceID, versionID, driveServer.URL)
	memStore.seedContract(meta, endpoints...)

	wrappedDEK, dek, err := store.WrapDEK(masterKey)
	if err != nil {
		t.Fatalf("WrapDEK: %v", err)
	}
	encAccess, err := store.EncryptWithDEK(dek, "drive-oauth-access-token")
	if err != nil {
		t.Fatalf("EncryptWithDEK: %v", err)
	}
	connExpiry := t0.Add(7 * 24 * time.Hour)
	memStore.seedConnection(store.AuthConnection{
		ID:                   connID,
		BucketID:             bucketID,
		ServiceID:            serviceID,
		ServiceVersionID:     versionID,
		EndUserRef:           "user-alice",
		AuthType:             "oauth",
		AuthName:             "oauth2",
		EncryptedDEK:         wrappedDEK,
		EncryptedAccessToken: encAccess,
		ExpiresAt:            &connExpiry,
		RefreshState:         "ok",
	})

	webhook := store.BucketWebhook{
		ID:                  webhookID,
		AccountID:           accountID,
		BucketID:            bucketID,
		ServiceID:           serviceID,
		ServiceVersionID:    versionID,
		Name:                "docs-webhooks",
		Slug:                slug,
		AuthType:            "none",
		EventExtractionPath: "header.X-Goog-Resource-State",
		CallbackURL:         callbackURL,
		LifecyclePolicy:     driveLifecycle,
		ManagedConfig: &store.WebhookManagedConfig{
			AuthType: "oauth",
			AuthName: "oauth2",
			Events:   []string{"change"},
			Params: map[string]any{
				"includeItemsFromAllDrives": true,
				"supportsAllDrives":         true,
			},
		},
	}
	memStore.seedWebhook(webhook)

	// Subscribe to the real 6-segment JetStream subject for this managed Google Drive bucket webhook.
	subjectFilter := "webhooks." + accountID.String() + "." + bucketID.String() + "." + serviceID.String() + ".docs-webhooks.>"
	jsSub, err := js.SubscribeSync(subjectFilter, nats.DeliverAll())
	if err != nil {
		t.Fatalf("subscribe JetStream %s: %v", subjectFilter, err)
	}
	t.Cleanup(func() { _ = jsSub.Unsubscribe() })

	// Step 2: OAuth user connects -> pending connection-scoped subscription with UUID channel_id and user_ref.
	initialChannelID := uuid.NewString()
	pendingSub, err := memStore.UpsertPendingWebhookSubscription(ctx, store.WebhookSubscription{
		WebhookID:        webhookID,
		ServiceID:        serviceID,
		ServiceVersionID: versionID,
		BucketID:         bucketID,
		AuthConnectionID: &connID,
		UserRef:          "user-alice",
		Scope:            webhooklifecycle.ScopeConnection,
		ChannelID:        initialChannelID,
		NextActionAt:     clock.Now(),
	})
	if err != nil {
		t.Fatalf("UpsertPendingWebhookSubscription: %v", err)
	}

	coordinator := sandbox.NewWebhookLifecycleCoordinator(
		memStore, masterKey,
		sandbox.WithWebhookLifecycleClock(clock.Now),
		sandbox.WithWebhookLifecycleDispatcher(engine.NewDispatcher()),
	)
	lifecycleWorker, err := NewWebhookLifecycleWorker(memStore, coordinator, WebhookLifecycleOptions{
		WorkerCount: 1,
		Now:         clock.Now,
	})
	if err != nil {
		t.Fatalf("NewWebhookLifecycleWorker: %v", err)
	}
	hydrateWorker, err := NewWebhookHydrateWorker(memStore, coordinator, WebhookHydrateOptions{
		WorkerCount: 1,
		Now:         clock.Now,
	})
	if err != nil {
		t.Fatalf("NewWebhookHydrateWorker: %v", err)
	}

	// Step 3: WebhookLifecycleWorker.RunOnce runs prepare (startPageToken) + register (changes.watch).
	regSummary, err := lifecycleWorker.RunOnce(ctx)
	if err != nil || regSummary.Registered != 1 {
		t.Fatalf("initial registration summary=%+v err=%v", regSummary, err)
	}
	mockDrive.mu.Lock()
	if mockDrive.startPageTokenCalls != 1 || len(mockDrive.watchRegistrations) != 1 {
		t.Fatalf("expected 1 startPageToken and 1 watch call, got start=%d watch=%d", mockDrive.startPageTokenCalls, len(mockDrive.watchRegistrations))
	}
	watch1 := mockDrive.watchRegistrations[0]
	mockDrive.mu.Unlock()

	if watch1.ChannelID != initialChannelID || watch1.Address != callbackURL || watch1.PageToken != "100" || watch1.Token == "" {
		t.Fatalf("unexpected first watch registration: %+v", watch1)
	}
	wantExpiry1 := t0.Add(24 * time.Hour)
	if watch1.Expiration != wantExpiry1.UnixMilli() {
		t.Fatalf("watch1 expiration = %d, want %d", watch1.Expiration, wantExpiry1.UnixMilli())
	}

	activeSub1, ok := memStore.getSubscription(pendingSub.ID)
	if !ok || activeSub1.Status != store.WebhookSubscriptionStatusActive {
		t.Fatalf("expected active subscription after register, got ok=%v sub=%+v", ok, activeSub1)
	}
	if activeSub1.RemoteID != initialChannelID || activeSub1.ResourceID != "res-drive-1" {
		t.Fatalf("unexpected remote/resource IDs: remote=%q resource=%q", activeSub1.RemoteID, activeSub1.ResourceID)
	}
	if gotToken := gjson.GetBytes(activeSub1.State, "page_token").String(); gotToken != "100" {
		t.Fatalf("state.page_token = %q, want 100", gotToken)
	}
	decryptedToken1, err := sandbox.DecryptWebhookSubscriptionSecret(masterKey, activeSub1.SecretCiphertext)
	if err != nil || decryptedToken1 != watch1.Token {
		t.Fatalf("decrypted channel token mismatch: err=%v got=%q want=%q", err, decryptedToken1, watch1.Token)
	}
	wantNextAction1 := wantExpiry1.Add(-time.Duration(driveLifecycle.Renewal.RenewBeforeSeconds) * time.Second)
	if !activeSub1.NextActionAt.Equal(wantNextAction1) {
		t.Fatalf("next_action_at = %s, want %s", activeSub1.NextActionAt, wantNextAction1)
	}

	// Step 4: Initial sync ping returns 200 {"status":"ignored"}, does not flag hydration or publish events.
	syncRec := sendDrivePushPing(router, slug, watch1.ChannelID, watch1.Token, watch1.ResourceID, "sync")
	if syncRec.Code != http.StatusOK || strings.TrimSpace(syncRec.Body.String()) != `{"status":"ignored"}` {
		t.Fatalf("sync ping status=%d body=%s", syncRec.Code, syncRec.Body.String())
	}
	if subAfterSync, _ := memStore.getSubscription(pendingSub.ID); subAfterSync.HydratePending {
		t.Fatal("sync ping unexpectedly flagged hydrate_pending")
	}
	if hydrateWakes.Load() != 0 {
		t.Fatalf("sync ping unexpectedly woke hydrate worker %d times", hydrateWakes.Load())
	}
	assertNoJetStreamWebhookMessage(t, jsSub)

	// Step 5: Bad-token ping returns 401 Unauthorized and does not flag hydration.
	badRec := sendDrivePushPing(router, slug, watch1.ChannelID, "wrong-channel-token", watch1.ResourceID, "change")
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("bad token ping status = %d, want 401", badRec.Code)
	}
	if subAfterBad, _ := memStore.getSubscription(pendingSub.ID); subAfterBad.HydratePending || hydrateWakes.Load() != 0 {
		t.Fatalf("bad token ping mutated hydration state: pending=%v wakes=%d", subAfterBad.HydratePending, hydrateWakes.Load())
	}

	// Step 6: Valid change ping returns 200 {"status":"accepted"} immediately without calling changes.list inline.
	changeRec := sendDrivePushPing(router, slug, watch1.ChannelID, watch1.Token, watch1.ResourceID, "change")
	if changeRec.Code != http.StatusOK || strings.TrimSpace(changeRec.Body.String()) != `{"status":"accepted"}` {
		t.Fatalf("change ping status=%d body=%s", changeRec.Code, changeRec.Body.String())
	}
	mockDrive.mu.Lock()
	inlineListCalls := len(mockDrive.listPageTokens)
	mockDrive.mu.Unlock()
	if inlineListCalls != 0 {
		t.Fatalf("ingress must not call drive.changes.list inline, got %d calls", inlineListCalls)
	}
	if subAfterChange, _ := memStore.getSubscription(pendingSub.ID); !subAfterChange.HydratePending || hydrateWakes.Load() != 1 {
		t.Fatalf("expected hydrate_pending=true and 1 wake after change ping, got pending=%v wakes=%d", subAfterChange.HydratePending, hydrateWakes.Load())
	}

	// Step 7: WebhookHydrateWorker.RunOnce fetches 2 pages (100 -> 101 -> 102), fans out 3 events, and commits cursor 102.
	hydSummary, err := hydrateWorker.RunOnce(ctx)
	if err != nil || hydSummary.Processed != 1 || hydSummary.PagesFetched != 2 || hydSummary.EventsPublished != 3 {
		t.Fatalf("hydrate summary=%+v err=%v", hydSummary, err)
	}
	msgs := drainJetStreamWebhookMessages(t, jsSub, 3)
	wantFileIDs := []string{"file-1", "file-2", "file-3"}
	for i, msg := range msgs {
		if !strings.HasSuffix(msg.Subject, ".docs-webhooks.change") {
			t.Fatalf("msg[%d] subject = %q, want suffix .docs-webhooks.change", i, msg.Subject)
		}
		if msg.Header.Get("X-Fused-User-Ref") != "user-alice" || msg.Header.Get("X-Fused-Connection-ID") != connID.String() ||
			msg.Header.Get("X-Fused-Channel-ID") != watch1.ChannelID || msg.Header.Get("X-Fused-Webhook-Provenance") != "hydrated" {
			t.Fatalf("msg[%d] headers = %v", i, msg.Header)
		}
		if gjson.GetBytes(msg.Data, "body.fileId").String() != wantFileIDs[i] ||
			gjson.GetBytes(msg.Data, "fused_connection.user_ref").String() != "user-alice" ||
			gjson.GetBytes(msg.Data, "fused_connection.connection_id").String() != connID.String() {
			t.Fatalf("msg[%d] payload = %s", i, string(msg.Data))
		}
	}
	subAfterHydrate, _ := memStore.getSubscription(pendingSub.ID)
	if gotToken := gjson.GetBytes(subAfterHydrate.State, "page_token").String(); gotToken != "102" || subAfterHydrate.HydratePending {
		t.Fatalf("post-hydrate state=%s pending=%v, want page_token=102 pending=false", string(subAfterHydrate.State), subAfterHydrate.HydratePending)
	}

	// Step 8: Advance clock past next_action_at -> recreate rotation preserves page_token 102 without re-calling startPageToken.
	clock.Set(wantNextAction1.Add(time.Minute))
	rotSummary, err := lifecycleWorker.RunOnce(ctx)
	if err != nil || rotSummary.Rotated != 1 {
		t.Fatalf("rotation summary=%+v err=%v", rotSummary, err)
	}
	mockDrive.mu.Lock()
	if mockDrive.startPageTokenCalls != 1 || len(mockDrive.watchRegistrations) != 2 {
		t.Fatalf("rotation must not re-call startPageToken: start=%d watch=%d", mockDrive.startPageTokenCalls, len(mockDrive.watchRegistrations))
	}
	watch2 := mockDrive.watchRegistrations[1]
	mockDrive.mu.Unlock()
	if watch2.ChannelID == watch1.ChannelID || watch2.Token == watch1.Token || watch2.PageToken != "102" {
		t.Fatalf("unexpected rotated watch registration: watch1=%+v watch2=%+v", watch1, watch2)
	}

	oldDraining, _ := memStore.getSubscription(pendingSub.ID)
	if oldDraining.Status != store.WebhookSubscriptionStatusDraining || oldDraining.SupersededBy == nil || oldDraining.DrainUntil == nil {
		t.Fatalf("expected old row draining with superseded_by and drain_until, got %+v", oldDraining)
	}
	wantDrainUntil := clock.Now().Add(time.Duration(driveLifecycle.Renewal.GraceWindowSeconds) * time.Second)
	if !oldDraining.DrainUntil.Equal(wantDrainUntil) {
		t.Fatalf("drain_until = %s, want %s", oldDraining.DrainUntil, wantDrainUntil)
	}
	newActive, ok := memStore.getSubscription(*oldDraining.SupersededBy)
	if !ok || newActive.Status != store.WebhookSubscriptionStatusActive || newActive.ChannelID != watch2.ChannelID {
		t.Fatalf("expected active replacement subscription, got ok=%v sub=%+v", ok, newActive)
	}
	if gotToken := gjson.GetBytes(newActive.State, "page_token").String(); gotToken != "102" {
		t.Fatalf("replacement page_token = %q, want 102", gotToken)
	}

	// Step 9: During grace window (now < drain_until), ping addressed to OLD channel_id + old token
	// is STILL accepted (200) and flags hydrate_pending on the NEW active replacement row.
	clock.Advance(2 * time.Minute)
	graceRec := sendDrivePushPing(router, slug, watch1.ChannelID, watch1.Token, watch1.ResourceID, "change")
	if graceRec.Code != http.StatusOK || strings.TrimSpace(graceRec.Body.String()) != `{"status":"accepted"}` {
		t.Fatalf("grace-window old-channel ping status=%d body=%s", graceRec.Code, graceRec.Body.String())
	}
	oldCheck, _ := memStore.getSubscription(oldDraining.ID)
	newCheck, _ := memStore.getSubscription(newActive.ID)
	if oldCheck.HydratePending || !newCheck.HydratePending {
		t.Fatalf("grace-window ping must flag replacement row only: old=%v new=%v", oldCheck.HydratePending, newCheck.HydratePending)
	}
	graceHydSummary, err := hydrateWorker.RunOnce(ctx)
	if err != nil || graceHydSummary.Processed != 1 || graceHydSummary.EventsPublished != 1 {
		t.Fatalf("grace-window hydrate summary=%+v err=%v", graceHydSummary, err)
	}
	graceMsgs := drainJetStreamWebhookMessages(t, jsSub, 1)
	if gjson.GetBytes(graceMsgs[0].Data, "body.fileId").String() != "file-4" ||
		graceMsgs[0].Header.Get("X-Fused-Channel-ID") != watch2.ChannelID {
		t.Fatalf("unexpected grace-window hydrated event: headers=%v body=%s", graceMsgs[0].Header, string(graceMsgs[0].Data))
	}
	if newAfterGrace, _ := memStore.getSubscription(newActive.ID); gjson.GetBytes(newAfterGrace.State, "page_token").String() != "103" {
		t.Fatalf("expected cursor 103 after grace-window hydration, got %s", string(newAfterGrace.State))
	}

	// Step 10: Advance clock past drain_until -> channels.stop called with old channel_id + resource_id,
	// old row transitions to stopped, and secret_ciphertext is wiped.
	clock.Set(wantDrainUntil.Add(time.Minute))
	stopSummary, err := lifecycleWorker.RunOnce(ctx)
	if err != nil || stopSummary.Stopped != 1 {
		t.Fatalf("drain stop summary=%+v err=%v", stopSummary, err)
	}
	mockDrive.mu.Lock()
	if len(mockDrive.stopCalls) != 1 || mockDrive.stopCalls[0].ChannelID != watch1.ChannelID || mockDrive.stopCalls[0].ResourceID != watch1.ResourceID {
		t.Fatalf("unexpected stop calls: %+v", mockDrive.stopCalls)
	}
	mockDrive.mu.Unlock()

	stoppedOld, _ := memStore.getSubscription(oldDraining.ID)
	if stoppedOld.Status != store.WebhookSubscriptionStatusStopped || len(stoppedOld.SecretCiphertext) != 0 {
		t.Fatalf("expected stopped old row with wiped secret_ciphertext, got status=%q secretLen=%d", stoppedOld.Status, len(stoppedOld.SecretCiphertext))
	}
	stillActive, _ := memStore.getSubscription(newActive.ID)
	if stillActive.Status != store.WebhookSubscriptionStatusActive {
		t.Fatalf("expected replacement row to remain active, got %q", stillActive.Status)
	}
}

// mockStripeServer simulates Stripe webhook endpoint creation and deletion for workspace-scoped E2E tests.
type mockStripeServer struct {
	mu                 sync.Mutex
	expectedAuthHeader string
	signingSecret      string
	createdURL         string
	createdEvents      []string
	deletedEndpoints   []string
}

// ServeHTTP enforces Bearer API key authentication and handles POST/DELETE /v1/webhook_endpoints.
func (m *mockStripeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != m.expectedAuthHeader {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/webhook_endpoints":
		var reqBody struct {
			URL           string   `json:"url"`
			EnabledEvents []string `json:"enabled_events"`
		}
		if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		m.mu.Lock()
		m.createdURL = reqBody.URL
		m.createdEvents = append([]string(nil), reqBody.EnabledEvents...)
		secret := m.signingSecret
		m.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":     "we_e2e_001",
			"secret": secret,
		})
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1/webhook_endpoints/"):
		endpointID := strings.TrimPrefix(r.URL.Path, "/v1/webhook_endpoints/")
		m.mu.Lock()
		m.deletedEndpoints = append(m.deletedEndpoints, endpointID)
		m.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": endpointID, "deleted": true})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// buildStripeSignaturePolicy constructs the standard Stripe v1 HMAC-SHA256 verification policy
// referencing ${webhook.secret} backed by the managed subscription's decrypted secret_ciphertext.
func buildStripeSignaturePolicy() *signaturepolicy.Config {
	return &signaturepolicy.Config{
		Version: signaturepolicy.VersionStructuredHeaders,
		Rules: []signaturepolicy.Rule{{
			Name: "stripe_v1",
			Kind: signaturepolicy.RuleEvent,
			Verification: signaturepolicy.Verification{
				Kind: signaturepolicy.VerificationSignature,
				Signature: &signaturepolicy.SignatureVerification{
					SecretRef: signaturepolicy.WebhookSecretPlaceholder,
					Signature: signaturepolicy.ValueSource{
						Location: signaturepolicy.LocationHeader,
						Name:     "Stripe-Signature",
						Field:    &signaturepolicy.HeaderFieldExtraction{Key: "v1", Separator: ",", Assignment: "="},
					},
					Timestamp: &signaturepolicy.SignatureTimestamp{
						Source: &signaturepolicy.ValueSource{
							Location: signaturepolicy.LocationHeader,
							Name:     "Stripe-Signature",
							Field:    &signaturepolicy.HeaderFieldExtraction{Key: "t", Separator: ",", Assignment: "="},
						},
						MaxAgeMs:    300_000,
						MaxFutureMs: 300_000,
					},
					Components: []signaturepolicy.InputComponent{
						{
							Kind: signaturepolicy.ComponentSource,
							Source: &signaturepolicy.ValueSource{
								Location: signaturepolicy.LocationHeader,
								Name:     "Stripe-Signature",
								Field:    &signaturepolicy.HeaderFieldExtraction{Key: "t", Separator: ",", Assignment: "="},
							},
						},
						{Kind: signaturepolicy.ComponentRawBody},
					},
					ComponentSeparator: ".",
					Algorithm:          signaturepolicy.AlgorithmHMACSHA256,
					Encoding:           signaturepolicy.EncodingHex,
					Comparison:         signaturepolicy.ComparisonConstantTime,
				},
			},
		}},
	}
}

// TestWebhookLifecycleE2E_StripeWorkspaceManagedSecretAndTeardown proves a workspace-scoped
// webhook captures provider-issued signing secrets encrypted at rest, verifies inbound HMAC-SHA256
// requests with that decrypted secret, and unregisters cleanly upon deletion.
func TestWebhookLifecycleE2E_StripeWorkspaceManagedSecretAndTeardown(t *testing.T) {
	ctx := context.Background()
	masterKey := []byte("abcdef0123456789abcdef0123456789")
	t0 := time.Now().UTC().Truncate(time.Second)
	clock := newE2EClock(t0)

	stripeLifecycle := loadWebhookLifecycleFixture(t, "v1_stripe.json")
	const signingSecret = "whsec_e2e_managed_secret_987654"
	mockStripe := &mockStripeServer{
		expectedAuthHeader: "Bearer sk_test_stripe_e2e",
		signingSecret:      signingSecret,
	}
	stripeServer := httptest.NewServer(mockStripe)
	t.Cleanup(stripeServer.Close)

	memStore := newE2EWebhookLifecycleStore(clock)
	router, js := setupE2EWebhookIngressRouter(t, memStore, masterKey, nil)

	accountID := uuid.New()
	serviceID := uuid.New()
	versionID := uuid.New()
	bucketID := uuid.New()
	webhookID := uuid.New()
	const slug = "stripev1e2eslug1"
	callbackURL := "https://engine.example.test/webhook/" + slug

	bearerReq := authrouting.Requirements{{Schemes: []authrouting.Requirement{{Scheme: "bearerAuth"}}}}
	memStore.seedContract(
		&fusedobject.ServiceMetadata{
			ID:               serviceID,
			ServiceVersionID: versionID,
			Name:             "stripe",
			BaseURL:          stripeServer.URL,
			AuthConfigs:      fusedobject.AuthConfigs{{Type: "http", Scheme: "bearer", Name: "bearerAuth"}},
		},
		&fusedobject.Endpoint{
			Name:                 "PostWebhookEndpoints",
			Method:               http.MethodPost,
			Path:                 "/v1/webhook_endpoints",
			RequestContent:       jsonRequestContent(),
			SecurityRequirements: bearerReq,
		},
		&fusedobject.Endpoint{
			Name:                 "DeleteWebhookEndpointsWebhookEndpoint",
			Method:               http.MethodDelete,
			Path:                 "/v1/webhook_endpoints/{webhook_endpoint}",
			Parameters:           []fusedobject.Parameter{{Name: "webhook_endpoint", In: "path", Type: "string", Required: true}},
			SecurityRequirements: bearerReq,
		},
	)

	wrappedDEK, dek, err := store.WrapDEK(masterKey)
	if err != nil {
		t.Fatalf("WrapDEK: %v", err)
	}
	encAPIKey, err := store.EncryptWithDEK(dek, "sk_test_stripe_e2e")
	if err != nil {
		t.Fatalf("EncryptWithDEK: %v", err)
	}
	memStore.seedSecrets(store.WorkspaceSecret{
		WorkspaceSecretMeta: store.WorkspaceSecretMeta{
			ID:             uuid.New(),
			BucketID:       bucketID,
			ServiceID:      serviceID,
			KeyName:        "bearerAuth",
			CredentialType: "bearer",
		},
		EncryptedDEK:   wrappedDEK,
		EncryptedValue: encAPIKey,
	})

	memStore.seedWebhook(store.BucketWebhook{
		ID:                  webhookID,
		AccountID:           accountID,
		BucketID:            bucketID,
		ServiceID:           serviceID,
		ServiceVersionID:    versionID,
		Name:                "billing-webhooks",
		Slug:                slug,
		AuthType:            "none",
		EventExtractionPath: "body.type",
		SignaturePolicy:     buildStripeSignaturePolicy(),
		CallbackURL:         callbackURL,
		LifecyclePolicy:     stripeLifecycle,
		ManagedConfig: &store.WebhookManagedConfig{
			AuthType: "bearer",
			AuthName: "bearerAuth",
			Events:   []string{"invoice.paid", "customer.subscription.deleted"},
		},
	})

	subjectFilter := "webhooks." + accountID.String() + "." + bucketID.String() + "." + serviceID.String() + ".billing-webhooks.>"
	jsSub, err := js.SubscribeSync(subjectFilter, nats.DeliverAll())
	if err != nil {
		t.Fatalf("subscribe JetStream %s: %v", subjectFilter, err)
	}
	t.Cleanup(func() { _ = jsSub.Unsubscribe() })

	pendingSub, err := memStore.UpsertPendingWebhookSubscription(ctx, store.WebhookSubscription{
		WebhookID:        webhookID,
		ServiceID:        serviceID,
		ServiceVersionID: versionID,
		BucketID:         bucketID,
		Scope:            webhooklifecycle.ScopeWorkspace,
		NextActionAt:     clock.Now(),
	})
	if err != nil {
		t.Fatalf("UpsertPendingWebhookSubscription: %v", err)
	}

	coordinator := sandbox.NewWebhookLifecycleCoordinator(
		memStore, masterKey,
		sandbox.WithWebhookLifecycleClock(clock.Now),
		sandbox.WithWebhookLifecycleDispatcher(engine.NewDispatcher()),
	)
	lifecycleWorker, err := NewWebhookLifecycleWorker(memStore, coordinator, WebhookLifecycleOptions{
		WorkerCount: 1,
		Now:         clock.Now,
	})
	if err != nil {
		t.Fatalf("NewWebhookLifecycleWorker: %v", err)
	}

	// Step 1: Register creates remote Stripe endpoint and encrypts returned whsec_... in secret_ciphertext.
	regSummary, err := lifecycleWorker.RunOnce(ctx)
	if err != nil || regSummary.Registered != 1 {
		t.Fatalf("stripe registration summary=%+v err=%v", regSummary, err)
	}
	activeSub, ok := memStore.getSubscription(pendingSub.ID)
	if !ok || activeSub.Status != store.WebhookSubscriptionStatusActive || activeSub.RemoteID != "we_e2e_001" {
		t.Fatalf("unexpected stripe active subscription: ok=%v sub=%+v", ok, activeSub)
	}
	decryptedSecret, err := sandbox.DecryptWebhookSubscriptionSecret(masterKey, activeSub.SecretCiphertext)
	if err != nil || decryptedSecret != signingSecret {
		t.Fatalf("decrypted stripe signing secret mismatch: err=%v got=%q", err, decryptedSecret)
	}

	// Step 2: Inbound HMAC-signed Stripe event verifies via decrypted secret_ciphertext and publishes to JetStream.
	const payload = `{"id":"evt_e2e_1","type":"invoice.paid","data":{"object":{"id":"in_123"}}}`
	ts := strconv.FormatInt(clock.Now().Unix(), 10)
	mac := hmac.New(sha256.New, []byte(signingSecret))
	_, _ = mac.Write([]byte(ts + "." + payload))
	sigHeader := "t=" + ts + ",v1=" + hex.EncodeToString(mac.Sum(nil))

	validReq := httptest.NewRequest(http.MethodPost, "/webhook/"+slug, bytes.NewBufferString(payload))
	validReq.Header.Set("Content-Type", "application/json")
	validReq.Header.Set("Stripe-Signature", sigHeader)
	validRec := httptest.NewRecorder()
	router.ServeHTTP(validRec, validReq)
	if validRec.Code != http.StatusOK {
		t.Fatalf("valid signed stripe webhook status=%d body=%s", validRec.Code, validRec.Body.String())
	}
	msgs := drainJetStreamWebhookMessages(t, jsSub, 1)
	if !strings.HasSuffix(msgs[0].Subject, ".billing-webhooks.invoice.paid") {
		t.Fatalf("stripe JetStream subject = %q", msgs[0].Subject)
	}

	// Tampered signature must fail with 401 Unauthorized and publish nothing.
	badReq := httptest.NewRequest(http.MethodPost, "/webhook/"+slug, bytes.NewBufferString(payload))
	badReq.Header.Set("Content-Type", "application/json")
	badReq.Header.Set("Stripe-Signature", "t="+ts+",v1=deadbeef")
	badRec := httptest.NewRecorder()
	router.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("tampered stripe webhook status = %d, want 401", badRec.Code)
	}
	assertNoJetStreamWebhookMessage(t, jsSub)

	// Step 3: Webhook deletion drains the subscription and calls DELETE /v1/webhook_endpoints/we_e2e_001.
	drained, err := memStore.DrainWebhookSubscriptionsByWebhookID(ctx, webhookID, clock.Now())
	if err != nil || drained != 1 {
		t.Fatalf("DrainWebhookSubscriptionsByWebhookID drained=%d err=%v", drained, err)
	}
	stopSummary, err := lifecycleWorker.RunOnce(ctx)
	if err != nil || stopSummary.Stopped != 1 {
		t.Fatalf("stripe teardown summary=%+v err=%v", stopSummary, err)
	}
	mockStripe.mu.Lock()
	if len(mockStripe.deletedEndpoints) != 1 || mockStripe.deletedEndpoints[0] != "we_e2e_001" {
		t.Fatalf("expected DELETE /v1/webhook_endpoints/we_e2e_001, got %+v", mockStripe.deletedEndpoints)
	}
	mockStripe.mu.Unlock()

	stoppedSub, _ := memStore.getSubscription(pendingSub.ID)
	if stoppedSub.Status != store.WebhookSubscriptionStatusStopped || len(stoppedSub.SecretCiphertext) != 0 {
		t.Fatalf("expected stopped stripe subscription with wiped secret, got status=%q secretLen=%d", stoppedSub.Status, len(stoppedSub.SecretCiphertext))
	}
}
