package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/Usefused/engine/internal/shared/cache"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/messaging"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/Usefused/engine/internal/shared/observability"
)

// cachedStore wraps a store.Store with an in-memory cache to ensure
// sub-millisecond local resolution, guaranteeing ultra-low latency and
// offline resilience across the Engine API surface.
type cachedStore struct {
	Store
	cache                 *cache.InMemoryCache
	runtime               *runtimeCacheState
	nc                    *messaging.NATSClient
	appRuntimeInvalidator AppRuntimeInvalidator
}

var _ AuthConnectionRefreshStore = (*cachedStore)(nil)
var _ WebhookSubscriptionStore = (*cachedStore)(nil)
var _ ExecutionTokenStore = (*cachedStore)(nil)
var _ WorkspaceServiceOwnerStore = (*cachedStore)(nil)
var _ AppFamilyOwnerStore = (*cachedStore)(nil)
var _ BucketWebhookStore = (*cachedStore)(nil)
var _ TriggerStore = (*cachedStore)(nil)
var _ ExecutionRequestStore = (*cachedStore)(nil)
var _ OperationCacheStore = (*cachedStore)(nil)

// AppRuntimeInvalidator terminates volatile consumers holding one exact immutable app authorization.
type AppRuntimeInvalidator interface {
	InvalidateAppRuntime(uuid.UUID) int
}

// NewCachedStore builds the runtime cache without optional volatile-consumer teardown.
func NewCachedStore(delegate Store, nc *messaging.NATSClient) Store {
	return NewCachedStoreWithAppRuntimeInvalidator(delegate, nc, nil)
}

// NewCachedStoreWithAppRuntimeInvalidator couples durable app transitions to exact live-consumer invalidation.
func NewCachedStoreWithAppRuntimeInvalidator(delegate Store, nc *messaging.NATSClient, invalidator AppRuntimeInvalidator) Store {
	cs := &cachedStore{
		Store: delegate, cache: cache.NewInMemoryCache(), runtime: newRuntimeCacheState(),
		nc: nc, appRuntimeInvalidator: invalidator,
	}
	cs.subscribeCacheInvalidations()

	return cs
}

func (s *cachedStore) LoadEngineInstallationID(ctx context.Context) (uuid.UUID, error) {
	repository, ok := s.Store.(EngineInstallationStore)
	if !ok {
		return uuid.Nil, errors.New("store does not support Engine installation identity")
	}
	return repository.LoadEngineInstallationID(ctx)
}

// SetWorkspaceServiceRegistrySource delegates service provenance persistence to the underlying SQL store.
func (s *cachedStore) SetWorkspaceServiceRegistrySource(ctx context.Context, serviceID uuid.UUID, source string) error {
	repository, ok := s.Store.(WorkspaceServiceRegistryStore)
	// Transitional test doubles without provenance storage safely skip persistence.
	if !ok {
		return nil
	}
	return repository.SetWorkspaceServiceRegistrySource(ctx, serviceID, source)
}

// GetWorkspaceServiceRegistrySources delegates batched service provenance lookups to the underlying SQL store.
func (s *cachedStore) GetWorkspaceServiceRegistrySources(ctx context.Context, serviceIDs []uuid.UUID) (map[uuid.UUID]string, error) {
	repository, ok := s.Store.(WorkspaceServiceRegistryStore)
	// Return an empty map when a test double does not implement provenance tracking.
	if !ok {
		return map[uuid.UUID]string{}, nil
	}
	return repository.GetWorkspaceServiceRegistrySources(ctx, serviceIDs)
}

func (s *cachedStore) LoadDefaultBucketID(ctx context.Context) (uuid.UUID, error) {
	loader, ok := s.Store.(interface {
		LoadDefaultBucketID(context.Context) (uuid.UUID, error)
	})
	if !ok {
		return uuid.Nil, errors.New("store does not support default bucket lookup")
	}
	return loader.LoadDefaultBucketID(ctx)
}

func (s *cachedStore) CountProjectedActiveServices(ctx context.Context, desiredIDs, removableIDs []uuid.UUID) (int, int, error) {
	counter, ok := s.Store.(WorkspaceServiceCapacityStore)
	if !ok {
		return 0, 0, errors.New("store does not support workspace service capacity")
	}
	return counter.CountProjectedActiveServices(ctx, desiredIDs, removableIDs)
}

func (s *cachedStore) ListEngineExecutionEventsByApp(ctx context.Context, filter EngineExecutionFilter) ([]models.EngineExecutionEvent, int64, error) {
	reader, ok := s.Store.(AppExecutionEventReader)
	if !ok {
		return nil, 0, errors.New("store does not support app execution activity")
	}
	return reader.ListEngineExecutionEventsByApp(ctx, filter)
}

func (s *cachedStore) GetEngineExecutionAnalyticsByApp(ctx context.Context, filter EngineExecutionFilter) (models.AppExecutionAnalytics, error) {
	reader, ok := s.Store.(AppExecutionAnalyticsReader)
	if !ok {
		return models.AppExecutionAnalytics{}, errors.New("store does not support app execution analytics")
	}
	return reader.GetEngineExecutionAnalyticsByApp(ctx, filter)
}

func (s *cachedStore) UpsertSecret(ctx context.Context, secret WorkspaceSecret) error {
	err := s.Store.UpsertSecret(ctx, secret)
	if err == nil {
		s.invalidateSecretCaches(secret.BucketID, []WorkspaceSecret{secret})
	}
	return err
}

// UpsertSecrets mirrors Store's transaction boundary before invalidating
// caches, preserving hot-path credential consistency after paired rotations.
func (s *cachedStore) UpsertSecrets(ctx context.Context, secrets []WorkspaceSecret) error {
	err := s.Store.UpsertSecrets(ctx, secrets)
	if err != nil || len(secrets) == 0 {
		return err
	}
	// Batch writes are used for paired auth material. Cache invalidation waits
	// until the transaction commits so dispatch never observes a half-rotated
	// credential family from this Engine node.
	secretsByBucket := map[uuid.UUID][]WorkspaceSecret{}
	for _, secret := range secrets {
		secretsByBucket[secret.BucketID] = append(secretsByBucket[secret.BucketID], secret)
	}
	for bucketID, bucketSecrets := range secretsByBucket {
		s.invalidateSecretCaches(bucketID, bucketSecrets)
	}
	return nil
}

// RemoveWorkspaceServices forwards atomic membership removal because the
// cache wrapper does not retain workspace-service rows itself.
func (s *cachedStore) RemoveWorkspaceServices(ctx context.Context, serviceIDs []uuid.UUID) error {
	repository, ok := s.Store.(WorkspaceServiceBatchRemovalStore)
	// Composite removal cannot safely fall back to order-dependent single deletes.
	if !ok {
		return errors.New("store does not support workspace service batch removal")
	}
	return repository.RemoveWorkspaceServices(ctx, serviceIDs)
}

// invalidateSecretCaches clears exact keys plus bucket list caches because
// dispatch may resolve either shape depending on auth type and SDK scope.
func (s *cachedStore) invalidateSecretCaches(bucketID uuid.UUID, secrets []WorkspaceSecret) {
	for _, secret := range secrets {
		s.cache.Delete(secretCacheKey(secret.BucketID, secret.ServiceID, secret.KeyName))
	}
	// Clear secret caches locally and synchronously because dispatch reads
	// them on the hot path. Publishing to NATS below still propagates the
	// invalidation to other nodes, but this node must not wait for its own
	// async message before it stops serving a credential it just rotated.
	s.cache.DeletePrefix("list_secrets:" + bucketID.String() + ":")
	if s.nc != nil && s.nc.Conn != nil {
		s.nc.Conn.Publish("engine.cache.invalidate.secrets."+bucketID.String(), nil)
	}
}

// NotifyAppRuntimeChanged invalidates both the store DTOs and the connected
// SDK object cache because an apply can change selections and derived metadata.
func (s *cachedStore) NotifyAppRuntimeChanged(ctx context.Context, appID uuid.UUID) {
	s.invalidateRuntimeConfiguration(ctx)
	propagation := s.publishCacheInvalidation(sdkScopeInvalidationSubject + appID.String())
	recordRuntimeCacheInvalidation(ctx, "sdk_scope", propagation)
}

// IsWorkspaceServiceVersionActive forwards the exact SQL lookup rather than
// hiding the optional capability behind the cache wrapper used by the Engine.
func (s *cachedStore) IsWorkspaceServiceVersionActive(ctx context.Context, serviceID, serviceVersionID uuid.UUID) (bool, error) {
	delegate, ok := s.Store.(WorkspaceServiceVersionStatusStore)
	if !ok {
		return false, errors.New("workspace service version status store is unavailable")
	}
	return delegate.IsWorkspaceServiceVersionActive(ctx, serviceID, serviceVersionID)
}

func (s *cachedStore) GetWorkspaceServiceVersion(ctx context.Context, serviceID, serviceVersionID uuid.UUID) (*WorkspaceServiceVersion, error) {
	delegate, ok := s.Store.(WorkspaceServiceVersionLookupStore)
	if !ok {
		return nil, errors.New("workspace service version lookup store is unavailable")
	}
	return delegate.GetWorkspaceServiceVersion(ctx, serviceID, serviceVersionID)
}

// authConnectionRefreshDelegate resolves the optional refresh capability from
// the wrapped store without bypassing the Engine's production cache wrapper.
func (s *cachedStore) authConnectionRefreshDelegate() (AuthConnectionRefreshStore, error) {
	delegate, ok := s.Store.(AuthConnectionRefreshStore)
	if !ok {
		return nil, errors.New("auth connection refresh store is unavailable")
	}
	return delegate, nil
}

// ClaimAuthConnectionsForRefresh forwards the worker's atomic SKIP LOCKED page
// claim unchanged; token rows are intentionally never cached.
func (s *cachedStore) ClaimAuthConnectionsForRefresh(ctx context.Context, cutoff, passStartedAt, now, leaseExpiresAt time.Time, limit int) ([]AuthConnectionRefreshClaim, error) {
	delegate, err := s.authConnectionRefreshDelegate()
	if err != nil {
		return nil, err
	}
	return delegate.ClaimAuthConnectionsForRefresh(ctx, cutoff, passStartedAt, now, leaseExpiresAt, limit)
}

// TryClaimAuthConnectionRefresh forwards the request-time lease without
// populating any credential cache entry or accepting mutable version context.
func (s *cachedStore) TryClaimAuthConnectionRefresh(ctx context.Context, id uuid.UUID, now, leaseExpiresAt time.Time) (*AuthConnectionRefreshClaim, error) {
	delegate, err := s.authConnectionRefreshDelegate()
	if err != nil {
		return nil, err
	}
	return delegate.TryClaimAuthConnectionRefresh(ctx, id, now, leaseExpiresAt)
}

// CompleteAuthConnectionRefresh forwards the lease-token CAS so rotated token
// material is committed only by the current owner.
func (s *cachedStore) CompleteAuthConnectionRefresh(ctx context.Context, id, leaseToken uuid.UUID, refreshed AuthConnection, refreshedAt time.Time) (*AuthConnection, bool, error) {
	delegate, err := s.authConnectionRefreshDelegate()
	if err != nil {
		return nil, false, err
	}
	return delegate.CompleteAuthConnectionRefresh(ctx, id, leaseToken, refreshed, refreshedAt)
}

// ReleaseAuthConnectionRefresh forwards transient retry state while preserving
// the raw PostgreSQL adapter as the only lease transition implementation.
func (s *cachedStore) ReleaseAuthConnectionRefresh(ctx context.Context, id, leaseToken uuid.UUID, retryNotBefore time.Time, failureCode, traceID string, failedAt time.Time) (bool, error) {
	delegate, err := s.authConnectionRefreshDelegate()
	if err != nil {
		return false, err
	}
	return delegate.ReleaseAuthConnectionRefresh(ctx, id, leaseToken, retryNotBefore, failureCode, traceID, failedAt)
}

// MarkAuthConnectionReconnectRequired forwards the permanent provider-grant
// transition without caching security-sensitive connection state.
func (s *cachedStore) MarkAuthConnectionReconnectRequired(ctx context.Context, id, leaseToken uuid.UUID, failureCode, traceID string, failedAt time.Time) (bool, error) {
	delegate, err := s.authConnectionRefreshDelegate()
	if err != nil {
		return false, err
	}
	return delegate.MarkAuthConnectionReconnectRequired(ctx, id, leaseToken, failureCode, traceID, failedAt)
}

// GetAuthConnectionByID forwards an internal contention reload; tenant-facing
// paths still use bucket-authorized connection lookups from Store.
func (s *cachedStore) GetAuthConnectionByID(ctx context.Context, id uuid.UUID) (*AuthConnection, error) {
	delegate, err := s.authConnectionRefreshDelegate()
	if err != nil {
		return nil, err
	}
	return delegate.GetAuthConnectionByID(ctx, id)
}

func (s *cachedStore) ListWorkspaceServiceVersionsMissingContractSnapshots(ctx context.Context, limit int) ([]WorkspaceServiceVersion, error) {
	delegate, ok := s.Store.(WorkspaceServiceVersionContractBackfillStore)
	if !ok {
		return nil, errors.New("workspace service version contract backfill store is unavailable")
	}
	return delegate.ListWorkspaceServiceVersionsMissingContractSnapshots(ctx, limit)
}

func (s *cachedStore) DeleteSecret(ctx context.Context, bucketID uuid.UUID, serviceID uuid.UUID, keyName string) error {
	err := s.Store.DeleteSecret(ctx, bucketID, serviceID, keyName)
	if err == nil {
		s.cache.Delete(secretCacheKey(bucketID, serviceID, keyName))
		s.cache.DeletePrefix("list_secrets:" + bucketID.String() + ":")
		if s.nc != nil && s.nc.Conn != nil {
			s.nc.Conn.Publish("engine.cache.invalidate.secrets."+bucketID.String(), nil)
		}
	}
	return err
}

func (s *cachedStore) DeleteSecrets(ctx context.Context, bucketID uuid.UUID, serviceID uuid.UUID, keyNames []string) error {
	err := s.Store.DeleteSecrets(ctx, bucketID, serviceID, keyNames)
	if err != nil {
		return err
	}
	secrets := make([]WorkspaceSecret, 0, len(keyNames))
	for _, keyName := range keyNames {
		secrets = append(secrets, WorkspaceSecret{WorkspaceSecretMeta: WorkspaceSecretMeta{BucketID: bucketID, ServiceID: serviceID, KeyName: keyName}})
	}
	s.invalidateSecretCaches(bucketID, secrets)
	return nil
}

func (s *cachedStore) VerifyWorkspaceOwner(ctx context.Context, accountID uuid.UUID) error {
	return s.Store.VerifyWorkspaceOwner(ctx, accountID)
}

func (s *cachedStore) GetLatestWorkspaceServiceVersion(ctx context.Context, accountID uuid.UUID, serviceID uuid.UUID) (string, error) {
	step := observability.ThreadFromContext(ctx).Step("Cache: GetLatestWorkspaceServiceVersion")

	key := "workspace_service_version:" + accountID.String() + ":" + serviceID.String()
	if val, ok := s.cache.Get(key); ok {
		step.Success(ctx)
		return val.(string), nil
	}

	step.SubStep("Cache miss, querying DB", nil)
	version, err := s.Store.GetLatestWorkspaceServiceVersion(ctx, accountID, serviceID)
	if err == nil {
		s.cache.Set(key, version, 5*time.Minute)
		step.Success(ctx)
	} else {
		step.Error(ctx, err)
	}
	return version, err
}

func (s *cachedStore) GetSecret(ctx context.Context, bucketID, serviceID uuid.UUID, keyName string) (*WorkspaceSecret, error) {
	key := secretCacheKey(bucketID, serviceID, keyName)
	if val, ok := s.cache.Get(key); ok {
		sec, ok := cachedSecretValue(val)
		if !ok {
			return nil, nil
		}
		return sec, nil
	}

	sec, err := s.Store.GetSecret(ctx, bucketID, serviceID, keyName)
	if err == nil {
		// Cache the result including not-found (nil) to avoid DB hammering
		// for non-existent secrets on every webhook request.
		s.cache.Set(key, sec, 5*time.Minute)
	}
	return sec, err
}

func (s *cachedStore) GetSecrets(ctx context.Context, bucketID, serviceID uuid.UUID, keyNames []string) ([]WorkspaceSecret, error) {
	keyNames = uniqueSecretKeyNames(keyNames)
	if len(keyNames) == 0 {
		return nil, nil
	}
	cached, missing := s.cachedSecrets(bucketID, serviceID, keyNames)
	if len(missing) == 0 {
		return cached, nil
	}
	fetched, err := s.Store.GetSecrets(ctx, bucketID, serviceID, missing)
	if err != nil {
		return nil, err
	}
	s.cacheFetchedSecrets(bucketID, serviceID, missing, fetched)
	return append(cached, fetched...), nil
}

func (s *cachedStore) GetFirstCompleteSecretSet(ctx context.Context, bucketID, serviceID uuid.UUID, alternatives []SecretKeyAlternative) ([]WorkspaceSecret, error) {
	// Selection must happen atomically in the database; composing per-key cache
	// hits here could mix OR branches or turn the hot path into N+1 lookups.
	return s.Store.GetFirstCompleteSecretSet(ctx, bucketID, serviceID, alternatives)
}

func (s *cachedStore) GetAppBucketCredentialPresence(ctx context.Context, bucketID uuid.UUID, requirements []AppCredentialRequirement) ([]AppCredentialPresence, error) {
	repository, ok := s.Store.(AppBucketReadinessStore)
	if !ok {
		return nil, errors.New("store does not support app bucket readiness")
	}
	// Readiness intentionally bypasses the per-secret cache: the database must
	// evaluate the complete requested set atomically for both plan and apply.
	return repository.GetAppBucketCredentialPresence(ctx, bucketID, requirements)
}

func (s *cachedStore) GetBucketValues(ctx context.Context, bucketID, serviceID uuid.UUID, keyNames []string) ([]BucketValue, error) {
	// Not caching bucket values yet, fall through to underlying store.
	return s.Store.GetBucketValues(ctx, bucketID, serviceID, keyNames)
}

func (s *cachedStore) cachedSecrets(bucketID, serviceID uuid.UUID, keyNames []string) ([]WorkspaceSecret, []string) {
	var cached []WorkspaceSecret
	var missing []string
	for _, keyName := range keyNames {
		val, ok := s.cache.Get(secretCacheKey(bucketID, serviceID, keyName))
		if !ok {
			missing = append(missing, keyName)
			continue
		}
		if sec, ok := cachedSecretValue(val); ok {
			cached = append(cached, *sec)
		}
	}
	return cached, missing
}

func (s *cachedStore) cacheFetchedSecrets(bucketID, serviceID uuid.UUID, requested []string, fetched []WorkspaceSecret) {
	fetchedByKey := workspaceSecretsByKey(fetched)
	for _, keyName := range requested {
		sec := fetchedByKey[keyName]
		// Cache nil misses too; selected auth should not turn a missing optional
		// secret into repeated DB work on every request.
		if sec == nil {
			s.cache.Set(secretCacheKey(bucketID, serviceID, keyName), nil, 5*time.Minute)
			continue
		}
		s.cache.Set(secretCacheKey(bucketID, serviceID, keyName), sec, 5*time.Minute)
	}
}

func cachedSecretValue(val any) (*WorkspaceSecret, bool) {
	if val == nil {
		return nil, false
	}
	sec, _ := val.(*WorkspaceSecret)
	return sec, sec != nil
}

func workspaceSecretsByKey(secrets []WorkspaceSecret) map[string]*WorkspaceSecret {
	out := make(map[string]*WorkspaceSecret, len(secrets))
	for i := range secrets {
		out[secrets[i].KeyName] = &secrets[i]
	}
	return out
}

func secretCacheKey(bucketID, serviceID uuid.UUID, keyName string) string {
	return "secret:" + bucketID.String() + ":" + serviceID.String() + ":" + keyName
}

// workspaceProfileStore unwraps the optional targeted capability explicitly so
// the cache layer cannot make runtime fall back to broad bucket reads.
func (s *cachedStore) workspaceProfileStore() (WorkspaceProfileStore, error) {
	delegate, ok := s.Store.(WorkspaceProfileStore)
	if !ok {
		return nil, errors.New("connection profile store is unavailable")
	}
	return delegate, nil
}

// UpsertWorkspaceProfileOverride invalidates only after the atomic profile and
// binding replacement commits, so execution never caches a half-written view.
func (s *cachedStore) UpsertWorkspaceProfileOverride(ctx context.Context, profile WorkspaceConnectionProfile, bindings []WorkspaceConnectionBinding) (*WorkspaceConnectionProfile, error) {
	delegate, err := s.workspaceProfileStore()
	if err != nil {
		return nil, err
	}
	stored, err := delegate.UpsertWorkspaceProfileOverride(ctx, profile, bindings)
	if err == nil {
		s.invalidateRuntimeConfiguration(ctx)
	}
	return stored, err
}

// ResetWorkspaceProfile clears the effective binding cache after the baseline
// fallback becomes visible in the database.
func (s *cachedStore) ResetWorkspaceProfile(ctx context.Context, serviceID, serviceVersionID uuid.UUID, authType string) error {
	delegate, err := s.workspaceProfileStore()
	if err != nil {
		return err
	}
	err = delegate.ResetWorkspaceProfile(ctx, serviceID, serviceVersionID, authType)
	if err == nil {
		s.invalidateRuntimeConfiguration(ctx)
	}
	return err
}

// GetEffectiveWorkspaceProfile preserves the delegate's exact composite lookup semantics.
func (s *cachedStore) GetEffectiveWorkspaceProfile(ctx context.Context, serviceID, serviceVersionID uuid.UUID, authType string) (*WorkspaceConnectionProfile, error) {
	delegate, err := s.workspaceProfileStore()
	if err != nil {
		return nil, err
	}
	return delegate.GetEffectiveWorkspaceProfile(ctx, serviceID, serviceVersionID, authType)
}

// GetEffectiveWorkspaceProfiles retains the delegate's one-query batch read
// across pinned versions instead of looping through the single-profile method.
func (s *cachedStore) GetEffectiveWorkspaceProfiles(ctx context.Context, refs []WorkspaceProfileRef) ([]WorkspaceConnectionProfile, error) {
	delegate, err := s.workspaceProfileStore()
	if err != nil {
		return nil, err
	}
	return delegate.GetEffectiveWorkspaceProfiles(ctx, refs)
}

// ListWorkspaceProfileBindings forwards the already scoped admin query unchanged.
func (s *cachedStore) ListWorkspaceProfileBindings(ctx context.Context, serviceID, serviceVersionID uuid.UUID, authType string) ([]WorkspaceConnectionBinding, error) {
	delegate, err := s.workspaceProfileStore()
	if err != nil {
		return nil, err
	}
	return delegate.ListWorkspaceProfileBindings(ctx, serviceID, serviceVersionID, authType)
}

// ListWorkspaceBindingsForExecution caches the complete SQL-filtered result;
// it never broad-loads bindings for filtering in Go.
func (s *cachedStore) ListWorkspaceBindingsForExecution(ctx context.Context, bucketID, serviceID, serviceVersionID uuid.UUID, authType, operationID string) ([]WorkspaceConnectionBinding, error) {
	delegate, err := s.workspaceProfileStore()
	if err != nil {
		return nil, err
	}
	key := runtimeBindingsKey(bucketID, serviceID, serviceVersionID, authType, operationID)
	return loadRuntimeValue(ctx, s.runtime, key, "workspace_bindings", cloneWorkspaceBindings, func(loadCtx context.Context) ([]WorkspaceConnectionBinding, error) {
		return delegate.ListWorkspaceBindingsForExecution(loadCtx, bucketID, serviceID, serviceVersionID, authType, operationID)
	})
}

// MarkWorkspaceProfilePublished is bookkeeping only (no cached read depends on
// it directly), so it simply delegates without any cache invalidation.
func (s *cachedStore) MarkWorkspaceProfilePublished(ctx context.Context, serviceID, serviceVersionID uuid.UUID, authType string) error {
	delegate, err := s.workspaceProfileStore()
	if err != nil {
		return err
	}
	return delegate.MarkWorkspaceProfilePublished(ctx, serviceID, serviceVersionID, authType)
}

// ReconcileWorkspaceProfiles keeps multi-version workspace apply on the
// delegate's fixed-query transaction instead of expanding it into per-version writes.
func (s *cachedStore) ReconcileWorkspaceProfiles(ctx context.Context, replacements []WorkspaceProfileReplacement, deletes []WorkspaceProfileRef) error {
	delegate, ok := s.Store.(WorkspaceProfileBatchStore)
	if !ok {
		return errors.New("connection profile batch store is unavailable")
	}
	err := delegate.ReconcileWorkspaceProfiles(ctx, replacements, deletes)
	if err == nil {
		s.invalidateRuntimeConfiguration(ctx)
	}
	return err
}

func (s *cachedStore) SaveRuntimeEntitlement(ctx context.Context, entitlement models.RuntimeEntitlement) error {
	delegate, ok := s.Store.(interface {
		SaveRuntimeEntitlement(context.Context, models.RuntimeEntitlement) error
	})
	if !ok {
		return errors.New("runtime entitlement store is unavailable")
	}
	return delegate.SaveRuntimeEntitlement(ctx, entitlement)
}

func (s *cachedStore) GetRuntimeEntitlement(ctx context.Context) (models.RuntimeEntitlement, error) {
	delegate, ok := s.Store.(interface {
		GetRuntimeEntitlement(context.Context) (models.RuntimeEntitlement, error)
	})
	if !ok {
		return models.DefaultRuntimeEntitlement(), errors.New("runtime entitlement store is unavailable")
	}
	return delegate.GetRuntimeEntitlement(ctx)
}

func (s *cachedStore) ListPendingRuntimeUsageReports(ctx context.Context, limit int) ([]models.EngineUsageReport, error) {
	delegate, ok := s.Store.(interface {
		ListPendingRuntimeUsageReports(context.Context, int) ([]models.EngineUsageReport, error)
	})
	if !ok {
		return nil, errors.New("runtime usage report store is unavailable")
	}
	return delegate.ListPendingRuntimeUsageReports(ctx, limit)
}

func (s *cachedStore) MarkRuntimeUsageReportsFlushed(ctx context.Context, reportIDs []uuid.UUID, flushedAt time.Time) error {
	delegate, ok := s.Store.(interface {
		MarkRuntimeUsageReportsFlushed(context.Context, []uuid.UUID, time.Time) error
	})
	if !ok {
		return errors.New("runtime usage report store is unavailable")
	}
	return delegate.MarkRuntimeUsageReportsFlushed(ctx, reportIDs, flushedAt)
}

func (s *cachedStore) UpsertServiceContractSnapshot(ctx context.Context, snapshot ServiceContractSnapshot) (*ServiceContractSnapshot, error) {
	delegate, err := s.serviceContractSnapshotStore()
	if err != nil {
		return nil, err
	}
	return delegate.UpsertServiceContractSnapshot(ctx, snapshot)
}

func (s *cachedStore) GetServiceContractMetadata(ctx context.Context, serviceID, serviceVersionID uuid.UUID) (*fusedobject.ServiceMetadata, error) {
	delegate, err := s.serviceContractSnapshotStore()
	if err != nil {
		return nil, err
	}
	return delegate.GetServiceContractMetadata(ctx, serviceID, serviceVersionID)
}

// ListServiceContractMetadata forwards the fixed-query cold-cache read because
// the runtime cache, rather than this wrapper, owns app-scope refcounts.
func (s *cachedStore) ListServiceContractMetadata(ctx context.Context, refs []ServiceContractMetadataRef) (map[ServiceContractMetadataRef]*fusedobject.ServiceMetadata, error) {
	delegate, ok := s.Store.(ServiceContractMetadataBatchStore)
	// Refusing a scalar fallback keeps cold initialization query count bounded.
	if !ok {
		return nil, errors.New("service contract metadata batch store is unavailable")
	}
	return delegate.ListServiceContractMetadata(ctx, refs)
}

func (s *cachedStore) GetServiceContractEndpointByName(ctx context.Context, serviceID, serviceVersionID uuid.UUID, endpointName string) (*fusedobject.Endpoint, error) {
	delegate, err := s.serviceContractSnapshotStore()
	if err != nil {
		return nil, err
	}
	return delegate.GetServiceContractEndpointByName(ctx, serviceID, serviceVersionID, endpointName)
}

// GetServiceContractEndpointBySurfaceAndName delegates surface-scoped endpoint lookups through the shared store helper.
func (s *cachedStore) GetServiceContractEndpointBySurfaceAndName(ctx context.Context, serviceID, serviceVersionID uuid.UUID, surface, endpointName string) (*fusedobject.Endpoint, error) {
	delegate, err := s.serviceContractSnapshotStore()
	// Fail closed if the underlying store lacks contract snapshot support altogether.
	if err != nil {
		return nil, err
	}
	return LookupServiceContractEndpointBySurface(ctx, delegate, serviceID, serviceVersionID, surface, endpointName)
}

func (s *cachedStore) ListServiceContractEndpointsByNames(ctx context.Context, serviceID, serviceVersionID uuid.UUID, endpointNames []string) ([]fusedobject.Endpoint, error) {
	delegate, err := s.serviceContractSnapshotStore()
	if err != nil {
		return nil, err
	}
	return delegate.ListServiceContractEndpointsByNames(ctx, serviceID, serviceVersionID, endpointNames)
}

func (s *cachedStore) ListServiceContractEndpointsForSelections(ctx context.Context, selections []ServiceContractEndpointSelection, endpointNames []string) ([]ServiceContractEndpointMatch, error) {
	delegate, err := s.serviceContractSnapshotStore()
	if err != nil {
		return nil, err
	}
	return delegate.ListServiceContractEndpointsForSelections(ctx, selections, endpointNames)
}

func (s *cachedStore) ListServiceContractWebhooksForSelections(ctx context.Context, selections []ServiceContractWebhookSelection) ([]ServiceContractWebhookMatch, error) {
	delegate, ok := s.Store.(ServiceContractWebhookSelectionBatchStore)
	if !ok {
		return nil, nil
	}
	return delegate.ListServiceContractWebhooksForSelections(ctx, selections)
}

func (s *cachedStore) ListServiceContractEndpointsByIDs(ctx context.Context, serviceID, serviceVersionID uuid.UUID, endpointIDs []uuid.UUID) ([]fusedobject.Endpoint, error) {
	delegate, err := s.serviceContractSnapshotStore()
	if err != nil {
		return nil, err
	}
	return delegate.ListServiceContractEndpointsByIDs(ctx, serviceID, serviceVersionID, endpointIDs)
}

func (s *cachedStore) ListServiceContractOperations(ctx context.Context, serviceID, serviceVersionID uuid.UUID) ([]fusedobject.Endpoint, error) {
	delegate, err := s.serviceContractSnapshotStore()
	if err != nil {
		return nil, err
	}
	return delegate.ListServiceContractOperations(ctx, serviceID, serviceVersionID)
}

// workspaceConnectSyncStore unwraps effective profile export from the delegate.
func (s *cachedStore) workspaceConnectSyncStore() (WorkspaceConnectSyncStore, error) {
	delegate, ok := s.Store.(WorkspaceConnectSyncStore)
	// A cache wrapper cannot synthesize an optional profile capability.
	if !ok {
		return nil, errors.New("workspace connect profile sync is unavailable")
	}
	return delegate, nil
}

func (s *cachedStore) workspaceExecutionPolicyStore() (WorkspaceExecutionPolicyStore, error) {
	delegate, ok := s.Store.(WorkspaceExecutionPolicyStore)
	if !ok {
		return nil, errors.New("workspace execution policy store is unavailable")
	}
	return delegate, nil
}

// UpsertWorkspaceExecutionPolicyOverride invalidates after commit so runtime
// metadata cannot retain the policy that the user or agent just replaced.
func (s *cachedStore) UpsertWorkspaceExecutionPolicyOverride(ctx context.Context, override WorkspaceExecutionPolicyOverride) (*WorkspaceExecutionPolicyOverride, error) {
	delegate, err := s.workspaceExecutionPolicyStore()
	if err != nil {
		return nil, err
	}
	stored, err := delegate.UpsertWorkspaceExecutionPolicyOverride(ctx, override)
	if err == nil {
		s.invalidateRuntimeConfiguration(ctx)
	}
	return stored, err
}

// GetEffectiveWorkspaceExecutionPolicyOverride caches the delegate's complete
// precedence-resolved row, including nil, rather than querying both layers.
func (s *cachedStore) GetEffectiveWorkspaceExecutionPolicyOverride(ctx context.Context, serviceID, serviceVersionID uuid.UUID) (*WorkspaceExecutionPolicyOverride, error) {
	delegate, err := s.workspaceExecutionPolicyStore()
	if err != nil {
		return nil, err
	}
	value, err := loadRuntimeValue(ctx, s.runtime, runtimePolicyKey(serviceID, serviceVersionID), "execution_policy", cloneRuntimePolicyValue, func(loadCtx context.Context) (runtimePolicyValue, error) {
		override, loadErr := delegate.GetEffectiveWorkspaceExecutionPolicyOverride(loadCtx, serviceID, serviceVersionID)
		return encodeRuntimePolicyValue(override, loadErr)
	})
	if err != nil {
		return nil, err
	}
	return decodeRuntimePolicyValue(value)
}

func (s *cachedStore) GetEffectiveWorkspaceExecutionPolicyOverrides(ctx context.Context, refs []WorkspaceExecutionPolicyRef) (map[WorkspaceExecutionPolicyRef]*WorkspaceExecutionPolicyOverride, error) {
	delegate, ok := s.Store.(WorkspaceExecutionPolicyBatchStore)
	if !ok {
		return nil, errors.New("workspace execution policy batch store is unavailable")
	}
	return delegate.GetEffectiveWorkspaceExecutionPolicyOverrides(ctx, refs)
}

func (s *cachedStore) GetWorkspaceExecutionPolicyOverrides(ctx context.Context, refs []WorkspaceExecutionPolicyRef) (map[WorkspaceExecutionPolicyRef]*WorkspaceExecutionPolicyOverride, error) {
	delegate, ok := s.Store.(WorkspaceExecutionPolicyExactBatchStore)
	if !ok {
		return nil, errors.New("store does not support exact workspace execution policy batches")
	}
	return delegate.GetWorkspaceExecutionPolicyOverrides(ctx, refs)
}

// ResetWorkspaceExecutionPolicyOverride invalidates after deletion so the
// immutable snapshot becomes the effective value on the next runtime read.
func (s *cachedStore) ResetWorkspaceExecutionPolicyOverride(ctx context.Context, serviceID uuid.UUID, serviceVersionID *uuid.UUID) error {
	delegate, err := s.workspaceExecutionPolicyStore()
	if err != nil {
		return err
	}
	err = delegate.ResetWorkspaceExecutionPolicyOverride(ctx, serviceID, serviceVersionID)
	if err == nil {
		s.invalidateRuntimeConfiguration(ctx)
	}
	return err
}

func (s *cachedStore) serviceContractSnapshotStore() (ServiceContractSnapshotStore, error) {
	delegate, ok := s.Store.(ServiceContractSnapshotStore)
	if !ok {
		return nil, errors.New("service contract snapshot store is unavailable")
	}
	return delegate, nil
}

// ListWorkspaceConnectProfiles forwards the fixed-query profile read instead of deriving it from cached bindings.
func (s *cachedStore) ListWorkspaceConnectProfiles(ctx context.Context) ([]WorkspaceConnectionProfile, error) {
	delegate, err := s.workspaceConnectSyncStore()
	if err != nil {
		return nil, err
	}
	return delegate.ListWorkspaceConnectProfiles(ctx)
}

// webhookSubscriptionDelegate resolves the optional lifecycle subscription store from the wrapped backend
// without ever caching mutable lease, secret ciphertext, or hydration cursor rows in memory.
func (s *cachedStore) webhookSubscriptionDelegate() (WebhookSubscriptionStore, error) {
	delegate, ok := s.Store.(WebhookSubscriptionStore)
	// Fail closed when a minimal test store does not implement managed webhook subscriptions.
	if !ok {
		return nil, errors.New("webhook subscription store is unavailable")
	}
	return delegate, nil
}

// UpsertPendingWebhookSubscription forwards idempotent primary subscription creation directly to Postgres.
func (s *cachedStore) UpsertPendingWebhookSubscription(ctx context.Context, sub WebhookSubscription) (*WebhookSubscription, error) {
	delegate, err := s.webhookSubscriptionDelegate()
	if err != nil {
		return nil, err
	}
	return delegate.UpsertPendingWebhookSubscription(ctx, sub)
}

// BackfillConnectionWebhookSubscriptions forwards connection backfill directly to Postgres.
func (s *cachedStore) BackfillConnectionWebhookSubscriptions(ctx context.Context, webhookID, serviceID, serviceVersionID, bucketID uuid.UUID) (int64, error) {
	delegate, err := s.webhookSubscriptionDelegate()
	if err != nil {
		return 0, err
	}
	return delegate.BackfillConnectionWebhookSubscriptions(ctx, webhookID, serviceID, serviceVersionID, bucketID)
}

// ListManagedConnectionWebhooks forwards managed connection-scoped bucket webhook lookup directly to Postgres.
func (s *cachedStore) ListManagedConnectionWebhooks(ctx context.Context, bucketID, serviceID uuid.UUID) ([]BucketWebhook, error) {
	delegate, err := s.webhookSubscriptionDelegate()
	if err != nil {
		return nil, err
	}
	return delegate.ListManagedConnectionWebhooks(ctx, bucketID, serviceID)
}

// DrainWebhookSubscriptionsByWebhookID forwards webhook teardown draining directly to Postgres.
func (s *cachedStore) DrainWebhookSubscriptionsByWebhookID(ctx context.Context, webhookID uuid.UUID, now time.Time) (int64, error) {
	delegate, err := s.webhookSubscriptionDelegate()
	if err != nil {
		return 0, err
	}
	return delegate.DrainWebhookSubscriptionsByWebhookID(ctx, webhookID, now)
}

// DrainWebhookSubscriptionsByConnectionID forwards connection disconnect draining directly to Postgres.
func (s *cachedStore) DrainWebhookSubscriptionsByConnectionID(ctx context.Context, connectionID uuid.UUID, now time.Time) (int64, error) {
	delegate, err := s.webhookSubscriptionDelegate()
	if err != nil {
		return 0, err
	}
	return delegate.DrainWebhookSubscriptionsByConnectionID(ctx, connectionID, now)
}

// MarkConnectionWebhookSubscriptionsReconnectRequired forwards OAuth failure pausing directly to Postgres.
func (s *cachedStore) MarkConnectionWebhookSubscriptionsReconnectRequired(ctx context.Context, connectionID uuid.UUID, errorCode string, now time.Time) (int64, error) {
	delegate, err := s.webhookSubscriptionDelegate()
	if err != nil {
		return 0, err
	}
	return delegate.MarkConnectionWebhookSubscriptionsReconnectRequired(ctx, connectionID, errorCode, now)
}

// ReopenConnectionWebhookSubscriptions forwards OAuth reconnection recovery directly to Postgres.
func (s *cachedStore) ReopenConnectionWebhookSubscriptions(ctx context.Context, connectionID uuid.UUID, now time.Time) (int64, error) {
	delegate, err := s.webhookSubscriptionDelegate()
	if err != nil {
		return 0, err
	}
	return delegate.ReopenConnectionWebhookSubscriptions(ctx, connectionID, now)
}

// GetWebhookSubscriptionByChannel forwards per-channel ingress verification lookup directly to Postgres.
func (s *cachedStore) GetWebhookSubscriptionByChannel(ctx context.Context, webhookID uuid.UUID, channelID string, now time.Time) (*WebhookSubscription, error) {
	delegate, err := s.webhookSubscriptionDelegate()
	if err != nil {
		return nil, err
	}
	return delegate.GetWebhookSubscriptionByChannel(ctx, webhookID, channelID, now)
}

// GetPrimaryWebhookSubscription forwards primary subscription lookup directly to Postgres.
func (s *cachedStore) GetPrimaryWebhookSubscription(ctx context.Context, webhookID uuid.UUID, authConnectionID *uuid.UUID) (*WebhookSubscription, error) {
	delegate, err := s.webhookSubscriptionDelegate()
	if err != nil {
		return nil, err
	}
	return delegate.GetPrimaryWebhookSubscription(ctx, webhookID, authConnectionID)
}

// ClaimDueWebhookSubscriptions forwards SKIP LOCKED lifecycle batch leasing directly to Postgres.
func (s *cachedStore) ClaimDueWebhookSubscriptions(ctx context.Context, leaseOwner string, now, leaseExpiresAt time.Time, limit int) ([]WebhookSubscriptionClaim, error) {
	delegate, err := s.webhookSubscriptionDelegate()
	if err != nil {
		return nil, err
	}
	return delegate.ClaimDueWebhookSubscriptions(ctx, leaseOwner, now, leaseExpiresAt, limit)
}

// CompleteWebhookSubscriptionRegistration forwards registration completion CAS directly to Postgres.
func (s *cachedStore) CompleteWebhookSubscriptionRegistration(ctx context.Context, id uuid.UUID, leaseOwner, remoteID, resourceID string, secretCiphertext []byte, state json.RawMessage, expiresAt *time.Time, nextActionAt, now time.Time) (bool, error) {
	delegate, err := s.webhookSubscriptionDelegate()
	if err != nil {
		return false, err
	}
	return delegate.CompleteWebhookSubscriptionRegistration(ctx, id, leaseOwner, remoteID, resourceID, secretCiphertext, state, expiresAt, nextActionAt, now)
}

// CompleteWebhookSubscriptionRenewal forwards patch renewal completion CAS directly to Postgres.
func (s *cachedStore) CompleteWebhookSubscriptionRenewal(ctx context.Context, id uuid.UUID, leaseOwner string, expiresAt *time.Time, nextActionAt, now time.Time) (bool, error) {
	delegate, err := s.webhookSubscriptionDelegate()
	if err != nil {
		return false, err
	}
	return delegate.CompleteWebhookSubscriptionRenewal(ctx, id, leaseOwner, expiresAt, nextActionAt, now)
}

// RotateWebhookSubscription forwards atomic recreate channel rotation directly to Postgres.
func (s *cachedStore) RotateWebhookSubscription(ctx context.Context, oldID uuid.UUID, leaseOwner string, replacement WebhookSubscription, drainUntil, now time.Time) (*WebhookSubscription, bool, error) {
	delegate, err := s.webhookSubscriptionDelegate()
	if err != nil {
		return nil, false, err
	}
	return delegate.RotateWebhookSubscription(ctx, oldID, leaseOwner, replacement, drainUntil, now)
}

// MarkWebhookSubscriptionStopped forwards teardown completion CAS directly to Postgres.
func (s *cachedStore) MarkWebhookSubscriptionStopped(ctx context.Context, id uuid.UUID, leaseOwner string, now time.Time) (bool, error) {
	delegate, err := s.webhookSubscriptionDelegate()
	if err != nil {
		return false, err
	}
	return delegate.MarkWebhookSubscriptionStopped(ctx, id, leaseOwner, now)
}

// RecordWebhookSubscriptionFailure forwards classified failure backoff CAS directly to Postgres.
func (s *cachedStore) RecordWebhookSubscriptionFailure(ctx context.Context, id uuid.UUID, leaseOwner string, nextStatus WebhookSubscriptionStatus, errorCode string, nextActionAt, now time.Time) (bool, error) {
	delegate, err := s.webhookSubscriptionDelegate()
	if err != nil {
		return false, err
	}
	return delegate.RecordWebhookSubscriptionFailure(ctx, id, leaseOwner, nextStatus, errorCode, nextActionAt, now)
}

// FlagWebhookSubscriptionHydratePending forwards post-ping hydration enqueue directly to Postgres.
func (s *cachedStore) FlagWebhookSubscriptionHydratePending(ctx context.Context, webhookID uuid.UUID, channelID string, now time.Time) (bool, error) {
	delegate, err := s.webhookSubscriptionDelegate()
	if err != nil {
		return false, err
	}
	return delegate.FlagWebhookSubscriptionHydratePending(ctx, webhookID, channelID, now)
}

// ClaimPendingWebhookHydrations forwards SKIP LOCKED hydration leasing directly to Postgres.
func (s *cachedStore) ClaimPendingWebhookHydrations(ctx context.Context, leaseOwner string, now, leaseExpiresAt time.Time, limit int) ([]WebhookHydrationClaim, error) {
	delegate, err := s.webhookSubscriptionDelegate()
	if err != nil {
		return nil, err
	}
	return delegate.ClaimPendingWebhookHydrations(ctx, leaseOwner, now, leaseExpiresAt, limit)
}

// CompleteWebhookHydrationCursor forwards cursor commit CAS directly to Postgres.
func (s *cachedStore) CompleteWebhookHydrationCursor(ctx context.Context, id uuid.UUID, leaseOwner string, state json.RawMessage, morePages bool, now time.Time) (bool, error) {
	delegate, err := s.webhookSubscriptionDelegate()
	if err != nil {
		return false, err
	}
	return delegate.CompleteWebhookHydrationCursor(ctx, id, leaseOwner, state, morePages, now)
}

// ListWebhookSubscriptionSummaries forwards batched read-surface summaries directly to Postgres.
func (s *cachedStore) ListWebhookSubscriptionSummaries(ctx context.Context, webhookIDs []uuid.UUID) (map[uuid.UUID]WebhookSubscriptionSummary, error) {
	delegate, err := s.webhookSubscriptionDelegate()
	if err != nil {
		return nil, err
	}
	return delegate.ListWebhookSubscriptionSummaries(ctx, webhookIDs)
}

// ExecutionTokens forwards execution-token persistence directly to the backing store
// without caching because token authorization owns its own digest-keyed invalidation cache.
func (s *cachedStore) ExecutionTokens() ExecutionTokenRepository {
	repository, ok := s.Store.(ExecutionTokenStore)
	// Fail closed when a minimal test store does not implement execution tokens.
	if !ok {
		return nil
	}
	return repository.ExecutionTokens()
}

// BucketWebhooks forwards bucket-owned webhook persistence directly to the backing store
// without caching so per-row owning_config_key guards and ingress lookups stay authoritative.
func (s *cachedStore) BucketWebhooks() BucketWebhookRepository {
	repository, ok := s.Store.(BucketWebhookStore)
	// Fail closed when a minimal test store does not implement bucket-owned webhooks.
	if !ok {
		return nil
	}
	return repository.BucketWebhooks()
}

// Triggers forwards decoupled trigger persistence directly to the backing store
// without caching so execution-token authorization and active trigger routing stay authoritative.
func (s *cachedStore) Triggers() TriggerRepository {
	repository, ok := s.Store.(TriggerStore)
	// Fail closed when a minimal test store does not implement decoupled triggers.
	if !ok {
		return nil
	}
	return repository.Triggers()
}

// ExecutionRequests forwards durable execution-request and trigger-delivery persistence directly
// to PostgreSQL without caching so cross-replica idempotency fences remain strictly authoritative.
func (s *cachedStore) ExecutionRequests() ExecutionRequestRepository {
	repository, ok := s.Store.(ExecutionRequestStore)
	// Fail closed when a minimal test store does not implement durable execution requests.
	if !ok {
		return nil
	}
	return repository.ExecutionRequests()
}

// workspaceServiceOwnerDelegate unwraps workspace service ownership persistence from the backing store without caching.
func (s *cachedStore) workspaceServiceOwnerDelegate() (WorkspaceServiceOwnerStore, error) {
	delegate, ok := s.Store.(WorkspaceServiceOwnerStore)
	// Fail closed when a minimal test store does not implement service ownership locks.
	if !ok {
		return nil, errors.New("workspace service owner store is unavailable")
	}
	return delegate, nil
}

// ResolveWorkspaceServiceByRef forwards service reference resolution directly to PostgreSQL.
func (s *cachedStore) ResolveWorkspaceServiceByRef(ctx context.Context, ref string) (*WorkspaceService, error) {
	delegate, err := s.workspaceServiceOwnerDelegate()
	// Fail closed if the underlying store does not support service ownership resolution.
	if err != nil {
		return nil, err
	}
	return delegate.ResolveWorkspaceServiceByRef(ctx, ref)
}

// GetWorkspaceServiceOwner forwards single-service ownership reads directly to PostgreSQL without caching.
func (s *cachedStore) GetWorkspaceServiceOwner(ctx context.Context, serviceID uuid.UUID) (*WorkspaceServiceOwner, error) {
	delegate, err := s.workspaceServiceOwnerDelegate()
	// Fail closed if service ownership storage is unavailable.
	if err != nil {
		return nil, err
	}
	return delegate.GetWorkspaceServiceOwner(ctx, serviceID)
}

// SetWorkspaceServiceOwner forwards atomic team ownership updates directly to PostgreSQL without caching.
func (s *cachedStore) SetWorkspaceServiceOwner(ctx context.Context, serviceID uuid.UUID, teamRef *string) (*WorkspaceServiceOwner, error) {
	delegate, err := s.workspaceServiceOwnerDelegate()
	// Fail closed if service ownership storage is unavailable.
	if err != nil {
		return nil, err
	}
	return delegate.SetWorkspaceServiceOwner(ctx, serviceID, teamRef)
}

// GetWorkspaceServiceOwners forwards batched service ownership lookups directly to PostgreSQL without caching.
func (s *cachedStore) GetWorkspaceServiceOwners(ctx context.Context, serviceIDs []uuid.UUID) (map[uuid.UUID]WorkspaceServiceOwner, error) {
	delegate, err := s.workspaceServiceOwnerDelegate()
	// Fail closed if service ownership storage is unavailable.
	if err != nil {
		return nil, err
	}
	return delegate.GetWorkspaceServiceOwners(ctx, serviceIDs)
}

// ListActiveTeamIDsForSubject forwards active team membership reads directly to PostgreSQL without caching.
func (s *cachedStore) ListActiveTeamIDsForSubject(ctx context.Context, subjectID uuid.UUID) ([]uuid.UUID, error) {
	delegate, err := s.workspaceServiceOwnerDelegate()
	// Fail closed if team membership lookup storage is unavailable.
	if err != nil {
		return nil, err
	}
	return delegate.ListActiveTeamIDsForSubject(ctx, subjectID)
}

// appFamilyOwnerDelegate unwraps Capability App family ownership lookups from the backing store without caching.
func (s *cachedStore) appFamilyOwnerDelegate() (AppFamilyOwnerStore, error) {
	delegate, ok := s.Store.(AppFamilyOwnerStore)
	// Fail closed when a minimal test store does not implement Capability App family ownership queries.
	if !ok {
		return nil, errors.New("capability app family owner store is unavailable")
	}
	return delegate, nil
}

// ResolveAppFamilyByRef forwards active Capability App family resolution directly to PostgreSQL without caching.
func (s *cachedStore) ResolveAppFamilyByRef(ctx context.Context, ref string) (*AppFamilyOwner, error) {
	delegate, err := s.appFamilyOwnerDelegate()
	// Fail closed if Capability App ownership storage is unavailable.
	if err != nil {
		return nil, err
	}
	return delegate.ResolveAppFamilyByRef(ctx, ref)
}

// GetAppFamilyOwners forwards batched Capability App family ownership lookups directly to PostgreSQL without caching.
func (s *cachedStore) GetAppFamilyOwners(ctx context.Context, appFamilyIDs []uuid.UUID) (map[uuid.UUID]AppFamilyOwner, error) {
	delegate, err := s.appFamilyOwnerDelegate()
	// Fail closed if Capability App ownership storage is unavailable.
	if err != nil {
		return nil, err
	}
	return delegate.GetAppFamilyOwners(ctx, appFamilyIDs)
}

var _ SigningKeyStore = (*cachedStore)(nil)
var _ OIDCProviderStore = (*cachedStore)(nil)
var _ ExecutionGrantStore = (*cachedStore)(nil)

// signingKeyDelegate unwraps Engine signing-key persistence from the backing store without caching.
func (s *cachedStore) signingKeyDelegate() (SigningKeyStore, error) {
	delegate, ok := s.Store.(SigningKeyStore)
	// Fail closed when a minimal test store does not implement SigningKeyStore.
	if !ok {
		return nil, errors.New("signing key store is unavailable")
	}
	return delegate, nil
}

// EnsureActiveSigningKey forwards multi-replica signing-key bootstrap directly to PostgreSQL.
func (s *cachedStore) EnsureActiveSigningKey(ctx context.Context) (*SigningKey, error) {
	delegate, err := s.signingKeyDelegate()
	// Fail closed when signing-key storage is unavailable.
	if err != nil {
		return nil, err
	}
	return delegate.EnsureActiveSigningKey(ctx)
}

// ListSigningKeys forwards signing-key metadata listing directly to PostgreSQL without caching.
func (s *cachedStore) ListSigningKeys(ctx context.Context) ([]SigningKey, error) {
	delegate, err := s.signingKeyDelegate()
	// Fail closed when signing-key storage is unavailable.
	if err != nil {
		return nil, err
	}
	return delegate.ListSigningKeys(ctx)
}

// LoadVerificationSigningKeys forwards live signing-key ring loading directly to PostgreSQL without caching.
func (s *cachedStore) LoadVerificationSigningKeys(ctx context.Context) (*LoadedSigningKeyRing, error) {
	delegate, err := s.signingKeyDelegate()
	// Fail closed when signing-key storage is unavailable.
	if err != nil {
		return nil, err
	}
	return delegate.LoadVerificationSigningKeys(ctx)
}

// RotateSigningKey forwards atomic signing-key rotation directly to PostgreSQL.
func (s *cachedStore) RotateSigningKey(ctx context.Context, retireDuration time.Duration) (*SigningKey, error) {
	delegate, err := s.signingKeyDelegate()
	// Fail closed when signing-key storage is unavailable.
	if err != nil {
		return nil, err
	}
	return delegate.RotateSigningKey(ctx, retireDuration)
}

// RevokeSigningKey forwards emergency signing-key revocation directly to PostgreSQL.
func (s *cachedStore) RevokeSigningKey(ctx context.Context, kid string) (*SigningKey, error) {
	delegate, err := s.signingKeyDelegate()
	// Fail closed when signing-key storage is unavailable.
	if err != nil {
		return nil, err
	}
	return delegate.RevokeSigningKey(ctx, kid)
}

// oidcProviderDelegate unwraps OIDC provider persistence from the backing store without caching.
func (s *cachedStore) oidcProviderDelegate() (OIDCProviderStore, error) {
	delegate, ok := s.Store.(OIDCProviderStore)
	// Fail closed when a minimal test store does not implement OIDCProviderStore.
	if !ok {
		return nil, errors.New("OIDC provider store is unavailable")
	}
	return delegate, nil
}

// CreateOIDCProvider forwards OIDC provider creation directly to PostgreSQL.
func (s *cachedStore) CreateOIDCProvider(ctx context.Context, provider OIDCProvider) (*OIDCProvider, error) {
	delegate, err := s.oidcProviderDelegate()
	// Fail closed when OIDC provider storage is unavailable.
	if err != nil {
		return nil, err
	}
	return delegate.CreateOIDCProvider(ctx, provider)
}

// GetOIDCProvider forwards OIDC provider lookups directly to PostgreSQL without caching.
func (s *cachedStore) GetOIDCProvider(ctx context.Context, ref string) (*OIDCProvider, error) {
	delegate, err := s.oidcProviderDelegate()
	// Fail closed when OIDC provider storage is unavailable.
	if err != nil {
		return nil, err
	}
	return delegate.GetOIDCProvider(ctx, ref)
}

// ListOIDCProviders forwards OIDC provider listing directly to PostgreSQL without caching.
func (s *cachedStore) ListOIDCProviders(ctx context.Context) ([]OIDCProvider, error) {
	delegate, err := s.oidcProviderDelegate()
	// Fail closed when OIDC provider storage is unavailable.
	if err != nil {
		return nil, err
	}
	return delegate.ListOIDCProviders(ctx)
}

// UpdateOIDCProvider forwards OIDC provider updates directly to PostgreSQL.
func (s *cachedStore) UpdateOIDCProvider(ctx context.Context, provider OIDCProvider) (*OIDCProvider, error) {
	delegate, err := s.oidcProviderDelegate()
	// Fail closed when OIDC provider storage is unavailable.
	if err != nil {
		return nil, err
	}
	return delegate.UpdateOIDCProvider(ctx, provider)
}

// DeleteOIDCProvider forwards OIDC provider deletion directly to PostgreSQL.
func (s *cachedStore) DeleteOIDCProvider(ctx context.Context, providerID uuid.UUID) error {
	delegate, err := s.oidcProviderDelegate()
	// Fail closed when OIDC provider storage is unavailable.
	if err != nil {
		return err
	}
	return delegate.DeleteOIDCProvider(ctx, providerID)
}

// executionGrantDelegate unwraps Execution Grant persistence from the backing store without caching.
func (s *cachedStore) executionGrantDelegate() (ExecutionGrantStore, error) {
	delegate, ok := s.Store.(ExecutionGrantStore)
	// Fail closed when a minimal test store does not implement ExecutionGrantStore.
	if !ok {
		return nil, errors.New("execution grant store is unavailable")
	}
	return delegate, nil
}

// CreateExecutionGrant forwards atomic Execution Grant creation directly to PostgreSQL.
func (s *cachedStore) CreateExecutionGrant(ctx context.Context, params CreateExecutionGrantParams) (*ExecutionGrant, error) {
	delegate, err := s.executionGrantDelegate()
	// Fail closed when Execution Grant storage is unavailable.
	if err != nil {
		return nil, err
	}
	return delegate.CreateExecutionGrant(ctx, params)
}

// GetExecutionGrant forwards Execution Grant reads directly to PostgreSQL without caching.
func (s *cachedStore) GetExecutionGrant(ctx context.Context, ref string) (*ExecutionGrant, error) {
	delegate, err := s.executionGrantDelegate()
	// Fail closed when Execution Grant storage is unavailable.
	if err != nil {
		return nil, err
	}
	return delegate.GetExecutionGrant(ctx, ref)
}

// GetExecutionGrantByID forwards UUID Execution Grant reads directly to PostgreSQL without caching.
func (s *cachedStore) GetExecutionGrantByID(ctx context.Context, grantID uuid.UUID) (*ExecutionGrant, error) {
	delegate, err := s.executionGrantDelegate()
	// Fail closed when Execution Grant storage is unavailable.
	if err != nil {
		return nil, err
	}
	return delegate.GetExecutionGrantByID(ctx, grantID)
}

// ListExecutionGrants forwards scoped Execution Grant queries directly to PostgreSQL without caching.
func (s *cachedStore) ListExecutionGrants(ctx context.Context, filter ExecutionGrantListFilter) ([]ExecutionGrant, error) {
	delegate, err := s.executionGrantDelegate()
	// Fail closed when Execution Grant storage is unavailable.
	if err != nil {
		return nil, err
	}
	return delegate.ListExecutionGrants(ctx, filter)
}

// ApplyExecutionGrantNarrowing forwards immediate Grant tightening directly to PostgreSQL.
func (s *cachedStore) ApplyExecutionGrantNarrowing(ctx context.Context, params ApplyExecutionGrantNarrowingParams) (*ExecutionGrant, error) {
	delegate, err := s.executionGrantDelegate()
	// Fail closed when Execution Grant storage is unavailable.
	if err != nil {
		return nil, err
	}
	return delegate.ApplyExecutionGrantNarrowing(ctx, params)
}

// StageExecutionGrantChange forwards zero-downtime Grant widening staging directly to PostgreSQL.
func (s *cachedStore) StageExecutionGrantChange(ctx context.Context, params StageExecutionGrantChangeParams) (*GrantChangeRequest, error) {
	delegate, err := s.executionGrantDelegate()
	// Fail closed when Execution Grant storage is unavailable.
	if err != nil {
		return nil, err
	}
	return delegate.StageExecutionGrantChange(ctx, params)
}

// DeleteExecutionGrant forwards Execution Grant deletion directly to PostgreSQL.
func (s *cachedStore) DeleteExecutionGrant(ctx context.Context, grantID uuid.UUID) (int64, error) {
	delegate, err := s.executionGrantDelegate()
	// Fail closed when Execution Grant storage is unavailable.
	if err != nil {
		return 0, err
	}
	return delegate.DeleteExecutionGrant(ctx, grantID)
}

// RevokeExecutionGrant forwards terminal Execution Grant revocation directly to PostgreSQL.
func (s *cachedStore) RevokeExecutionGrant(ctx context.Context, grantID uuid.UUID, actorSubjectID *uuid.UUID) (*ExecutionGrant, error) {
	delegate, err := s.executionGrantDelegate()
	// Fail closed when Execution Grant storage is unavailable.
	if err != nil {
		return nil, err
	}
	return delegate.RevokeExecutionGrant(ctx, grantID, actorSubjectID)
}

// AddGrantOIDCBinding forwards Grant OIDC binding insertion directly to PostgreSQL.
func (s *cachedStore) AddGrantOIDCBinding(ctx context.Context, grantID uuid.UUID, binding CreateGrantOIDCBindingParams, newScopeDigest string, resetPendingApprovals bool) (*GrantOIDCBinding, *ExecutionGrant, error) {
	delegate, err := s.executionGrantDelegate()
	// Fail closed when Execution Grant storage is unavailable.
	if err != nil {
		return nil, nil, err
	}
	return delegate.AddGrantOIDCBinding(ctx, grantID, binding, newScopeDigest, resetPendingApprovals)
}

// DeleteGrantOIDCBinding forwards Grant OIDC binding deletion directly to PostgreSQL.
func (s *cachedStore) DeleteGrantOIDCBinding(ctx context.Context, grantID, bindingID uuid.UUID, newScopeDigest string) (int64, error) {
	delegate, err := s.executionGrantDelegate()
	// Fail closed when Execution Grant storage is unavailable.
	if err != nil {
		return 0, err
	}
	return delegate.DeleteGrantOIDCBinding(ctx, grantID, bindingID, newScopeDigest)
}

// ListGrantApprovals forwards Grant service approval inspection directly to PostgreSQL without caching.
func (s *cachedStore) ListGrantApprovals(ctx context.Context, grantID uuid.UUID) ([]GrantServiceApproval, *GrantChangeRequest, error) {
	delegate, err := s.executionGrantDelegate()
	// Fail closed when Execution Grant storage is unavailable.
	if err != nil {
		return nil, nil, err
	}
	return delegate.ListGrantApprovals(ctx, grantID)
}

// DecideGrantServiceApproval forwards transactional service approval decisions directly to PostgreSQL.
func (s *cachedStore) DecideGrantServiceApproval(ctx context.Context, params DecideGrantServiceApprovalParams) (*ExecutionGrant, *GrantChangeRequest, bool, error) {
	delegate, err := s.executionGrantDelegate()
	// Fail closed when Execution Grant storage is unavailable.
	if err != nil {
		return nil, nil, false, err
	}
	return delegate.DecideGrantServiceApproval(ctx, params)
}

// RevokeGrantServiceApproval forwards transactional team approval withdrawal directly to PostgreSQL.
func (s *cachedStore) RevokeGrantServiceApproval(
	ctx context.Context,
	params RevokeGrantApprovalParams,
) (*ExecutionGrant, error) {
	delegate, err := s.executionGrantDelegate()
	// Fail closed when Execution Grant storage is unavailable.
	if err != nil {
		return nil, err
	}
	return delegate.RevokeGrantServiceApproval(ctx, params)
}

// VerifyGrantDirectBinding forwards direct fixed-binding bucket verification directly to PostgreSQL without caching.
func (s *cachedStore) VerifyGrantDirectBinding(
	ctx context.Context,
	defaultBucketID *uuid.UUID,
	serviceBuckets map[string]uuid.UUID,
	binding ExecutionTokenBinding,
) (*ExecutionTokenBinding, error) {
	delegate, err := s.executionGrantDelegate()
	// Fail closed when Execution Grant storage is unavailable.
	if err != nil {
		return nil, err
	}
	return delegate.VerifyGrantDirectBinding(ctx, defaultBucketID, serviceBuckets, binding)
}

// ResolveActorFixedBindingsForTargets forwards verified actor OAuth connection lookup directly to PostgreSQL without caching.
func (s *cachedStore) ResolveActorFixedBindingsForTargets(
	ctx context.Context,
	defaultBucketID *uuid.UUID,
	serviceBuckets map[string]uuid.UUID,
	targetRefs []string,
	verifiedEndUserRef string,
) ([]ExecutionTokenBinding, error) {
	delegate, err := s.executionGrantDelegate()
	// Fail closed when Execution Grant storage is unavailable.
	if err != nil {
		return nil, err
	}
	return delegate.ResolveActorFixedBindingsForTargets(ctx, defaultBucketID, serviceBuckets, targetRefs, verifiedEndUserRef)
}

// RevokeMintedJTI forwards short-lived minted JTI denylist persistence directly to PostgreSQL.
func (s *cachedStore) RevokeMintedJTI(ctx context.Context, jti, grantID uuid.UUID, parentTokenID, actorSubjectID *uuid.UUID, expiresAt time.Time) error {
	delegate, err := s.executionGrantDelegate()
	// Fail closed when Execution Grant storage is unavailable.
	if err != nil {
		return err
	}
	return delegate.RevokeMintedJTI(ctx, jti, grantID, parentTokenID, actorSubjectID, expiresAt)
}

// IsMintedJTIRevoked forwards minted JTI denylist queries directly to PostgreSQL without caching.
func (s *cachedStore) IsMintedJTIRevoked(ctx context.Context, jti uuid.UUID) (bool, error) {
	delegate, err := s.executionGrantDelegate()
	// Fail closed when Execution Grant storage is unavailable.
	if err != nil {
		return false, err
	}
	return delegate.IsMintedJTIRevoked(ctx, jti)
}

// LoadActiveRevokedJTIs forwards active revoked JTI hydration directly to PostgreSQL without caching.
func (s *cachedStore) LoadActiveRevokedJTIs(ctx context.Context) ([]RevokedMintedToken, error) {
	delegate, err := s.executionGrantDelegate()
	// Fail closed when Execution Grant storage is unavailable.
	if err != nil {
		return nil, err
	}
	return delegate.LoadActiveRevokedJTIs(ctx)
}
