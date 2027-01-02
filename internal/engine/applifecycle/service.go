// Package applifecycle provides the Capability App lifecycle service.
// It enforces version immutability, capability-expansion detection,
// deprecation, and irreversible deactivation tombstones.
package applifecycle

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"

	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/canonical"
	"github.com/Usefused/engine/internal/shared/capability"
)

// LifecycleOutcome is the bounded telemetry vocabulary shared by lifecycle
// operations and their transport adapters.
type LifecycleOutcome string

const (
	OutcomeUnauthorized     LifecycleOutcome = "unauthorized"
	OutcomeInvalid          LifecycleOutcome = "invalid"
	OutcomeFailed           LifecycleOutcome = "failed"
	OutcomeSuccess          LifecycleOutcome = "success"
	OutcomeConflict         LifecycleOutcome = "conflict"
	OutcomeExisting         LifecycleOutcome = "existing"
	OutcomeCreated          LifecycleOutcome = "created"
	OutcomeVersionImmutable LifecycleOutcome = "version_immutable"
	OutcomeNoop             LifecycleOutcome = "noop"
	OutcomeDeprecated       LifecycleOutcome = "deprecated"
	OutcomeActive           LifecycleOutcome = "active"
	OutcomeDeactivated      LifecycleOutcome = "deactivated"
)

// Service orchestrates Capability App family and immutable version lifecycle transitions.
type Service struct {
	store Repository
}

// Repository is the lifecycle-owned persistence surface, kept narrower than
// store.Store so lifecycle transitions remain isolated from unrelated concerns.
type Repository interface {
	CreateOrGetAppFamily(context.Context, store.AppFamily) (*store.AppFamily, bool, error)
	PublishAppVersion(context.Context, store.App) (*store.App, bool, error)
	DeprecateApp(context.Context, uuid.UUID, string, *time.Time) error
	UndeprecateApp(context.Context, uuid.UUID) error
	GetApp(context.Context, uuid.UUID) (*store.App, error)
	DeactivateAppVersion(context.Context, uuid.UUID, uuid.UUID) error
}

// ConfigPlanRepository is the atomic desired-state apply boundary. The SQL
// implementation owns the transaction; the lifecycle service owns the
// user-triggered operation and its safe telemetry.
type ConfigPlanRepository interface {
	ApplyAppConfigPlan(context.Context, store.ApplyAppConfigPlanParams) (*store.ApplyAppConfigPlanResult, error)
}

// New constructs a Capability App lifecycle service over the provided persistence repository.
func New(s Repository) *Service {
	return &Service{store: s}
}

// ApplyConfigPlan finalizes one Capability App version through the shared lifecycle
// while preserving the repository's single PostgreSQL transaction.
func (svc *Service) ApplyConfigPlan(ctx context.Context, repository ConfigPlanRepository, params store.ApplyAppConfigPlanParams) (*store.ApplyAppConfigPlanResult, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.applifecycle.apply_config_plan")
	defer span.End()
	span.SetAttributes(
		attribute.String("app.id", params.Scope.AppID.String()),
		attribute.String("app.kind", params.Scope.Kind.String()),
		attribute.String("app.version", params.Scope.Version),
	)
	// Reject invalid or retired app kinds before opening any database transaction.
	if !params.Scope.Kind.Valid() {
		span.SetAttributes(attribute.String("outcome", string(OutcomeInvalid)))
		return nil, store.ErrAppKindInvalid
	}
	result, err := repository.ApplyAppConfigPlan(ctx, params)
	// Record bounded failure outcome without leaking source or manifest contents.
	if err != nil {
		span.SetAttributes(attribute.String("outcome", string(OutcomeFailed)))
		return nil, err
	}
	span.SetAttributes(
		attribute.String("outcome", string(OutcomeSuccess)),
		attribute.Bool("app.version_created", result.VersionCreated),
	)
	return result, nil
}

// CreateOrGetFamily ensures a Capability App family exists for the given identity.
// If the family already exists with compatible immutable bindings, it returns it idempotently.
func (svc *Service) CreateOrGetFamily(ctx context.Context, params CreateFamilyParams) (*store.AppFamily, bool, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.applifecycle.create_family")
	defer span.End()
	span.SetAttributes(attribute.String("app.kind", params.Kind.String()))
	// Reject invalid or retired app kinds before persisting family metadata.
	if !params.Kind.Valid() {
		span.SetAttributes(attribute.String("outcome", string(OutcomeInvalid)))
		return nil, false, store.ErrAppKindInvalid
	}

	family := store.AppFamily{
		AppFamilyID:    uuid.New(),
		AccountID:      params.AccountID,
		Kind:           params.Kind,
		CanonicalName:  params.CanonicalName,
		DisplayName:    params.DisplayName,
		TargetLanguage: params.TargetLanguage,
		OwnerSubjectID: params.OwnerSubjectID,
		OwnerTeamID:    params.OwnerTeamID,
	}
	result, created, err := svc.store.CreateOrGetAppFamily(ctx, family)
	// Fail closed if family creation or lookup returns a persistence error.
	if err != nil {
		span.SetAttributes(attribute.String("outcome", string(OutcomeFailed)))
		return nil, false, fmt.Errorf("create or get family: %w", err)
	}
	// Ownership and target language are immutable across versions of a family.
	if !result.HasSameBinding(family) {
		span.SetAttributes(attribute.String("outcome", string(OutcomeConflict)))
		return nil, false, store.ErrAppOwnerMismatch
	}
	outcome := OutcomeExisting
	// Distinguish newly allocated families from idempotent lookups in telemetry.
	if created {
		outcome = OutcomeCreated
	}
	span.SetAttributes(
		attribute.String("app.family_id", result.AppFamilyID.String()),
		attribute.String("outcome", string(outcome)),
		attribute.Bool("family.created", created),
	)
	return result, created, nil
}

// PublishVersion creates a new immutable Capability App version within a family.
// Same family+version+scope is an idempotent no-op; conflicting scope fails closed.
func (svc *Service) PublishVersion(ctx context.Context, params PublishVersionParams) (*PublishVersionResult, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.applifecycle.publish_version")
	defer span.End()
	span.SetAttributes(
		attribute.String("app.kind", params.Kind.String()),
		attribute.String("app.version", params.Version),
	)
	// Reject invalid or retired app kinds before hashing capabilities.
	if !params.Kind.Valid() {
		span.SetAttributes(attribute.String("outcome", string(OutcomeInvalid)))
		return nil, store.ErrAppKindInvalid
	}

	capabilityKeys, capHash, err := capability.KeysAndHash(params.Selections)
	// Reject malformed selection arrays before touching persistence.
	if err != nil {
		span.SetAttributes(attribute.String("outcome", string(OutcomeInvalid)))
		return nil, fmt.Errorf("publish version: decode capabilities: %w", err)
	}

	app := store.App{
		AppID:              params.AppID,
		AppFamilyID:        params.AppFamilyID,
		AccountID:          params.AccountID,
		Version:            params.Version,
		ConfigKey:          params.ConfigKey,
		SourceHash:         params.SourceHash,
		CapabilityHash:     capHash,
		CapabilityKeys:     capabilityKeys,
		ScopeSchemaVersion: params.ScopeSchemaVersion,
		Selections:         params.Selections,
		Status:             store.AppStatusActive,
		CreatedBy:          params.CreatedBy,
		ExpectedFamilyKind: params.Kind,
	}

	persisted, created, err := svc.store.PublishAppVersion(ctx, app)
	// Differentiate immutability conflicts from generic database failures in OTEL.
	if err != nil {
		if errors.Is(err, store.ErrAppVersionImmutable) {
			span.SetAttributes(attribute.String("outcome", string(OutcomeVersionImmutable)))
		} else {
			span.SetAttributes(attribute.String("outcome", string(OutcomeFailed)))
		}
		return nil, err
	}
	// Report idempotent exact-version retries without marking a new publication.
	if !created {
		span.SetAttributes(attribute.String("outcome", string(OutcomeNoop)), attribute.Bool("app.noop", true))
		return &PublishVersionResult{App: *persisted, NoOp: true}, nil
	}

	span.SetAttributes(
		attribute.String("outcome", string(OutcomeCreated)),
		attribute.Bool("app.created", true),
		attribute.String("app.id", app.AppID.String()),
	)
	return &PublishVersionResult{
		App:     *persisted,
		Created: true,
	}, nil
}

// Deprecate marks an immutable Capability App version as deprecated while keeping it executable.
func (svc *Service) Deprecate(ctx context.Context, appID uuid.UUID, message string, plannedDeactivationAt *time.Time) error {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.applifecycle.deprecate")
	defer span.End()
	span.SetAttributes(attribute.String("app.id", appID.String()))

	// Propagate store failures without recording a deprecated outcome.
	if err := svc.store.DeprecateApp(ctx, appID, message, plannedDeactivationAt); err != nil {
		span.SetAttributes(attribute.String("outcome", string(OutcomeFailed)))
		return fmt.Errorf("deprecate: %w", err)
	}
	span.SetAttributes(attribute.String("outcome", string(OutcomeDeprecated)))
	return nil
}

// Undeprecate restores a deprecated Capability App version to active status.
func (svc *Service) Undeprecate(ctx context.Context, appID uuid.UUID) error {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.applifecycle.undeprecate")
	defer span.End()
	span.SetAttributes(attribute.String("app.id", appID.String()))

	// Propagate store failures without recording an active outcome.
	if err := svc.store.UndeprecateApp(ctx, appID); err != nil {
		span.SetAttributes(attribute.String("outcome", string(OutcomeFailed)))
		return fmt.Errorf("undeprecate: %w", err)
	}
	span.SetAttributes(attribute.String("outcome", string(OutcomeActive)))
	return nil
}

// Deactivate permanently tombstones and deletes an immutable Capability App version.
func (svc *Service) Deactivate(ctx context.Context, appID uuid.UUID, actorID uuid.UUID) error {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.applifecycle.deactivate")
	defer span.End()
	span.SetAttributes(attribute.String("app.id", appID.String()))

	app, err := svc.store.GetApp(ctx, appID)
	// Confirm target identity before tombstoning so telemetry records exact family/version.
	if err != nil {
		span.SetAttributes(attribute.String("outcome", string(OutcomeFailed)))
		return fmt.Errorf("get app for deactivation: %w", err)
	}
	// Deactivate atomically writes the irreversible tombstone and removes executable rows.
	if err := svc.store.DeactivateAppVersion(ctx, appID, actorID); err != nil {
		span.SetAttributes(attribute.String("outcome", string(OutcomeFailed)))
		return fmt.Errorf("deactivate app: %w", err)
	}

	span.SetAttributes(
		attribute.String("app.family_id", app.AppFamilyID.String()),
		attribute.String("app.version", app.Version),
		attribute.String("outcome", string(OutcomeDeactivated)),
	)
	return nil
}

// CreateFamilyParams contains the data needed to create or look up a Capability App family.
type CreateFamilyParams struct {
	AccountID      uuid.UUID
	Kind           store.AppKind
	CanonicalName  string
	DisplayName    string
	TargetLanguage string
	OwnerSubjectID uuid.UUID
	OwnerTeamID    uuid.UUID
}

// PublishVersionParams contains the immutable Capability App version data.
type PublishVersionParams struct {
	AppFamilyID        uuid.UUID
	AccountID          uuid.UUID
	AppID              uuid.UUID
	Kind               store.AppKind
	Version            string
	ConfigKey          string
	SourceHash         string
	Selections         []byte
	ScopeSchemaVersion int
	CreatedBy          uuid.UUID
}

// PublishVersionResult summarizes what happened during publish.
type PublishVersionResult struct {
	App     store.App
	Created bool
	NoOp    bool
}

// Ensure our errors wrap the store errors for callers that check with errors.Is.
var (
	ErrAppVersionImmutable = store.ErrAppVersionImmutable
	ErrAppTombstoneExists  = store.ErrAppTombstoneExists
	ErrAppNotFound         = store.ErrAppNotFound
	ErrAppFamilyNotFound   = store.ErrAppFamilyNotFound
)

// Compile-time check that canonical package is correctly used.
var _ = canonical.AppName
