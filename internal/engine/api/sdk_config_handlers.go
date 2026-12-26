package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/applifecycle"
	"github.com/Usefused/engine/internal/engine/entitlement"
	"github.com/Usefused/engine/internal/engine/mcpskill"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"

	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/canonical"
	"github.com/Usefused/engine/internal/shared/credentialkeys"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/Usefused/engine/internal/shared/serverrouting"
)

type SDKConfigPlanRequest struct {
	ConfigKey     string          `json:"config_key"`
	SourceHash    string          `json:"source_hash"`
	OwnerTeamSlug string          `json:"owner_team,omitempty"`
	Config        json.RawMessage `json:"config"`
	// Owner IDs are resolved by the Engine. They are deliberately excluded
	// from the wire contract so people use stable team slugs, never UUIDs.
	OwnerSubjectID *uuid.UUID `json:"-"`
	OwnerTeamID    *uuid.UUID `json:"-"`
}

type SDKConfigApplyRequest struct {
	PlanID     string `json:"plan_id"`
	SourceHash string `json:"source_hash"`
	// SkipToken opts a first-ever apply for an app family out of automatic
	// execution-token issuance, for callers who will mint their own token via
	// POST /workspace/app-tokens (see fused-cli sdk|mcp token generate).
	// Ignored once a family already has a token, and unused by webhook apply
	// (webhook configs never create an app runtime or token).
	SkipToken bool `json:"skip_token,omitempty"`
}

type sdkConfigDocument struct {
	// Agents selects whole registered destinations without granting descriptive card skills.
	Agents  map[string]models.AgentReference  `json:"agents,omitempty"`
	Bridges map[string]models.BridgeReference `json:"bridges,omitempty"`
	// UnifiedApps declares explicit hosted capabilities included in this immutable consumer.
	UnifiedApps map[string]models.UnifiedAppReference `json:"unified_apps,omitempty"`
	APIVersion  string                                `json:"apiVersion"`
	Kind        string                                `json:"kind"`
	Name        string                                `json:"name"`
	Version     string                                `json:"version"`
	// Description is the authored MCP server summary returned in protocol identity metadata.
	Description                string `json:"description,omitempty"`
	FusedIntelligentClassifier bool   `json:"fused-intelligent-classifier,omitempty"`
	Language                   string `json:"language"`
	Bucket                     string `json:"bucket,omitempty"`
	// RuntimeBuckets opts an immutable API or Unified App into a finite credential-bucket scope.
	RuntimeBuckets []string `json:"runtime_buckets,omitempty"`
	// Generate is tri-state on purpose: absent means the historical default of
	// building a package. Only an explicit false suppresses codegen, leaving a
	// published app version that is reachable over REST execution and
	// describable via api openapi, with no downloadable artifact behind it.
	// Mirrors cli/internal/configfile's app config generate field.
	Generate *bool `json:"generate,omitempty"`
	// BundleDigest is the compiler output identity approved by this immutable plan.
	BundleDigest string `json:"bundle_digest,omitempty"`
	// Source is compiled by Engine during plan; authored code never runs in the CLI.
	Source string `json:"source,omitempty"`
	// SDKLanguages lists normalized v2 app SDK target languages declared by delivery.sdk.languages.
	SDKLanguages []string `json:"sdk_languages,omitempty"`
	// MCP exposes this same immutable SDK/REST app version through the hosted agent transport.
	MCP *sdkMCPDeliveryDocument `json:"mcp,omitempty"`
	// WebhookAttachment names one kind: webhook config this SDK/MCP wants
	// event delivery from -- mirrors cli/internal/configfile's
	// app config webhook_attachment field-for-field (same yaml/json key),
	// since this struct is the Engine-side decode target for that exact wire
	// document. Required (validated in validateSDKConfigDocument) whenever
	// any service below selects webhooks. The gRPC subscription resolves this
	// from the exact fused_apps row to scope FilterSubjects to this app's
	// registrations. See plans/plan-webhook-kind.md.
	WebhookAttachment string                         `json:"webhook_attachment,omitempty"`
	Services          map[string]sdkConfigServiceDoc `json:"services"`
}

// sdkMCPDeliveryDocument contains only metadata needed by the optional hosted MCP delivery.
type sdkMCPDeliveryDocument struct {
	Description                string `json:"description"`
	FusedIntelligentClassifier bool   `json:"fused-intelligent-classifier,omitempty"`
}

const maxAppVersionLength = 128

var appVersionPattern = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)

const appServerVariableLocation = "server_variable"

type sdkConfigServiceDoc struct {
	// MCP selects exact imported capabilities independently of physical endpoints.
	MCP        *models.ImportedMCPSelection `json:"mcp,omitempty"`
	Version    string                       `json:"version"`
	Operations []string                     `json:"operations"`
	Webhooks   []string                     `json:"webhooks,omitempty"`
	SelectAll  bool                         `json:"select_all,omitempty"`
	// WebhooksSelectAll is the webhook-only counterpart to SelectAll --
	// mirrors app service webhooks_select_all (same key) so a service can
	// select every webhook event independent of whether it also selects
	// every operation. Threaded into models.SDKSelection.WebhookSelectAll at
	// resolution time; see that field's doc comment for how the Registry
	// generator treats it.
	WebhooksSelectAll bool              `json:"webhooks_select_all,omitempty"`
	Auth              *sdkAppAuthDoc    `json:"auth,omitempty"`
	Connect           *sdkAppConnectDoc `json:"connect,omitempty"`
	// Bucket overrides the app-level default sdkConfigDocument.Bucket for
	// this service only, so one app can route different services'
	// credentials through different buckets. Empty means this service
	// resolves through the app-level default bucket (today's behavior).
	Bucket     string            `json:"bucket,omitempty"`
	Injections []InjectionConfig `json:"injections,omitempty"`
}

type sdkAppAuthDoc struct {
	Type string `json:"type"`
	Name string `json:"name,omitempty"`
	Ref  string `json:"ref,omitempty"`
}

type sdkAppConnectDoc struct {
	Scopes []string `json:"scopes,omitempty"`
}

type GenerateSDKRequest = models.SDKGenerationRequest

type sdkContractBinding = models.SDKContractBinding

// appResolvedBucketRef pins one resolved bucket's identity (ID and the
// authored name that produced it) so apply can re-verify it did not change
// between plan and apply, the same way appResolvedPayload.BucketID is
// re-verified against sdkConfigDocument.Bucket via validateAppBucketIdentity.
type appResolvedBucketRef struct {
	BucketID   uuid.UUID `json:"bucket_id"`
	BucketName string    `json:"bucket_name"`
}

// appResolvedBucketRefs converts the plan-time ServiceID-keyed override map
// into the wire/persistence shape stored on appResolvedPayload.
func appResolvedBucketRefs(serviceBuckets map[uuid.UUID]store.Bucket) map[uuid.UUID]appResolvedBucketRef {
	if len(serviceBuckets) == 0 {
		return nil
	}
	refs := make(map[uuid.UUID]appResolvedBucketRef, len(serviceBuckets))
	for serviceID, bucket := range serviceBuckets {
		refs[serviceID] = appResolvedBucketRef{BucketID: bucket.ID, BucketName: bucket.Name}
	}
	return refs
}

// appBucketSet is the full set of buckets one plan/apply touches: the family
// default plus every per-service override, keyed by resolved ServiceID.
// Threading one set through readiness/permissions/auth-ref/persistence keeps
// "one default + N overrides" from becoming N parallel single-bucket code
// paths.
type appBucketSet struct {
	Runtime   []store.Bucket
	Default   store.Bucket
	Overrides map[uuid.UUID]store.Bucket
}

// forService returns the bucket a given service resolves through: its own
// override if one exists, otherwise the family default.
func (b appBucketSet) forService(serviceID uuid.UUID) store.Bucket {
	if override, ok := b.Overrides[serviceID]; ok {
		return override
	}
	return b.Default
}

// distinct returns every unique bucket in the set (default plus overrides),
// deduplicated by ID, for callers that need the full RBAC/readiness surface
// rather than a per-service lookup.
func (b appBucketSet) distinct() []store.Bucket {
	seen := make(map[uuid.UUID]bool)
	var out []store.Bucket
	// A service-free consumer has no default bucket and must never request bucket.use on a nil ID.
	if b.Default.ID != uuid.Nil {
		seen[b.Default.ID] = true
		out = append(out, b.Default)
	}
	candidates := append([]store.Bucket{}, b.Runtime...)
	for _, bucket := range b.Overrides {
		candidates = append(candidates, bucket)
	}
	for _, bucket := range candidates {
		// Permission requirements cover each immutable bucket only once.
		if seen[bucket.ID] {
			continue
		}
		seen[bucket.ID] = true
		out = append(out, bucket)
	}
	return out
}

// appResolvedPayload is the shared, generation-free record of resolved
// selections used by both SDK and MCP config apply. SDK generation adds its
// Registry-specific fields separately, while MCP never carries a target.
type appResolvedPayload struct {
	// Agents pins the registered deployment and reviewed routing identity for this app version.
	Agents []models.AgentBinding `json:"agents,omitempty"`
	// Authorization identity never selects the new immutable generation identity.
	AuthorizationAppID uuid.UUID              `json:"authorization_app_id,omitempty"`
	Bridges            []models.BridgeBinding `json:"bridges,omitempty"`
	RuntimeBuckets     []appResolvedBucketRef `json:"runtime_buckets,omitempty"`
	// UnifiedApps pins attachment identity alongside the reviewed provider selections.
	UnifiedApps []models.UnifiedAppBinding `json:"unified_apps,omitempty"`
	AppID       uuid.UUID                  `json:"app_id,omitempty"`
	Noop        bool                       `json:"noop,omitempty"`
	BucketID    uuid.UUID                  `json:"bucket_id"`
	// ServiceBuckets holds the resolved bucket for each service that
	// declares its own override, keyed by the immutable resolved ServiceID
	// (not the authored config key, so apply-time re-verification and
	// persistence survive a service being re-keyed between plan and apply).
	// Services without an entry resolve through BucketID (the family default).
	ServiceBuckets             map[uuid.UUID]appResolvedBucketRef `json:"service_buckets,omitempty"`
	Name                       string                             `json:"name,omitempty"`
	Description                string                             `json:"description,omitempty"`
	FusedIntelligentClassifier bool                               `json:"fused-intelligent-classifier,omitempty"`
	Version                    string                             `json:"version,omitempty"`
	Selections                 []models.SDKSelection              `json:"selections"`
	IncludeMCP                 bool                               `json:"include_mcp,omitempty"`
	HostedMCP                  bool                               `json:"hosted_mcp,omitempty"`
	TargetType                 string                             `json:"target_type,omitempty"`
	TargetLanguage             string                             `json:"target_language,omitempty"`
	// SDKLanguages declares requested per-language v2 app SDK artifacts for kind: unified_app.
	SDKLanguages []string `json:"sdk_languages,omitempty"`
	// PublicContractDigest pins the canonical Manifest v2 public contract hash shared across all v2 artifacts.
	PublicContractDigest     string                 `json:"public_contract_digest,omitempty"`
	DefaultEngineURL         string                 `json:"default_engine_url,omitempty"`
	SkipSandbox              bool                   `json:"skip_sandbox,omitempty"`
	SkipPackaging            bool                   `json:"skip_packaging,omitempty"`
	ContractBindings         []sdkContractBinding   `json:"contract_bindings,omitempty"`
	CredentialSourceBindings []sdkContractBinding   `json:"credential_source_bindings,omitempty"`
	ExecutionBundle          *executionPlanArtifact `json:"execution_bundle,omitempty"`
	Project                  *ProjectSourceEnvelope `json:"project,omitempty"`
	// ApprovalRevision pins the authorization revision verified at plan time for Manifest v2 operation grants.
	ApprovalRevision int64 `json:"approval_revision,omitempty"`
	// MCPSkill pins the served Agent Skill's scope and optional AI prose to the reviewed MCP plan.
	MCPSkill *mcpskill.Snapshot `json:"mcp_skill,omitempty"`
}

type sdkPlanCall struct {
	// Only the dedicated deployment adapter supplies this existing-family authorization anchor.
	authorizationAppID uuid.UUID
	apiKey             string
	accountID          uuid.UUID
	actor              accesscontrol.Actor
	request            SDKConfigPlanRequest
	document           sdkConfigDocument
	defaultEngineURL   string
}

type sdkPlanResult struct {
	plan          *store.ConfigPlan
	summary       map[string]any
	notifications notificationInbox
	readiness     *appCredentialReadiness
}

type sdkPlanDefinition struct {
	services         []map[string]any
	resolvedServices []sdkResolvedService
	desiredState     json.RawMessage
	resolvedPayload  json.RawMessage
	noop             bool
	readiness        *appCredentialReadiness
	// buckets is the default plus every per-service override this plan
	// resolved, kept on the definition so the caller can compute required
	// permissions across the full bucket set without re-resolving it.
	buckets appBucketSet
}

type notificationInbox struct {
	Items    []workspaceNotificationInboxItem `json:"items"`
	Warnings []string                         `json:"warnings"`
}

type sdkResolvedService struct {
	ServiceID        uuid.UUID
	ServiceVersionID uuid.UUID
	Version          string
	ServiceName      string
	PublicTarget     string
}

type sdkApplyCall struct {
	kind         store.ConfigType
	apiKey       string
	accountID    uuid.UUID
	actor        accesscontrol.Actor
	planID       uuid.UUID
	planRevision int
	applyLeaseID uuid.UUID
	sourceHash   string
	// skipToken carries SDKConfigApplyRequest.SkipToken through to
	// applyAppConfigRuntime, the one function shared by SDK and MCP apply
	// that issues a family's first execution token.
	skipToken        bool
	masterKey        []byte
	scheduleWarnings *[]SchedulePromotionWarning
}

// applyConfigKind preserves SDK defaults for internal callers while honoring the explicit Execution route.
func applyConfigKind(call sdkApplyCall) store.ConfigType {
	// Existing SDK tests and background callers omit the kind because their route fixes it.
	if call.kind == "" {
		return store.ConfigTypeSDK
	}
	return call.kind
}

type sdkGenerationResult struct {
	models.SDKGenerationResult
	ExecutionToken                     string `json:"execution_token,omitempty"`
	HostedMCP                          bool   `json:"hosted_mcp,omitempty"`
	createdForPlan                     bool
	registryGenerationAttempted        bool
	registryGenerationOutcomeConfirmed bool
}

type sdkProxyError struct {
	status int
	body   []byte
}

func (e sdkProxyError) Error() string { return "sdk generation proxy failed" }

// SDKConfigPlanHandler handles POST /sdk-config/plan.
func SDKConfigPlanHandler(configStore store.ConfigRepository, s store.Store, registryClient sandbox.RegistryClient, defaultEngineURLs ...string) http.HandlerFunc {
	return appConfigPlanHandler(store.ConfigTypeSDK, configStore, s, registryClient, defaultEngineURLs...)
}

// UnifiedAppConfigPlanHandler plans a v2 multi-file Unified App project via the 3-pass compiler.
func UnifiedAppConfigPlanHandler(configStore store.ConfigRepository, s store.Store, registryClient sandbox.RegistryClient, defaultEngineURLs ...string) http.HandlerFunc {
	defaultEngineURL := ""
	// Forward optional Engine public URL so v2 generated SDK artifacts receive the configured default endpoint.
	if len(defaultEngineURLs) > 0 {
		defaultEngineURL = strings.TrimSpace(defaultEngineURLs[0])
	}
	return func(w http.ResponseWriter, r *http.Request) {
		handleUnifiedAppProjectPlan(w, r, configStore, s, registryClient, defaultEngineURL)
	}
}

// requireConfigActor resolves the authenticated actor for config plan/apply
// endpoints, writing a standardized 401 admission error when absent.
func requireConfigActor(w http.ResponseWriter, ctx context.Context, span trace.Span, stage string) (accesscontrol.Actor, bool) {
	actor, ok := accesscontrol.ActorFromContext(ctx)
	// Config plan and apply routes require an authenticated workspace actor.
	if !ok {
		span.SetAttributes(attribute.String("outcome", "unauthorized"))
		writeSDKConfigError(w, withWorkspaceConfigErrorMetadata(workspaceConfigHTTPError{status: http.StatusUnauthorized, message: "invalid API key or workspace not found"}, stage, "", "not_committed"), ctx)
		return accesscontrol.Actor{}, false
	}
	return actor, true
}

// writeAppConfigPlanResponse encodes the shared SDK/Unified App/MCP plan response payload.
func writeAppConfigPlanResponse(w http.ResponseWriter, result sdkPlanResult) {
	writeJSON(w, map[string]any{
		"plan_id":              result.plan.ID.String(),
		"owner_type":           planOwnerType(result.plan),
		"config_key":           result.plan.ConfigKey,
		"source_hash":          result.plan.SourceHash,
		"base_generation":      result.plan.BaseGeneration,
		"required_permissions": result.plan.RequiredPermissions,
		"summary":              result.summary,
		"notifications":        result.notifications,
		"credential_readiness": result.readiness,
	})
}

// decodeAuthorizedConfigApplyCall enforces actor authentication, strict apply
// body decoding, and middleware-authorized plan revision checks across SDK, MCP,
// and webhook config apply handlers.
func decodeAuthorizedConfigApplyCall(w http.ResponseWriter, r *http.Request, ctx context.Context, span trace.Span, kind store.ConfigType) (sdkApplyCall, bool) {
	actor, ok := requireConfigActor(w, ctx, span, "request_admission")
	// Reject unauthenticated apply requests before parsing body or revision state.
	if !ok {
		return sdkApplyCall{}, false
	}
	req, planID, err := decodeSDKConfigApplyRequest(r)
	// Reject malformed plan_id or source_hash payloads before checking authorization state.
	if err != nil {
		writeSDKConfigError(w, withWorkspaceConfigErrorMetadata(workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()}, "request_admission", "", "not_committed"), ctx)
		return sdkApplyCall{}, false
	}
	planRevision, ok := AuthorizedPlanRevisionFromContext(ctx)
	// Refuse apply when middleware did not bind an authoritative reviewed plan revision.
	if !ok {
		writeSDKConfigError(w, withWorkspaceConfigErrorMetadata(workspaceConfigHTTPError{status: http.StatusForbidden, message: "authorized plan revision unavailable"}, "apply_admission", planID.String(), "not_committed"), ctx)
		return sdkApplyCall{}, false
	}
	return sdkApplyCall{
		kind:         kind,
		apiKey:       r.Header.Get("X-API-Key"),
		accountID:    actor.AccountID,
		actor:        actor,
		planID:       planID,
		planRevision: planRevision,
		sourceHash:   req.SourceHash,
		skipToken:    req.SkipToken,
	}, true
}

// appConfigPlanHandler shares immutable planning without collapsing SDK and Unified App identities.
func appConfigPlanHandler(kind store.ConfigType, configStore store.ConfigRepository, s store.Store, registryClient sandbox.RegistryClient, defaultEngineURLs ...string) http.HandlerFunc {
	defaultEngineURL := ""
	// Optional default engine URL overrides local endpoint projection when provided.
	if len(defaultEngineURLs) > 0 {
		defaultEngineURL = strings.TrimSpace(defaultEngineURLs[0])
	}
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine."+string(kind)+"_config.plan")
		defer span.End()

		actor, ok := requireConfigActor(w, ctx, span, "plan_admission")
		// Abort before decoding config documents for unauthenticated callers.
		if !ok {
			return
		}
		req, doc, err := decodeSDKOrUnifiedAppConfigPlanRequest(r, kind)
		// Reject invalid request envelopes or config documents before planning.
		if err != nil {
			writeSDKConfigError(w, withWorkspaceConfigErrorMetadata(workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()}, "plan_admission", "", "not_committed"), ctx)
			return
		}
		setSDKConfigSpanAttributes(span, req.ConfigKey, doc)
		result, err := createSDKConfigPlan(ctx, configStore, s, registryClient, sdkPlanCall{
			apiKey:           r.Header.Get("X-API-Key"),
			accountID:        actor.AccountID,
			actor:            actor,
			request:          req,
			document:         doc,
			defaultEngineURL: defaultEngineURL,
		})
		if err != nil {
			// A failed plan creates no app or credential state; any independently acquired SDK archive remains safe for a retry.
			writeSDKConfigError(w, withWorkspaceConfigErrorMetadata(err, "plan_admission", "", "not_committed"), ctx)
			return
		}

		span.SetAttributes(attribute.String("plan_id", result.plan.ID.String()), attribute.String("outcome", "success"))
		writeAppConfigPlanResponse(w, result)
	}
}

// SDKConfigApplyHandler handles POST /sdk-config/apply.
func SDKConfigApplyHandler(configStore store.ConfigRepository, s store.Store, proxy Forwarder, clients ...sandbox.RegistryClient) http.HandlerFunc {
	return appConfigApplyHandler(store.ConfigTypeSDK, configStore, s, proxy, clients...)
}

// UnifiedAppConfigApplyHandler publishes a hosted execute and stages optional per-language v2 SDK artifacts via proxy.
func UnifiedAppConfigApplyHandler(configStore store.ConfigRepository, s store.Store, proxy Forwarder, registryClient sandbox.RegistryClient, masterKeys ...[]byte) http.HandlerFunc {
	var masterKey []byte
	// Accept the Engine master key optionally so older test callers keep compiling while production apply validates schedules.
	if len(masterKeys) > 0 {
		masterKey = masterKeys[0]
	}
	return appConfigApplyHandlerWithMasterKey(store.ConfigTypeUnifiedApp, configStore, s, proxy, masterKey, registryClient)
}

// appConfigApplyHandler retains the same plan lease and token lifecycle for both distinct App kinds.
func appConfigApplyHandler(kind store.ConfigType, configStore store.ConfigRepository, s store.Store, proxy Forwarder, clients ...sandbox.RegistryClient) http.HandlerFunc {
	return appConfigApplyHandlerWithMasterKey(kind, configStore, s, proxy, nil, clients...)
}

// appConfigApplyHandlerWithMasterKey executes plan-leased apply for SDK or Unified App configs,
// forwarding optional masterKey encryption material for post-promotion schedule input validation.
func appConfigApplyHandlerWithMasterKey(kind store.ConfigType, configStore store.ConfigRepository, s store.Store, proxy Forwarder, masterKey []byte, clients ...sandbox.RegistryClient) http.HandlerFunc {
	var registryClient sandbox.RegistryClient
	// Unpack the optional Registry client when wired by the route builder.
	if len(clients) > 0 {
		registryClient = clients[0]
	}
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine."+string(kind)+"_config.apply")
		defer span.End()

		call, ok := decodeAuthorizedConfigApplyCall(w, r, ctx, span, kind)
		// Reject unauthenticated, malformed, or unauthorized apply requests before execution.
		if !ok {
			return
		}
		var scheduleWarnings []SchedulePromotionWarning
		call.masterKey = masterKey
		call.scheduleWarnings = &scheduleWarnings
		planID := call.planID
		span.SetAttributes(
			attribute.String("plan_id", planID.String()),
			attribute.String("actor.type", string(call.actor.Kind)),
		)
		result, err := executeSDKConfigApply(ctx, configStore, s, proxy, registryClient, call)
		// Surface structured apply execution diagnostics whenever publication fails.
		if err != nil {
			writeSDKConfigError(w, withWorkspaceConfigErrorMetadata(err, "apply_execution", planID.String(), "unknown"), ctx)
			return
		}

		span.SetAttributes(attribute.String("outcome", "success"))
		status := "applied"
		// Preserve pending status when external SDK package generation continues asynchronously.
		if result.Status == models.SDKGenerationStatusPending {
			status = models.SDKGenerationStatusPending
		}
		resp := map[string]any{
			"status":            status,
			"generation_status": result.Status,
			"plan_id":           planID.String(),
			"app_family_id":     result.AppFamilyID.String(),
			"app_id":            result.AppID.String(),
			"job_id":            result.JobID,
		}
		// Return newly minted execution tokens once with no-store secret headers.
		if result.ExecutionToken != "" {
			resp["execution_token"] = result.ExecutionToken
			setOneTimeSecretResponseHeaders(w)
		}
		// The same family and exact version own both MCP URLs when hosted delivery was selected.
		if result.HostedMCP {
			// The builder reveals the projected stable route only after the package stream completes.
			stableID := result.AppID
			resp["hosted_mcp"] = true
			resp["mcp_transport_urls"] = mcpTransportURLsForApp(r, result.AppFamilyID, result.AppID, stableID)
		}
		// Include schedule_warnings when Unified App auto-promotion disabled incompatible schedules.
		if len(scheduleWarnings) > 0 {
			resp["schedule_warnings"] = scheduleWarnings
		}
		writeJSON(w, resp)
	}
}

// decodeSDKConfigPlanRequest validates the envelope and app identity
// before Registry lookups or plan persistence can occur.
func decodeSDKConfigPlanRequest(r *http.Request) (SDKConfigPlanRequest, sdkConfigDocument, error) {
	return decodeSDKOrUnifiedAppConfigPlanRequest(r, store.ConfigTypeSDK)
}

// decodeSDKOrUnifiedAppConfigPlanRequest validates each App kind before shared planning may create immutable state.
func decodeSDKOrUnifiedAppConfigPlanRequest(r *http.Request, kind store.ConfigType) (SDKConfigPlanRequest, sdkConfigDocument, error) {
	var req SDKConfigPlanRequest
	if err := decodeOneStrictJSON(r.Body, &req); err != nil {
		return req, sdkConfigDocument{}, errors.New("invalid request body")
	}
	if strings.TrimSpace(req.SourceHash) == "" {
		return req, sdkConfigDocument{}, errors.New("source_hash is required")
	}
	if strings.TrimSpace(req.ConfigKey) == "" {
		return req, sdkConfigDocument{}, errors.New("config_key is required")
	}
	if err := rejectRemovedSDKConfigFields(req.Config); err != nil {
		return req, sdkConfigDocument{}, err
	}
	var doc sdkConfigDocument
	if err := decodeAppConfigJSON(req.Config, &doc); err != nil {
		return req, doc, errors.New("invalid config json")
	}
	if err := validateAuthoredAppConfigDocument(doc, kind); err != nil {
		return req, doc, err
	}
	if err := validateSDKConfigKey(req.ConfigKey, doc); err != nil {
		return req, doc, err
	}
	return req, doc, nil
}

// decodeAppConfigJSON rejects misspelled and obsolete fields at the
// Engine boundary; otherwise a valid-looking plan could silently omit policy.
func decodeAppConfigJSON(raw []byte, target *sdkConfigDocument) error {
	return decodeOneStrictJSON(bytes.NewReader(raw), target)
}

func decodeOneStrictJSON(reader io.Reader, target any) error {
	decoder := json.NewDecoder(reader)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("config must contain exactly one JSON object")
	}
	return nil
}

func rejectRemovedSDKConfigFields(raw json.RawMessage) error {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return errors.New("invalid config json")
	}
	// The new app contract has no compatibility bridge: version identifies
	// the app directly and kind-specific routes replace target switching.
	for _, field := range []string{"sdkVersion", "target"} {
		if _, ok := doc[field]; ok {
			return fmt.Errorf("config uses the unsupported %s field", field)
		}
	}
	services, _ := doc["services"].(map[string]any)
	for serviceName, rawService := range services {
		service, _ := rawService.(map[string]any)
		if _, ok := service["endpoints"]; ok {
			return fmt.Errorf("service %s uses the unsupported endpoints field; use operations", serviceName)
		}
	}
	return nil
}

// validateSDKConfigDocument validates identity, delivery, and selected services before app attachment.
func validateSDKConfigDocument(doc sdkConfigDocument) error {
	// Dynamic routing requires explicit bounded scope and cannot leak into other app kinds.
	if err := validateRuntimeBuckets(doc); err != nil {
		return err
	}
	// Invalid package identity must fail before resolving services or app attachments.
	if err := validateSDKIdentity(doc); err != nil {
		return err
	}
	// Hosted MCP metadata and finite event scope are required before sharing this version with agents.
	if err := validateSDKMCPDelivery(doc); err != nil {
		return err
	}
	// Event selections require one explicit registration identity.
	if err := validateWebhookAttachmentRequired(doc); err != nil {
		return err
	}
	// Bindings may rely only on validated service and operation selections.
	if err := validateAttachedAppServices(doc); err != nil {
		return err
	}
	return nil
}

// validateAuthoredAppConfigDocument keeps package-backed SDKs distinct from hosted Unified Apps.
func validateAuthoredAppConfigDocument(doc sdkConfigDocument, kind store.ConfigType) error {
	// The route is part of immutable family identity, so a cross-kind document must fail at admission.
	if kind == store.ConfigTypeUnifiedApp {
		return validateUnifiedAppConfigDocument(doc)
	}
	return validateSDKConfigDocument(doc)
}

// validateUnifiedAppConfigDocument rejects removed v1 inline Unified App configs loudly.
func validateUnifiedAppConfigDocument(_ sdkConfigDocument) error {
	return errors.New(v1MigrationHintMessage)
}

// validateSDKMCPDelivery admits one hosted transport only when its immutable server metadata is complete.
func validateSDKMCPDelivery(doc sdkConfigDocument) error {
	// SDK-only declarations retain their existing package and REST behavior.
	if doc.MCP == nil {
		return nil
	}
	// Agents select a server before discovering operations, so the shared App must describe its MCP surface.
	if strings.TrimSpace(doc.MCP.Description) == "" || len(doc.MCP.Description) > models.MCPServerDescriptionMaxBytes {
		return fmt.Errorf("mcp description is required and must be at most %d bytes", models.MCPServerDescriptionMaxBytes)
	}
	for name, service := range doc.Services {
		// MCP event resources require a finite URI set even when SDK delivery also exists.
		if service.WebhooksSelectAll {
			return fmt.Errorf("mcp service %s must select explicit webhook events instead of webhooks_select_all", name)
		}
	}
	return nil
}

// validateSDKIdentity admits package identity while rejecting MCP-only metadata and discovery settings.
func validateSDKIdentity(doc sdkConfigDocument) error {
	// SDK versions have no search_docs surface and must not accept ineffective consent.
	if doc.FusedIntelligentClassifier {
		return errors.New("sdk config must not set fused-intelligent-classifier")
	}
	// Base identity errors must stop before output-only fields are interpreted.
	if err := validateSDKBaseIdentity(doc); err != nil {
		return err
	}
	return validateSDKOutputFields(doc)
}

// validateSDKBaseIdentity enforces the immutable coordinates shared by every generated package.
func validateSDKBaseIdentity(doc sdkConfigDocument) error {
	// A different API generation cannot be safely interpreted with this contract.
	if doc.APIVersion != "fused/v1" {
		return errors.New("config apiVersion must be fused/v1")
	}
	// Kind is part of immutable app identity, so an MCP document cannot enter SDK planning.
	if doc.Kind != store.AppKindSDK.String() {
		return errors.New("config kind must be sdk")
	}
	// Both coordinates are required before version immutability can be enforced.
	if strings.TrimSpace(doc.Name) == "" {
		return errors.New("sdk config requires name and version")
	}
	// Splitting the checks preserves the same diagnostic while keeping decision complexity explicit.
	if strings.TrimSpace(doc.Version) == "" {
		return errors.New("sdk config requires name and version")
	}
	// Registry app versions use SemVer so identity remains interoperable across CLI and Engine.
	if !validAppVersion(doc.Version) {
		return errors.New("sdk config requires a SemVer-compatible version")
	}
	return nil
}

// validateSDKOutputFields rejects hosted-runtime metadata and incomplete package routing.
func validateSDKOutputFields(doc sdkConfigDocument) error {
	// Registry generation supports only the maintained language emitters.
	if doc.Language != "typescript" && doc.Language != "python" && doc.Language != "go" {
		return fmt.Errorf("invalid sdk language %q", doc.Language)
	}
	// Compiler bundle provenance belongs to the distinct Unified App family, never an SDK version.
	if doc.BundleDigest != "" {
		return errors.New("bundle_digest requires kind: unified_app")
	}
	// Authored code belongs to Engine-hosted Unified Apps, not generated SDK packages.
	if strings.TrimSpace(doc.Source) != "" {
		return errors.New("source requires kind: unified_app")
	}
	// Authored server prose has no SDK output consumer and must not become inert immutable state.
	if strings.TrimSpace(doc.Description) != "" {
		return errors.New("sdk config must not set description")
	}
	// Only physical service selections need a default provider credential route.
	if store.AppKind(doc.Kind).RequiresBucket(len(doc.Services)) && strings.TrimSpace(doc.Bucket) == "" {
		return errors.New("sdk config requires exactly one bucket")
	}
	return nil
}

func validAppVersion(version string) bool {
	return len(version) <= maxAppVersionLength && appVersionPattern.MatchString(version)
}

// validateWebhookAttachmentRequired mirrors the CLI's own plan-time check
// CLI validation server-side: a service
// that selects webhooks with nothing named to attach them to has no
// registration identity for scoped delivery, so reject it before runtime.
func validateWebhookAttachmentRequired(doc sdkConfigDocument) error {
	if strings.TrimSpace(doc.WebhookAttachment) != "" {
		return nil
	}
	for name, service := range doc.Services {
		if len(service.Webhooks) > 0 || service.WebhooksSelectAll {
			return fmt.Errorf("service %s selects webhooks but the config has no webhook_attachment", name)
		}
	}
	return nil
}

// validateWebhookAttachmentCoverage mirrors validateAppBucketReadiness's
// pattern for webhook_attachment, the same way this app already
// requires its one bucket to exist: the named kind: webhook config must
// already exist, and must register every service this app selects
// webhooks for. Without this, a service selecting webhooks whose attached
// webhook config never registered it fails silently -- no signing secret, no
// endpoint accepting deliveries under this label, the events just never
// arrive with no error anywhere (see plans/plan-webhook-kind.md's "known
// gap" note). Checked once at plan time (resolveSDKSelections) and again at
// apply (generateSDKForApply/executeMCPConfigApply), same defense-in-depth
// as bucket readiness, since the referenced webhook config can be edited
// or removed between plan and apply.
func validateWebhookAttachmentCoverage(ctx context.Context, configStore store.ConfigRepository, s store.Store, doc sdkConfigDocument) error {
	name := strings.TrimSpace(doc.WebhookAttachment)
	// Attachment-free SDKs have no registration state to inspect.
	if name == "" {
		return nil // validateWebhookAttachmentRequired already guarantees no service needs one
	}
	state, err := configStore.GetConfigState(ctx, "webhook:"+name)
	if err != nil {
		return workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to fetch webhook attachment state"}
	}
	if state == nil {
		return workspaceConfigHTTPError{status: http.StatusBadRequest, message: "webhook attachment not found: " + name}
	}
	registered, err := webhookAttachmentServiceNames(state.DesiredState)
	if err != nil {
		return workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "invalid webhook attachment state"}
	}
	var unresolved []string
	for svcName, service := range doc.Services {
		// Operation-only services do not depend on the inbound registration bundle.
		if len(service.Webhooks) == 0 && !service.WebhooksSelectAll {
			continue
		}
		// Exact keys avoid a store lookup for the common case while retaining existing behavior.
		if registered[svcName] {
			continue
		}
		unresolved = append(unresolved, svcName)
	}
	// A key can be either the Registry display name or its stable slug, so raw map equality is not identity authority.
	if len(unresolved) == 0 {
		return nil
	}
	aliases := append([]string(nil), unresolved...)
	for registeredName := range registered {
		aliases = append(aliases, registeredName)
	}
	activations, err := s.ListWorkspaceServices(ctx, aliases)
	if err != nil {
		return workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to resolve webhook attachment services"}
	}
	byAlias := workspaceWebhookServicesByKey(activations, aliases)
	registeredIDs := make(map[uuid.UUID]bool, len(registered))
	for registeredName := range registered {
		// Only locally activated identities can prove that two different aliases name the same service.
		if activation, ok := byAlias[registeredName]; ok {
			registeredIDs[activation.ServiceID] = true
		}
	}
	var missing []string
	missingIDs := make([]uuid.UUID, 0, len(unresolved))
	missingByName := make(map[string]uuid.UUID, len(unresolved))
	// Partition unresolved keys into unknown identities (immediate failure) and
	// resolved identities that may still be owned by this webhook attachment in persisted registrations.
	for _, svcName := range unresolved {
		activation, resolved := byAlias[svcName]
		// Missing identity must fail closed instead of silently losing inbound delivery.
		if !resolved {
			return workspaceConfigHTTPError{status: http.StatusBadRequest, message: fmt.Sprintf(
				"service %s selects webhooks but webhook attachment %q does not register it", svcName, name)}
		}
		if registeredIDs[activation.ServiceID] {
			continue
		}
		missing = append(missing, svcName)
		missingIDs = append(missingIDs, activation.ServiceID)
		missingByName[svcName] = activation.ServiceID
	}
	// If desired_state keys used a Registry-resolved alias not matched locally, verify committed registration ownership.
	if len(missingIDs) > 0 {
		owners, ownerErr := s.WorkspaceWebhookOwnersByLabel(ctx, missingIDs, name)
		if ownerErr != nil {
			return workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to verify webhook attachment registrations"}
		}
		expectedConfigKey := "webhook:" + name
		// Require an explicit ownership match in persisted registrations before admitting the service.
		for _, svcName := range missing {
			if owners[missingByName[svcName]] != expectedConfigKey {
				return workspaceConfigHTTPError{status: http.StatusBadRequest, message: fmt.Sprintf(
					"service %s selects webhooks but webhook attachment %q does not register it", svcName, name)}
			}
		}
	}
	return nil
}

// decodeAppApplyPlan decodes a stored SDK/MCP plan's desired state and
// resolved payload, then re-verifies immutable bucket identity and webhook
// attachment coverage without treating mutable credential values as apply authority.
// kind customizes the "invalid resolved ... plan" message only; decoding and
// validation are identical for both, so this is the one place that logic
// lives rather than duplicated per app kind.
func decodeAppApplyPlan(ctx context.Context, configStore store.ConfigRepository, s store.Store, plan *store.ConfigPlan, kind string) (sdkConfigDocument, appResolvedPayload, error) {
	var doc sdkConfigDocument
	var payload appResolvedPayload
	if json.Unmarshal(plan.DesiredState, &doc) != nil || json.Unmarshal(plan.ResolvedPayload, &payload) != nil {
		return sdkConfigDocument{}, appResolvedPayload{}, workspaceConfigHTTPError{status: http.StatusConflict, message: "invalid resolved " + kind + " plan"}
	}
	// Recheck operator opt-in before a previously planned import can mutate app state.
	if err := validateImportedMCPFeature(doc); err != nil {
		return sdkConfigDocument{}, appResolvedPayload{}, workspaceConfigHTTPError{status: http.StatusForbidden, message: err.Error()}
	}
	// Bridge pins must still match reviewed, authorized contracts before publication.
	// Live agent grants are checked again so a saved plan cannot restore revoked access.
	if err := verifyAgentAttachments(ctx, s, doc, payload); err != nil {
		return sdkConfigDocument{}, appResolvedPayload{}, err
	}
	if err := verifyBridgeAttachments(ctx, s, doc, payload); err != nil {
		return sdkConfigDocument{}, appResolvedPayload{}, err
	}
	// References retain the exact authorized version across delayed applies.
	if err := verifyUnifiedAppAttachments(ctx, s, doc, payload); err != nil {
		return sdkConfigDocument{}, appResolvedPayload{}, err
	}
	// A renamed or replaced permitted bucket must never inherit an earlier plan grant.
	if err := verifyRuntimeBucketPlan(ctx, s, doc, payload.RuntimeBuckets); err != nil {
		return sdkConfigDocument{}, appResolvedPayload{}, err
	}
	// Revalidate any named or pinned identity. A service-free review can omit both, never just one.
	if store.AppKind(doc.Kind).RequiresBucket(len(doc.Services)) || doc.Bucket != "" || payload.BucketID != uuid.Nil {
		// A stale or partial binding cannot become a different default at apply time.
		if _, err := validateAppBucketIdentity(ctx, s, doc.Bucket, payload.BucketID); err != nil {
			return sdkConfigDocument{}, appResolvedPayload{}, err
		}
	}
	// Every per-service override gets the same immutable-identity re-check as
	// the family default before apply may persist or trust any of them.
	if _, err := validateAppServiceBucketIdentities(ctx, s, payload.ServiceBuckets); err != nil {
		return sdkConfigDocument{}, appResolvedPayload{}, err
	}
	// Credential values are mutable runtime dependencies, so apply preserves the
	// immutable bucket identity without requiring the bucket to be ready now.
	if err := validateWebhookAttachmentCoverage(ctx, configStore, s, doc); err != nil {
		return sdkConfigDocument{}, appResolvedPayload{}, err
	}
	return doc, payload, nil
}

// webhookAttachmentServiceNames extracts just the service keys from a
// kind: webhook config's stored desired state -- the only thing coverage
// validation needs. Kept local rather than importing
// webhook_config_handlers.go's own decode target, since that struct's
// Services value shape (secret ref, string) is irrelevant here and would be
// a coupling this check doesn't actually need.
func webhookAttachmentServiceNames(desiredState json.RawMessage) (map[string]bool, error) {
	var doc struct {
		Services map[string]json.RawMessage `json:"services"`
	}
	if err := json.Unmarshal(desiredState, &doc); err != nil {
		return nil, err
	}
	names := make(map[string]bool, len(doc.Services))
	for name := range doc.Services {
		names[name] = true
	}
	return names, nil
}

// validateAppServiceDocs rejects empty operation surfaces and unknown
// auth types before selectors are resolved against Registry metadata.
func validateAppServiceDocs(services map[string]sdkConfigServiceDoc) error {
	if len(services) == 0 {
		return errors.New("app config requires at least one service")
	}
	for name, service := range services {
		// An inbound event is a complete capability for SDK, MCP, and hosted Unified App consumers.
		if err := validateAppServiceDoc(name, service); err != nil {
			return err
		}
	}
	return nil
}

// validateAppServiceDoc enforces one unambiguous capability-selection mode before resolving auth or injections.
func validateAppServiceDoc(name string, service sdkConfigServiceDoc) error {
	// Capability shape is independent of injection and authentication policy, so reject ambiguity first.
	if err := validateAppServiceCapabilitySelection(name, service); err != nil {
		return err
	}
	// Injection grammar must fail before any Registry or bucket lookup begins.
	if err := validateAppInjectionDocs(name, service.Injections); err != nil {
		return err
	}
	// Omitting an auth selector delegates to the operation contracts resolved later in planning.
	if service.Auth == nil {
		return nil
	}
	// A present selector must name its canonical authentication family explicitly.
	if strings.TrimSpace(service.Auth.Type) == "" {
		return fmt.Errorf("service %s auth requires type", name)
	}
	// Only authentication types supported by Engine credential routing may enter immutable app state.
	if !validAppAuthType(service.Auth.Type) {
		return fmt.Errorf("service %s auth type must be one of basic, bearer, api_key, oauth, oidc, or mtls", name)
	}
	return validateAppAuthReferenceIntent(name, service.Auth)
}

// validateAppServiceCapabilitySelection requires a useful surface and keeps explicit and wildcard operation authority mutually exclusive.
func validateAppServiceCapabilitySelection(name string, service sdkConfigServiceDoc) error {
	// An empty capability surface cannot produce a usable immutable app selection.
	if !hasAppServiceCapabilities(service) {
		return fmt.Errorf("service %s requires at least one operation, webhook, or imported MCP capability", name)
	}
	// Explicit names and select-all are competing authorities, so accepting both would make immutable scope intent ambiguous.
	if len(service.Operations) > 0 && service.SelectAll {
		return fmt.Errorf("service %s cannot set both operations and select_all", name)
	}
	return nil
}

// validateAppAuthReferenceIntent keeps app-owned references limited to exact OAuth/OIDC application families.
func validateAppAuthReferenceIntent(serviceName string, auth *sdkAppAuthDoc) error {
	// Direct selections retain their established behavior when no source is declared.
	if strings.TrimSpace(auth.Ref) == "" {
		return nil
	}
	authType := strings.ToLower(strings.TrimSpace(auth.Type))
	// Static credentials remain direct bucket material and cannot borrow the OAuth application-routing contract.
	if authType != "oauth" && authType != "oidc" {
		return fmt.Errorf("service %s auth ref supports only oauth or oidc", serviceName)
	}
	// Exact target scheme identity prevents a reference from floating when a provider adds another OAuth scheme.
	if strings.TrimSpace(auth.Name) == "" {
		return fmt.Errorf("service %s auth ref requires name", serviceName)
	}
	_, err := parseAppAuthReference(auth.Ref)
	// Grammar failures retain the destination label needed to repair multi-service app config.
	if err != nil {
		return fmt.Errorf("service %s auth ref: %w", serviceName, err)
	}
	return nil
}

type appAuthReference struct {
	ServiceKey string
	AuthName   string
	// Managed is true only for the reserved Fused-owned bucket namespace
	// (${fused.bucket.auth.<service>.<authName>}), which routes consent and
	// refresh through the managed-auth broker. It is never inferred from a
	// missing local credential; the reference must appear verbatim in config.
	Managed bool
}

// parseAppAuthReference admits one whole credential-family reference with
// dot-free identities. Two forms are accepted:
//
//	${bucket.auth.<service>.<authName>}       another workspace service's app pair
//	${fused.bucket.auth.<service>.<authName>} Fused's own managed app (via broker)
func parseAppAuthReference(value string) (appAuthReference, error) {
	const localPrefix = "${bucket.auth."
	const managedPrefix = "${fused.bucket.auth."
	trimmed := strings.TrimSpace(value)
	// Requiring the complete interpolation prevents surrounding text from changing credential identity.
	if value != trimmed || !strings.HasSuffix(value, "}") {
		return appAuthReference{}, errors.New("must use ${bucket.auth.<service>.<authName>} or ${fused.bucket.auth.<service>.<authName>}")
	}
	// The reserved Fused-owned namespace selects a managed app and is never a
	// fallback; the plain bucket namespace keeps its existing local meaning.
	prefix := localPrefix
	managed := false
	if strings.HasPrefix(value, managedPrefix) {
		prefix = managedPrefix
		managed = true
	} else if !strings.HasPrefix(value, localPrefix) {
		return appAuthReference{}, errors.New("must use ${bucket.auth.<service>.<authName>} or ${fused.bucket.auth.<service>.<authName>}")
	}
	parts := strings.Split(strings.TrimSuffix(strings.TrimPrefix(value, prefix), "}"), ".")
	// Exact arity keeps service and auth-scheme lookup deterministic.
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return appAuthReference{}, errors.New("must name one service and auth scheme")
	}
	// Closed segments prevent interpolation tokens and whitespace from becoming persisted source identities.
	if strings.ContainsAny(parts[0]+parts[1], " \t\r\n{}$") {
		return appAuthReference{}, errors.New("must name one service and auth scheme")
	}
	return appAuthReference{ServiceKey: parts[0], AuthName: parts[1], Managed: managed}, nil
}

// validateAppInjectionDocs reserves host-template binding for non-secret
// values from the app's own bucket and rejects ambiguous duplicate targets.
func validateAppInjectionDocs(service string, injections []InjectionConfig) error {
	serverTargets := make(map[string]struct{})
	// Other injection locations retain their established transport behavior;
	// this boundary owns only the new privileged server-template target.
	for _, injection := range injections {
		// Non-routing targets continue through their existing transport owners.
		if !strings.EqualFold(strings.TrimSpace(injection.Location), appServerVariableLocation) {
			continue
		}
		name := strings.TrimSpace(injection.Name)
		// Target names must match the canonical provider placeholder grammar.
		if !serverrouting.IsVariableName(name) {
			return fmt.Errorf("service %s server_variable injection name is invalid", service)
		}
		// URL material must not pull from secret storage because resolved hosts
		// and paths are provider routing data rather than credential transport.
		if !sandbox.IsExactNonSecretBucketReference(strings.TrimSpace(injection.Value)) {
			return fmt.Errorf("service %s server_variable injection %q requires ${bucket.env.*} or ${bucket.values.*}", service, name)
		}
		mode := strings.ToLower(strings.TrimSpace(injection.Mode))
		// Closed mode admission prevents an ignored binding from looking valid.
		if mode != "" && mode != "force" && mode != "default" {
			return fmt.Errorf("service %s server_variable injection %q mode must be force or default", service, name)
		}
		// A single app must not provide two competing values for one placeholder.
		if _, duplicate := serverTargets[name]; duplicate {
			return fmt.Errorf("service %s has duplicate server_variable injection %q", service, name)
		}
		serverTargets[name] = struct{}{}
	}
	return nil
}

// validAppAuthType keeps the public config vocabulary independent of
// provider-specific OpenAPI scheme names.
func validAppAuthType(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "basic", "bearer", "api_key", "oauth", "oidc", "mtls":
		return true
	default:
		return false
	}
}

func validateSDKConfigKey(configKey string, doc sdkConfigDocument) error {
	expected := fmt.Sprintf("%s:%s:%s", doc.Kind, doc.Name, doc.Version)
	// Engine enforces the same identity the CLI derives, so hand-written API
	// callers cannot store plans under stale or ambiguous sdk:<name> keys.
	if configKey != expected {
		return fmt.Errorf("config_key %q must match %q", configKey, expected)
	}
	return nil
}

// setSDKConfigSpanAttributes records only bounded SDK plan counts and language metadata on the configuration span.
func setSDKConfigSpanAttributes(span trace.Span, configKey string, doc sdkConfigDocument) {
	span.SetAttributes(
		attribute.String("config_key", configKey),
		attribute.String("app.kind", doc.Kind),
		attribute.String("app.version", doc.Version),
		attribute.String("app.language", doc.Language),
		attribute.Int("app.service_count", len(doc.Services)),
	)
}

// createSDKConfigPlan binds SDK-backed apps to admitted local snapshots while retaining the shared app plan lifecycle.
func createSDKConfigPlan(
	ctx context.Context,
	configStore store.ConfigRepository,
	s store.Store,
	registryClient sandbox.RegistryClient,
	call sdkPlanCall,
) (sdkPlanResult, error) {
	registryClient, err := localSnapshotPlanningClient(s, registryClient, sdkConfigGeneratesPackage(call.document))
	// Planning cannot restore a live catalogue path when local snapshot authority is unavailable.
	if err != nil {
		return sdkPlanResult{}, err
	}
	currentState, appID, err := loadSDKPlanState(ctx, configStore, s, call)
	// Existing app identity must resolve before a new plan can reuse its pins.
	if err != nil {
		return sdkPlanResult{}, err
	}
	authorizationState, authorizationID, err := deploymentPlanAuthorization(ctx, s, call, currentState, appID)
	// New versions inherit only the original family's authority, not its immutable version state.
	if err != nil {
		return sdkPlanResult{}, err
	}
	owner, bucket, bucketOverrides, err := resolveAppPlanOwnerAndBucket(
		ctx, s, authorizationState, call.actor, call.request.OwnerTeamSlug, call.document,
	)
	// Bucket and owner authorization remain independent of contract retention.
	if err != nil {
		return sdkPlanResult{}, err
	}
	// A plan must pass identity and quota admission before resolving its provider definition.
	if err := admitAppPlanFamily(ctx, s, call.accountID, call.document); err != nil {
		return sdkPlanResult{}, err
	}
	call.request.OwnerSubjectID, call.request.OwnerTeamID = owner.subjectID, owner.teamID
	definition, err := resolveSDKPlanDefinition(ctx, configStore, s, registryClient, call, currentState, *bucket, bucketOverrides, appID)
	// Incomplete pin, auth, or selection resolution cannot become a stored plan.
	if err != nil {
		return sdkPlanResult{}, err
	}
	notifications := sdkPlanNotifications(ctx, configStore, registryClient, call, definition.resolvedServices, definition.noop)
	var attachmentPayload appResolvedPayload
	// Locally produced payload must decode before dependency authority is granted.
	if err := json.Unmarshal(definition.resolvedPayload, &attachmentPayload); err != nil {
		return sdkPlanResult{}, err
	}
	// Detect Manifest v2 Unified Apps so per-entry operation grants replace coarse service.consume while keeping bucket.use.
	var opGrantReqs []store.OperationGrantRequirement
	var isManifestV2 bool
	if attachmentPayload.ExecutionBundle != nil {
		_, opGrantReqs, isManifestV2, err = extractManifestV2OperationGrantRequirements(attachmentPayload.ExecutionBundle.Manifest)
		// Reject invalid v2 manifests instead of falling back to coarse permissions.
		if err != nil {
			return sdkPlanResult{}, workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()}
		}
	}
	var requiredPermissions json.RawMessage
	var requiredCount int
	if isManifestV2 {
		requiredPermissions, requiredCount, err = configPlanRequiredPermissionsWithoutServiceConsume(
			ctx, s, appPermissionState(authorizationState, authorizationID), definition.buckets.distinct(), call.document.Name, appConfigPermissionType(call.document), call.document.MCP != nil,
		)
	} else {
		requiredPermissions, requiredCount, err = configPlanRequiredPermissionsWithBuckets(
			ctx, s, appPermissionState(authorizationState, authorizationID), serviceNamesFromResolved(definition.resolvedServices), definition.buckets.distinct(), call.document.Name, appConfigPermissionType(call.document), call.document.MCP != nil,
		)
	}
	// A retained contract grants no additional control-plane permissions.
	if err != nil {
		return sdkPlanResult{}, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to compute required permissions"}
	}
	payloadChanged := false
	// Persist the approved family anchor for apply-time ownership checks without reusing its version ID.
	if call.authorizationAppID != uuid.Nil {
		attachmentPayload.AuthorizationAppID = authorizationID
		payloadChanged = true
	}
	requiredPermissions, requiredCount, err = attachmentPermissions(requiredPermissions, attachmentPayload.UnifiedApps, attachmentPayload.Bridges)
	if err != nil {
		return sdkPlanResult{}, err
	}
	// Agent catalogue access belongs to the saved review; caller approval remains a separate runtime grant.
	requiredPermissions, requiredCount, err = agentAttachmentPermissions(ctx, requiredPermissions, attachmentPayload.Agents)
	if err != nil {
		return sdkPlanResult{}, err
	}
	// Planning must prove the same ownership that apply will enforce again.
	if err := preflightConfigOwnership(ctx, s, call.actor, owner, optionalActorID(authorizationID), requiredPermissions); err != nil {
		return sdkPlanResult{}, err
	}
	// Enforce exact per-entry operation grants for Manifest v2 Unified Apps and pin the verified authorization revision.
	if isManifestV2 {
		approvalRev, err := preflightOperationGrants(ctx, s, call.actor, owner, opGrantReqs)
		// Refuse to persist a plan when any required entry operation lacks authorization.
		if err != nil {
			return sdkPlanResult{}, err
		}
		attachmentPayload.ApprovalRevision = approvalRev
		payloadChanged = true
	}
	// Re-encode resolvedPayload only when authorization fields were injected into the payload.
	if payloadChanged {
		definition.resolvedPayload, err = json.Marshal(attachmentPayload)
		// Abort plan persistence if the updated payload fails serialization.
		if err != nil {
			return sdkPlanResult{}, err
		}
	}
	plan, err := configStore.CreateConfigPlan(ctx, store.CreateConfigPlanParams{
		ConfigKey:           call.request.ConfigKey,
		ConfigType:          store.ConfigType(call.document.Kind),
		OwnerSubjectID:      call.request.OwnerSubjectID,
		OwnerTeamID:         call.request.OwnerTeamID,
		SourceHash:          call.request.SourceHash,
		BaseGeneration:      currentGeneration(currentState),
		Actions:             []byte("[]"),
		DesiredState:        definition.desiredState,
		ResolvedPayload:     definition.resolvedPayload,
		Blockers:            []byte("[]"),
		Warnings:            appCredentialPlanWarnings(definition.readiness),
		RequiredPermissions: requiredPermissions,
		CreatedBy:           call.accountID,
		SupersedeExisting:   true,
	})
	// Only a durably stored plan can be returned as ready for apply.
	if err != nil {
		slog.ErrorContext(ctx, "SDKConfigPlanHandler: CreateConfigPlan error", slog.Any("error", err))
		return sdkPlanResult{}, configPlanSaveHTTPError(err)
	}
	trace.SpanFromContext(ctx).SetAttributes(attribute.Int("required_permissions_count", requiredCount))
	return sdkPlanResult{
		plan:          plan,
		summary:       appPlanSummary(appID == uuid.Nil, !definition.noop && appID != uuid.Nil, definition.services, call.document, attachmentPayload.Bridges),
		notifications: withAgentSelectionNotice(withAppCredentialReadinessWarning(notifications, definition.readiness), attachmentPayload.Agents),
		readiness:     definition.readiness,
	}, nil
}

// admitAppPlanFamily checks immutable identity before each independent family quota.
func admitAppPlanFamily(ctx context.Context, s store.Store, accountID uuid.UUID, doc sdkConfigDocument) error {
	// Capacity cannot make a retired or conflicting family identity reusable.
	if err := preflightSDKFamilyLifecycle(ctx, s, accountID, doc); err != nil {
		return withWorkspaceConfigErrorMetadata(err, "plan_admission", "", "not_committed")
	}
	// Quota admission follows the cheaper authoritative identity fence.
	if err := enforceConfiguredFamilyLimit(ctx, s, accountID, doc); err != nil {
		return withWorkspaceConfigErrorMetadata(err, "plan_admission", "", "not_committed")
	}
	// Hosted MCP delivery consumes its own allowance as well as the App allowance.
	if doc.MCP != nil {
		if err := enforceMCPFamilyLimit(ctx, s, accountID, doc.Name, true); err != nil {
			return withWorkspaceConfigErrorMetadata(err, "plan_admission", "", "not_committed")
		}
	}
	return nil
}

// sdkConfigGeneratesPackage preserves the historical absent-means-generate policy at the snapshot-authority boundary.
func sdkConfigGeneratesPackage(doc sdkConfigDocument) bool {
	// v2 Unified Apps generate packages only when delivery.sdk.languages is explicitly populated.
	if doc.Kind == store.AppKindUnifiedApp.String() {
		return len(doc.SDKLanguages) > 0
	}
	// Only an explicit false selects the direct API path that executes from the admitted local runtime snapshot.
	return doc.Generate == nil || *doc.Generate
}

// appKindFromDocument defaults legacy SDK-internal callers while preserving explicit Unified App identity.
func appKindFromDocument(doc sdkConfigDocument) store.AppKind {
	// Public admission requires kind, but older internal apply fixtures omit it.
	if doc.Kind == store.AppKindUnifiedApp.String() {
		return store.AppKindUnifiedApp
	}
	return store.AppKindSDK
}

// appConfigPermissionType keeps Unified App grants distinct from package-free SDK API grants.
func appConfigPermissionType(doc sdkConfigDocument) string {
	// The authored execute family has its own manage/use permission namespace.
	if doc.Kind == store.AppKindUnifiedApp.String() {
		return store.AppKindUnifiedApp.String()
	}
	return string(sdkConfigDeliveryMode(doc))
}

// appPlanSummary presents the persisted family kind independently of package delivery.
func appPlanSummary(create, update bool, services []map[string]any, doc sdkConfigDocument, bridgeGroups ...[]models.BridgeBinding) map[string]any {
	summary := sdkPlanSummary(create, update, services, sdkConfigGeneratesPackage(doc))
	if doc.Kind == store.AppKindUnifiedApp.String() {
		summary = map[string]any{"create_execution": create, "update_execution": update, "services": services, "runtime_buckets": doc.RuntimeBuckets}
	}
	if len(bridgeGroups) > 0 && len(bridgeGroups[0]) > 0 {
		selections := []map[string]any{}
		for _, binding := range bridgeGroups[0] {
			selections = append(selections, map[string]any{"group": binding.Group, "connection": binding.ConnectionID, "operation": binding.OperationID, "kind": binding.Kind})
		}
		summary["bridges"] = selections
	}
	return summary
}

// resolveSDKPlanDefinition resolves sdk plan definition from immutable app scope before provider dispatch.
func resolveSDKPlanDefinition(ctx context.Context, configStore store.ConfigRepository, s store.Store, registryClient sandbox.RegistryClient, call sdkPlanCall, current *store.ConfigState, bucket store.Bucket, bucketOverrides map[string]store.Bucket, appID uuid.UUID) (sdkPlanDefinition, error) {
	selections, services, resolvedServices, credentialSources, stateDoc, buckets, err := resolveSDKSelectionsWithRuntimeBuckets(ctx, configStore, s, registryClient, call.apiKey, call.document, previousSDKDocument(current), bucket, bucketOverrides)
	// Selection/auth admission must precede generation identity binding.
	if err != nil {
		return sdkPlanDefinition{}, err
	}
	bindings, err := resolveSDKContractBindings(ctx, registryClient, call.apiKey, append(resolvedServices, credentialSources...))
	// An unpinned snapshot can execute old apps, but cannot authorize a new generation plan.
	if err != nil {
		return sdkPlanDefinition{}, generationPinPlanError(err, workspaceConfigHTTPError{status: http.StatusBadRequest, message: "failed to bind service contract revisions"})
	}
	targetBindings, credentialSourceBindings := splitAppContractBindings(bindings, resolvedServices)
	selections = finalizeAppSelections(selections, targetBindings)
	err = compileAppPlanDeclarations(ctx, s, call.document, appID, selections)
	// Authored runtime code must bind to the same selected physical scope.
	if err != nil {
		return sdkPlanDefinition{}, err
	}
	readiness, err := inspectAppBucketReadiness(ctx, s, buckets, selections, appReadinessServiceNames(append(append([]sdkResolvedService{}, resolvedServices...), credentialSources...), nil))
	// Read failures remain planning failures, while authoritative absence becomes
	// metadata only after immutable physical scope admission.
	if err != nil {
		return sdkPlanDefinition{}, err
	}
	desiredState, _ := json.Marshal(stateDoc)
	// A published version cannot accept changed content even if generation is skipped.
	if current != nil && !sameCanonicalAppState(current.DesiredState, desiredState) {
		return sdkPlanDefinition{}, immutableAppVersionError("plan_admission")
	}
	unchanged := current != nil && sameCanonicalAppState(current.DesiredState, desiredState)
	noop, err := sdkPlanIsNoop(ctx, s, call.accountID, appID, unchanged, call.document.MCP != nil)
	// No-op requires complete local immutable-state verification, not source-text equality alone.
	if err != nil {
		return sdkPlanDefinition{}, err
	}
	generationRequest := sdkGenerateRequest(call.document, selections, targetBindings, call.defaultEngineURL)
	payload := resolvedSDKPayload(generationRequest, bucket.ID, appID, noop, buckets.Overrides)
	payload.RuntimeBuckets = runtimeBucketRefs(buckets.Runtime)
	// Metadata and attachments belong to the same immutable payload as runtime bucket scope.
	err = completeResolvedAppPayload(ctx, s, call, credentialSourceBindings, nil, &payload)
	if err != nil {
		return sdkPlanDefinition{}, err
	}
	resolvedPayload, _ := json.Marshal(payload)
	return sdkPlanDefinition{services: services, resolvedServices: resolvedServices, desiredState: desiredState, resolvedPayload: resolvedPayload, noop: noop, readiness: readiness, buckets: buckets}, nil
}

// completeResolvedAppPayload freezes optional hosted metadata and dependency authority together.
func completeResolvedAppPayload(ctx context.Context, s store.Store, call sdkPlanCall, credentialSources []sdkContractBinding, artifact *executionPlanArtifact, payload *appResolvedPayload) error {
	// Hosted MCP metadata changes presentation without widening physical selection.
	if call.document.MCP != nil {
		payload.HostedMCP = true
		payload.Description = strings.TrimSpace(call.document.MCP.Description)
		payload.FusedIntelligentClassifier = call.document.MCP.FusedIntelligentClassifier
	}
	payload.CredentialSourceBindings = credentialSources
	payload.ExecutionBundle = artifact
	var err error
	// Selected agent registrations are pinned independently from provider services and future caller approval.
	payload.Agents, err = resolveAgentAttachments(ctx, s, call.accountID, call.document)
	if err != nil {
		return err
	}
	payload.UnifiedApps, err = resolveUnifiedAppAttachments(ctx, s, call.accountID, call.document)
	// A failed hosted dependency must not be hidden by Bridge resolution.
	if err != nil {
		return err
	}
	if artifact != nil {
		payload.Bridges = artifact.ResolvedBridges
		return nil
	}
	payload.Bridges, err = resolveBridgeAttachments(ctx, s, call.accountID, call.document)
	return err
}

// resolveSDKSelectionsWithRuntimeBuckets adds the finite routing scope to shared plan permission requirements.
func resolveSDKSelectionsWithRuntimeBuckets(ctx context.Context, configStore store.ConfigRepository, s store.Store, registryClient sandbox.RegistryClient, apiKey string, doc, previous sdkConfigDocument, bucket store.Bucket, overrides map[string]store.Bucket) ([]models.SDKSelection, []map[string]any, []sdkResolvedService, []sdkResolvedService, sdkConfigDocument, appBucketSet, error) {
	selections, summary, services, sources, state, buckets, err := resolveSDKSelections(ctx, configStore, s, registryClient, apiKey, doc, previous, bucket, overrides)
	// Provider admission must succeed before extra bucket identities can enter the plan.
	if err != nil {
		return nil, nil, nil, nil, sdkConfigDocument{}, appBucketSet{}, err
	}
	buckets.Runtime, err = resolveRuntimeBuckets(ctx, s, doc)
	return selections, summary, services, sources, state, buckets, err
}

// compileAppPlanDeclarations checks direct API OpenAPI projections against the resolved SDK scope.
func compileAppPlanDeclarations(ctx context.Context, s store.Store, doc sdkConfigDocument, appID uuid.UUID, selections []models.SDKSelection) error {
	// A direct REST API must prove its exact immutable OpenAPI projection before a plan can become apply authority.
	return validateDirectAPIOpenAPIPlan(ctx, s, doc, appID, selections)
}

// sdkPlanIsNoop requires canonical desired state and delivery to match the existing app runtime.
func sdkPlanIsNoop(ctx context.Context, s store.Store, accountID, appID uuid.UUID, unchanged, hostedMCP bool) (bool, error) {
	if !unchanged || appID == uuid.Nil {
		return false, nil
	}
	scope, err := s.GetAppRuntime(ctx, appID)
	if errors.Is(err, store.ErrAppRuntimeNotFound) {
		return false, nil
	}
	if err != nil {
		return false, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to verify sdk runtime state"}
	}
	// Delivery must match the persisted version before skipping publication and route promotion.
	return scope.AccountID == accountID && scope.HostedMCP == hostedMCP, nil
}

func appPermissionState(current *store.ConfigState, appID uuid.UUID) *store.ConfigState {
	if current != nil || appID == uuid.Nil {
		return current
	}
	// A reconciled snapshot is an existing Registry package even though its
	// Engine config state was intentionally cleared. Authorize manage on that
	// exact identity instead of treating reconfiguration as a fresh create.
	return &store.ConfigState{LatestResourceID: &appID}
}

func loadSDKPlanState(ctx context.Context, configStore store.ConfigRepository, s store.Store, call sdkPlanCall) (*store.ConfigState, uuid.UUID, error) {
	current, err := configStore.GetConfigState(ctx, call.request.ConfigKey)
	if err != nil {
		return nil, uuid.Nil, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to fetch config state"}
	}
	appID, err := resolvedAppIDForPlan(ctx, s, call.accountID, current, call.document)
	return current, appID, err
}

func sdkPlanNotifications(ctx context.Context, configStore store.ConfigRepository, registryClient sandbox.RegistryClient, call sdkPlanCall, services []sdkResolvedService, unchanged bool) notificationInbox {
	if unchanged {
		return notificationInbox{}
	}
	return collectSDKPlanNotifications(ctx, configStore, registryClient, call, services)
}

func resolvedAppIDForPlan(ctx context.Context, s store.Store, accountID uuid.UUID, current *store.ConfigState, doc sdkConfigDocument) (uuid.UUID, error) {
	if id := existingConfigResourceID(current); id != nil {
		trace.SpanFromContext(ctx).SetAttributes(attribute.String("app.identity_source", "config_state"))
		return *id, nil
	}
	// Config state is the authoritative pointer for an Engine-owned app. The
	// Registry no longer restores SDK/MCP definitions after a database reset.
	trace.SpanFromContext(ctx).SetAttributes(attribute.String("app.identity_source", "new"))
	return uuid.Nil, nil
}

// resolveAppPlanOwnerAndBucket resolves plan owner authorization plus every
// bucket this plan can touch: the family default and, keyed by authored
// service name, any per-service override. RBAC for overrides is not checked
// here -- every returned bucket later feeds configPlanRequiredPermissionsWithBuckets,
// which is the single place bucket-scoped permissions are computed.
func resolveAppPlanOwnerAndBucket(
	ctx context.Context,
	s store.Store,
	current *store.ConfigState,
	actor accesscontrol.Actor,
	requestedOwnerTeamSlug string,
	doc sdkConfigDocument,
) (configOwner, *store.Bucket, map[string]store.Bucket, error) {
	owner, err := resolveConfigPlanOwner(ctx, s, current, actor, requestedOwnerTeamSlug)
	if err != nil {
		return configOwner{}, nil, nil, err
	}
	// Skip bucket lookup entirely for attachment-only apps. Explicit legacy bindings remain authorized.
	if strings.TrimSpace(doc.Bucket) == "" && !store.AppKind(doc.Kind).RequiresBucket(len(doc.Services)) {
		return owner, &store.Bucket{}, nil, nil
	}
	bucket, err := resolveAppBucket(ctx, s, doc.Bucket)
	// Service-bearing apps and explicit bucket names must resolve before any permissions are recorded.
	if err != nil {
		return configOwner{}, nil, nil, err
	}
	overrides, err := resolveAppServiceBucketOverrides(ctx, s, doc)
	if err != nil {
		return configOwner{}, nil, nil, err
	}
	return owner, bucket, overrides, nil
}

// resolveAppServiceBucketOverrides resolves each distinct per-service bucket
// override name declared in doc.Services, keyed by the authored service key
// (the same map key resolveSDKSelections iterates over). Lookups are cached
// per distinct bucket name so a config with many services on the same
// override bucket does not repeat the same existence check.
func resolveAppServiceBucketOverrides(ctx context.Context, s store.Store, doc sdkConfigDocument) (map[string]store.Bucket, error) {
	byName := make(map[string]store.Bucket)
	result := make(map[string]store.Bucket, len(doc.Services))
	for serviceKey, serviceDoc := range doc.Services {
		name := strings.TrimSpace(serviceDoc.Bucket)
		// Empty override means this service resolves through the family default bucket.
		if name == "" {
			continue
		}
		bucket, ok := byName[name]
		if !ok {
			resolved, err := resolveAppBucket(ctx, s, name)
			if err != nil {
				return nil, err
			}
			bucket = *resolved
			byName[name] = bucket
		}
		result[serviceKey] = bucket
	}
	return result, nil
}

// resolveSDKSelections binds admitted contracts and bucket metadata while preserving a previously reviewed immutable auth choice.
func resolveSDKSelections(
	ctx context.Context,
	configStore store.ConfigRepository,
	s store.Store,
	registryClient sandbox.RegistryClient,
	apiKey string,

	doc sdkConfigDocument,
	previous sdkConfigDocument,
	defaultBucket store.Bucket,
	bucketOverrides map[string]store.Bucket,
) ([]models.SDKSelection, []map[string]any, []sdkResolvedService, []sdkResolvedService, sdkConfigDocument, appBucketSet, error) {
	doc = canonicalAppDocument(doc)
	services, err := workspaceServicesByConfigKey(ctx, s, registryClient, apiKey, doc)
	// Exact service identity must be known before any allowed-version membership is checked.
	if err != nil {
		return nil, nil, nil, nil, sdkConfigDocument{}, appBucketSet{}, err
	}
	// One batched lookup for every service this SDK config references,
	// instead of one ListWorkspaceServiceVersions call per service inside the
	// loop below -- see ensureSDKVersionAllowed's doc comment.
	allowedVersions, err := s.ListWorkspaceServiceVersionsForServices(ctx, sdkReferencedServiceIDs(doc, services))
	// A failed batch cannot be interpreted as permission to use any Registry version.
	if err != nil {
		return nil, nil, nil, nil, sdkConfigDocument{}, appBucketSet{}, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to list allowed versions"}
	}
	// Hosted-only consumers publish an explicit empty physical scope, never null.
	selections := make([]models.SDKSelection, 0, len(doc.Services))
	var summary []map[string]any
	var resolved []sdkResolvedService
	stateDoc := doc
	stateDoc.Services = make(map[string]sdkConfigServiceDoc, len(doc.Services))
	// Resolve inherited auth without mutating the caller's authored document or source hash.
	planningDoc := doc
	planningDoc.Services = make(map[string]sdkConfigServiceDoc, len(doc.Services))
	// serviceBucketOverrides is keyed by resolved ServiceID (not the authored
	// config key) so it survives being merged into an appBucketSet alongside
	// selections/auth-ref checks that only carry ServiceID, not the config key.
	serviceBucketOverrides := make(map[uuid.UUID]store.Bucket, len(bucketOverrides))
	for serviceName, serviceDoc := range doc.Services {
		activation, ok := services[serviceName]
		serviceDoc = retainPlannedAppAuth(serviceDoc, previous.Services[activation.ServiceName])
		planningDoc.Services[serviceName] = serviceDoc
		resolvedServiceVersionID, resolvedVersionStr, err := validateSDKServiceSelection(serviceName, serviceDoc, activation, ok, allowedVersions)
		// Every service must resolve before a multi-service selection can become plan authority.
		if err != nil {
			return nil, nil, nil, nil, sdkConfigDocument{}, appBucketSet{}, err
		}
		serviceDoc.Version = resolvedVersionStr
		selections = append(selections, models.SDKSelection{
			ServiceID:        activation.ServiceID,
			ServiceVersionID: resolvedServiceVersionID,
			OperationNames:   serviceDoc.Operations,
			WebhookNames:     serviceDoc.Webhooks,
			SelectAll:        serviceDoc.SelectAll,
			WebhookSelectAll: serviceDoc.WebhooksSelectAll,
			AuthType:         appAuthType(serviceDoc.Auth),
			AuthName:         appAuthName(serviceDoc.Auth),
			ConnectScopes:    appConnectScopes(serviceDoc.Connect),
			Injections:       appInjections(serviceDoc.Injections),
		})
		// Applied state is keyed by Registry display name, while a hand-authored
		// config may use its stable slug. Compare through the resolved identity so
		// a second plan does not report every operation as newly added.
		summary = append(summary, sdkServiceSummary(activation.ServiceName, serviceDoc, previous.Services[activation.ServiceName].Operations))
		resolved = append(resolved, sdkResolvedService{
			ServiceID: activation.ServiceID, ServiceVersionID: resolvedServiceVersionID,
			Version: resolvedVersionStr, ServiceName: activation.ServiceName, PublicTarget: serviceName,
		})
		stateDoc.Services[activation.ServiceName] = serviceDoc
		// A service without its own override bucket resolves through the family default; only record an entry when one was declared.
		if override, hasOverride := bucketOverrides[serviceName]; hasOverride {
			serviceBucketOverrides[activation.ServiceID] = override
		}
	}
	// The local planner must distinguish generated targets from source-only auth metadata before the shared auth batch.
	if local, ok := registryClient.(*generationPlanningClient); ok {
		local.setGenerationTargets(resolved)
	}
	buckets := appBucketSet{Default: defaultBucket, Overrides: serviceBucketOverrides}
	// Auth, credentials, attachments, and exact membership share one final admission boundary.
	credentialSources, err := validateResolvedSDKSelections(ctx, configStore, s, registryClient, apiKey, planningDoc, previous, services, resolved, selections, buckets)
	if err != nil {
		return nil, nil, nil, nil, sdkConfigDocument{}, appBucketSet{}, err
	}

	pinAppAuthReview(&stateDoc, previous, resolved, selections, summary)
	return selections, summary, resolved, credentialSources, stateDoc, buckets, nil
}

// sdkSelectionValidator keeps app selection admission separate from Registry transport capabilities.
type sdkSelectionValidator interface {
	ValidateSDKSelections(context.Context, []models.SDKSelection) error
}

// validateResolvedSDKSelections admits exact local scope before it can cross the shared app publication boundary.
func validateResolvedSDKSelections(ctx context.Context, configStore store.ConfigRepository, s store.Store, registryClient sandbox.RegistryClient, apiKey string, doc, previous sdkConfigDocument, workspaceServices map[string]store.WorkspaceService, resolved []sdkResolvedService, selections []models.SDKSelection, buckets appBucketSet) ([]sdkResolvedService, error) {
	// Source-only services join the target auth batch without becoming app operation selections.
	sourceRequests, err := appAuthSourceContractSelections(doc, workspaceServices)
	if err != nil {
		return nil, err
	}
	// Auth decisions share one admitted snapshot batch across target and reusable source families.
	contracts, err := resolveAppAuthPoliciesWithSourceContracts(ctx, registryClient, apiKey, resolved, selections, sourceRequests)
	// Target auth resolution must succeed before a reference can pin its source family.
	if err != nil {
		return nil, err
	}
	// Omitted auth may use one complete bucket-backed choice; explicit selectors remain untouched.
	if err := resolveAvailableAppAuth(ctx, s, doc, previous, resolved, selections, contracts, buckets); err != nil {
		recordSDKAuthResolution(ctx, sdkAuthResolutionTelemetry{}, "invalid_selection")
		return nil, err
	}
	// Reference resolution pins source identity only after the target and source contracts share one batch.
	if err := resolveAppAuthReferences(doc, workspaceServices, resolved, selections, contracts, buckets); err != nil {
		return nil, err
	}
	credentialSources, err := resolvedCredentialSourceServices(sourceRequests, contracts)
	// Missing immutable source identity must fail before readiness or apply-time fencing can continue.
	if err != nil {
		return nil, err
	}
	// Credential values never enter immutable scope; the selected scheme is frozen while readiness remains mutable.
	// Inbound scope must retain the reviewed attachment coverage alongside outbound scope.
	if err := validateWebhookAttachmentCoverage(ctx, configStore, s, doc); err != nil {
		return nil, err
	}
	// Exact local membership is the final guard before returning the admitted credential-source fence.
	if err := validateLocalSDKSelections(ctx, registryClient, selections); err != nil {
		return nil, err
	}
	return credentialSources, nil
}

// validateLocalSDKSelections keeps exact SQL membership admission behind the required local validator capability.
func validateLocalSDKSelections(ctx context.Context, registryClient sandbox.RegistryClient, selections []models.SDKSelection) error {
	validator, ok := registryClient.(sdkSelectionValidator)
	// Missing local admission must fail closed rather than restoring a live Registry fallback.
	if !ok {
		return localPlanningUnavailableError()
	}
	// SQL membership validation cannot silently narrow a requested operation or webhook set.
	if err := validator.ValidateSDKSelections(ctx, selections); err != nil {
		return workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()}
	}
	return nil
}

// resolvedCredentialSourceServices projects metadata-only source contracts for apply-time membership and revision fencing.
func resolvedCredentialSourceServices(requests []sandbox.ServiceVersionExecutionAuthSelection, contracts map[string]sandbox.ServiceVersionExecutionAuthContract) ([]sdkResolvedService, error) {
	resolved := make([]sdkResolvedService, 0, len(requests))
	for _, request := range requests {
		contract, ok := contracts[executionAuthContractKey(request.ServiceID, request.Version, nil, false)]
		// A source admitted for auth must also carry one immutable version into the apply fence.
		if !ok || contract.ServiceVersionID == uuid.Nil {
			return nil, errors.New("credential source contract is missing immutable version identity")
		}
		resolved = append(resolved, sdkResolvedService{ServiceID: request.ServiceID, ServiceVersionID: contract.ServiceVersionID, Version: request.Version})
	}
	return resolved, nil
}

// canonicalAppDocument removes presentation-only ordering differences
// before an app is resolved, hashed, or persisted as immutable state.
func canonicalAppDocument(doc sdkConfigDocument) sdkConfigDocument {
	canonical := doc
	canonical.APIVersion = strings.TrimSpace(doc.APIVersion)
	canonical.Kind = strings.TrimSpace(doc.Kind)
	canonical.Name = strings.TrimSpace(doc.Name)
	canonical.Version = strings.TrimSpace(doc.Version)
	canonical.Description = strings.TrimSpace(doc.Description)
	canonical.Language = strings.TrimSpace(doc.Language)
	// Normalize optional Unified App syntax to the older immutable runtime identity.
	if canonical.Kind == store.AppKindUnifiedApp.String() {
		canonical.Language = "typescript"
		generate := false
		canonical.Generate = &generate
	}
	canonical.Bucket = strings.TrimSpace(doc.Bucket)
	canonical.BundleDigest = doc.BundleDigest
	canonical.Source = doc.Source
	canonical.WebhookAttachment = strings.TrimSpace(doc.WebhookAttachment)
	canonical.Services = make(map[string]sdkConfigServiceDoc, len(doc.Services))
	for name, service := range doc.Services {
		service.Version = strings.TrimSpace(service.Version)
		service.Operations = sortedUniqueStrings(service.Operations)
		service.Webhooks = sortedUniqueStrings(service.Webhooks)
		service.MCP = canonicalImportedMCPSelection(service.MCP)
		service.Bucket = strings.TrimSpace(service.Bucket)
		if service.Auth != nil {
			auth := *service.Auth
			auth.Type = strings.ToLower(strings.TrimSpace(auth.Type))
			auth.Name = strings.TrimSpace(auth.Name)
			service.Auth = &auth
		}
		if service.Connect != nil {
			connect := *service.Connect
			connect.Scopes = sortedUniqueStrings(connect.Scopes)
			service.Connect = &connect
		}
		service.Injections = canonicalAppInjections(service.Injections)
		canonical.Services[strings.TrimSpace(name)] = service
	}
	return canonical
}

// canonicalAppInjections gives server-variable bindings deterministic mode and
// casing while preserving order for existing request-transport injections.
func canonicalAppInjections(injections []InjectionConfig) []InjectionConfig {
	canonical := append([]InjectionConfig(nil), injections...)
	// Order remains meaningful for legacy transport targets, so normalization
	// changes fields in place instead of sorting the slice.
	for index := range canonical {
		// Existing transport targets remain byte-for-byte unchanged because their
		// names and values may be case- or whitespace-sensitive.
		if !strings.EqualFold(strings.TrimSpace(canonical[index].Location), appServerVariableLocation) {
			continue
		}
		canonical[index].Location = strings.ToLower(strings.TrimSpace(canonical[index].Location))
		canonical[index].Name = strings.TrimSpace(canonical[index].Name)
		canonical[index].Value = strings.TrimSpace(canonical[index].Value)
		canonical[index].Mode = strings.ToLower(strings.TrimSpace(canonical[index].Mode))
		// A server variable is app-owned routing input, so omission means the same
		// forced binding documented for this target rather than no action.
		if canonical[index].Mode == "" {
			canonical[index].Mode = "force"
		}
	}
	return canonical
}

// canonicalAppState serializes the canonical desired state so identity
// comparisons ignore YAML/JSON ordering and harmless whitespace changes.
func canonicalAppState(doc sdkConfigDocument) ([]byte, error) {
	return json.Marshal(canonicalAppDocument(doc))
}

// appAuthType normalizes only the public type selector; exact scheme
// resolution remains Registry-owned.
func appAuthType(auth *sdkAppAuthDoc) string {
	if auth == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(auth.Type))
}

// appAuthName preserves an explicit scheme name for same-type
// disambiguation without treating it as credential material.
func appAuthName(auth *sdkAppAuthDoc) string {
	if auth == nil {
		return ""
	}
	return strings.TrimSpace(auth.Name)
}

// appConnectScopes canonicalizes the consent ceiling so source order and
// duplicate values cannot alter app identity at runtime.
func appConnectScopes(connect *sdkAppConnectDoc) []string {
	if connect == nil {
		return nil
	}
	return sortedUniqueStrings(connect.Scopes)
}

type sdkExecutionAuthContractFetcher interface {
	FetchServiceVersionExecutionAuthContracts(context.Context, []sandbox.ServiceVersionExecutionAuthSelection, string) ([]sandbox.ServiceVersionExecutionAuthContract, error)
}

var errInvalidServiceAuthContract = errors.New("invalid service auth contract")

type sdkAuthResolutionTelemetry struct {
	anonymousOnly int
	securedOnly   int
	mixed         int
	webhookOnly   int
	explicit      int
	inferred      int
	none          int
	required      int
	multiScheme   int
}

// resolveAppAuthPolicies turns human-facing auth selectors into the
// exact Registry scheme used at dispatch. Doing this once during planning
// keeps agents and SDK consumers from guessing provider-specific auth names.
func resolveAppAuthPolicies(ctx context.Context, registryClient sandbox.RegistryClient, apiKey string, services []sdkResolvedService, selections []models.SDKSelection) error {
	_, err := resolveAppAuthPoliciesWithContracts(ctx, registryClient, apiKey, services, selections)
	return err
}

// resolveAppAuthPoliciesWithContracts returns the admitted batch so app auth references never trigger a second Registry read.
func resolveAppAuthPoliciesWithContracts(ctx context.Context, registryClient sandbox.RegistryClient, apiKey string, services []sdkResolvedService, selections []models.SDKSelection) (map[string]sandbox.ServiceVersionExecutionAuthContract, error) {
	return resolveAppAuthPoliciesWithSourceContracts(ctx, registryClient, apiKey, services, selections, nil)
}

// resolveAppAuthPoliciesWithSourceContracts admits selected targets and credential-only sources in one local snapshot batch.
func resolveAppAuthPoliciesWithSourceContracts(ctx context.Context, registryClient sandbox.RegistryClient, apiKey string, services []sdkResolvedService, selections []models.SDKSelection, sourceRequests []sandbox.ServiceVersionExecutionAuthSelection) (map[string]sandbox.ServiceVersionExecutionAuthContract, error) {
	// An authored App without provider selections has no external auth authority to resolve.
	if len(services) == 0 && len(selections) == 0 && len(sourceRequests) == 0 {
		recordSDKAuthResolution(ctx, sdkAuthResolutionTelemetry{}, "success")
		return map[string]sandbox.ServiceVersionExecutionAuthContract{}, nil
	}
	fetcher, ok := registryClient.(sdkExecutionAuthContractFetcher)
	// Missing contract support cannot establish authority for secured selections.
	if !ok {
		err := validateNoExecutionAuthContract(selections)
		outcome := "success"
		// Keep the existing bounded telemetry classification independent of display labels.
		if err != nil {
			outcome = "unavailable"
		}
		recordSDKAuthResolution(ctx, unavailableAuthTelemetry(selections), outcome)
		return nil, err
	}
	requests, err := sdkExecutionAuthContractSelections(services, selections)
	// Parallel selection metadata must agree before per-service labels are reused.
	if err != nil {
		return nil, err
	}
	allRequests := append(append([]sandbox.ServiceVersionExecutionAuthSelection(nil), requests...), sourceRequests...)
	contracts, err := fetcher.FetchServiceVersionExecutionAuthContracts(ctx, allRequests, apiKey)
	// Dependency errors must never forward raw Registry messages or credentials.
	if err != nil {
		recordSDKAuthResolution(ctx, sdkAuthResolutionTelemetry{}, "contract_error")
		return nil, generationPinPlanError(err, workspaceConfigHTTPError{status: http.StatusBadRequest, message: "failed to resolve service auth policies"})
	}
	bySelection := make(map[string]sandbox.ServiceVersionExecutionAuthContract, len(contracts))
	// Index the existing batch without introducing per-service metadata lookups.
	for _, contract := range contracts {
		bySelection[executionAuthContractKey(contract.ServiceID, contract.Version, contract.OperationNames, contract.SelectAll)] = contract
	}
	// Fail the entire plan when any selected operation lacks its admitted auth contract.
	if err := applySelectionAuthContracts(ctx, services, selections, requests, bySelection); err != nil {
		return nil, err
	}
	return bySelection, nil
}

// applySelectionAuthContracts validates the single fetched batch and records bounded auth outcomes.
func applySelectionAuthContracts(ctx context.Context, services []sdkResolvedService, selections []models.SDKSelection, requests []sandbox.ServiceVersionExecutionAuthSelection, bySelection map[string]sandbox.ServiceVersionExecutionAuthContract) error {
	telemetry := sdkAuthResolutionTelemetry{}
	// Every selected service retains its own already-resolved display context.
	for index := range selections {
		contract, exists := bySelection[executionAuthContractKey(requests[index].ServiceID, requests[index].Version, requests[index].OperationNames, requests[index].SelectAll)]
		// A missing contract remains a rejected selection, now with an actionable label.
		if !exists {
			recordSDKAuthResolution(ctx, telemetry, "invalid_selection")
			httpErr, _ := appAuthPolicyPlanError(appServiceValidationError{serviceID: selections[index].ServiceID, reason: "version auth contract was not found"}, services[index])
			return httpErr
		}
		// Operation validation shares the same safe service-label projection as auth failures.
		if err := validateSelectedOperations(requests[index], contract.Operations); err != nil {
			recordSDKAuthResolution(ctx, telemetry, "invalid_selection")
			httpErr, _ := appAuthPolicyPlanError(err, services[index])
			return httpErr
		}
		// Auth-policy failures retain whether the caller selection or provider contract caused the rejection.
		if err := resolveSelectionAuthPolicy(&selections[index], contract, &telemetry); err != nil {
			httpErr, outcome := appAuthPolicyPlanError(err, services[index])
			recordSDKAuthResolution(ctx, telemetry, outcome)
			return httpErr
		}
	}
	recordSDKAuthResolution(ctx, telemetry, "success")
	return nil
}

// appAuthSourceContractSelections builds deduplicated source-only reads from the already-batched workspace resolver.
func appAuthSourceContractSelections(doc sdkConfigDocument, workspaceServices map[string]store.WorkspaceService) ([]sandbox.ServiceVersionExecutionAuthSelection, error) {
	requests := make([]sandbox.ServiceVersionExecutionAuthSelection, 0)
	seen := make(map[string]struct{})
	for _, service := range doc.Services {
		// Direct target credentials require no source contract beyond the ordinary target auth batch.
		if service.Auth == nil || strings.TrimSpace(service.Auth.Ref) == "" {
			continue
		}
		ref, err := parseAppAuthReference(service.Auth.Ref)
		if err != nil {
			return nil, err
		}
		// A Fused Managed App reference has no local source contract to read;
		// the broker owns that registration, so only the target batch applies.
		if ref.Managed {
			continue
		}
		source, ok := workspaceServices[ref.ServiceKey]
		// References cannot float to Registry services that are not enabled locally.
		if !ok || source.ServiceID == uuid.Nil || strings.TrimSpace(source.Version) == "" {
			return nil, fmt.Errorf("source service %q has no enabled version in the workspace", ref.ServiceKey)
		}
		key := source.ServiceID.String() + "\x00" + source.Version
		// Several targets may reuse one registration without multiplying snapshot reads.
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		requests = append(requests, sandbox.ServiceVersionExecutionAuthSelection{ServiceID: source.ServiceID, Version: source.Version})
	}
	return requests, nil
}

// resolveAppAuthReferences pins enabled, contract-verified source identity without adding source operations to app capability.
func resolveAppAuthReferences(doc sdkConfigDocument, workspaceServices map[string]store.WorkspaceService, services []sdkResolvedService, selections []models.SDKSelection, contracts map[string]sandbox.ServiceVersionExecutionAuthContract, buckets appBucketSet) error {
	serviceIndexes := appResolvedServiceIndexes(services)
	for targetKey, serviceDoc := range doc.Services {
		// Services without a reference retain direct lookup under their own selected scheme.
		if serviceDoc.Auth == nil || strings.TrimSpace(serviceDoc.Auth.Ref) == "" {
			continue
		}
		index, ok := serviceIndexes[targetKey]
		// Resolution and selection arrays must retain the same service identity established earlier in planning.
		if !ok || index >= len(selections) {
			return errors.New("app auth reference target is unavailable")
		}
		if err := resolveAppAuthReferenceSelection(&selections[index], serviceDoc.Auth, workspaceServices, contracts, buckets); err != nil {
			return fmt.Errorf("service %s auth ref: %w", targetKey, err)
		}
	}
	return nil
}

// appResolvedServiceIndexes maps both authored and resolved labels without another Registry lookup.
func appResolvedServiceIndexes(services []sdkResolvedService) map[string]int {
	indexes := make(map[string]int, len(services)*2)
	for index, service := range services {
		indexes[service.PublicTarget] = index
		// Applied state uses Registry display names, so either stable label must resolve to the same immutable service.
		indexes[service.ServiceName] = index
	}
	return indexes
}

// resolveAppAuthReferenceSelection validates one target/source pair and writes only credential-routing metadata.
func resolveAppAuthReferenceSelection(selection *models.SDKSelection, auth *sdkAppAuthDoc, workspaceServices map[string]store.WorkspaceService, contracts map[string]sandbox.ServiceVersionExecutionAuthContract, buckets appBucketSet) error {
	parsed, err := parseAppAuthReference(auth.Ref)
	if err != nil {
		return err
	}
	// Policy resolution must have selected the exact OAuth/OIDC target authored by the app.
	if selection.AuthType != strings.ToLower(strings.TrimSpace(auth.Type)) || selection.AuthName != strings.TrimSpace(auth.Name) || !selectionRequiresAuth(*selection, selection.AuthType, selection.AuthName) {
		return errors.New("target auth scheme is not required by the selected operations")
	}
	// A Fused Managed App reference routes through the broker and carries no
	// local bucket pair, version, or contract snapshot to validate. The source
	// service key still resolves to a local identity so the broker lookup is
	// one exact (service, authName), and the scheme must match the target.
	if parsed.Managed {
		source, ok := workspaceServices[parsed.ServiceKey]
		if !ok || source.ServiceID == uuid.Nil {
			return fmt.Errorf("managed auth source service %q is not enabled in the workspace", parsed.ServiceKey)
		}
		if parsed.AuthName != selection.AuthName {
			return fmt.Errorf("managed auth reference scheme %q does not match target %q", parsed.AuthName, selection.AuthName)
		}
		selection.CredentialSourceServiceID = source.ServiceID
		selection.CredentialSourceAuthType = selection.AuthType
		selection.CredentialSourceAuthName = parsed.AuthName
		selection.ManagedAuth = true
		selection.AuthRef = "${fused.bucket.auth." + parsed.ServiceKey + "." + parsed.AuthName + "}"
		return nil
	}
	source, ok := workspaceServices[parsed.ServiceKey]
	// The source must be enabled locally, but selecting its operations would grant unrelated app capability.
	if !ok {
		return fmt.Errorf("source service %q is not enabled in the workspace", parsed.ServiceKey)
	}
	sourceContract, ok := contracts[executionAuthContractKey(source.ServiceID, source.Version, nil, false)]
	// A missing exact snapshot must not be interpreted as an auth family with no credentials.
	if !ok {
		return fmt.Errorf("source service %q auth contract was not found", parsed.ServiceKey)
	}
	if !appAuthContractContainsSource(sourceContract.AuthConfigs, selection.AuthType, parsed.AuthName) {
		return fmt.Errorf("source service %q does not declare compatible auth scheme %q", parsed.ServiceKey, parsed.AuthName)
	}
	// A self-reference adds no routing identity and would obscure the direct credential contract.
	if source.ServiceID == selection.ServiceID && parsed.AuthName == selection.AuthName {
		return errors.New("a credential cannot reference itself")
	}
	// auth.ref stays same-bucket-only: rebasing a target's credential onto a
	// source resolved to a different bucket would silently execute using
	// secrets stored under an unrelated bucket at runtime, so planning
	// rejects the cross-bucket reference outright instead of accepting it.
	if buckets.forService(source.ServiceID).ID != buckets.forService(selection.ServiceID).ID {
		return errors.New("credential reference source is in a different bucket than the target service")
	}
	selection.CredentialSourceServiceID = source.ServiceID
	selection.CredentialSourceAuthType = selection.AuthType
	selection.CredentialSourceAuthName = parsed.AuthName
	selection.AuthRef = "${bucket.auth." + parsed.ServiceKey + "." + parsed.AuthName + "}"
	return nil
}

// appAuthContractContainsSource requires the exact named OAuth/OIDC family from the pinned source snapshot.
func appAuthContractContainsSource(auths fusedobject.AuthConfigs, targetType, sourceName string) bool {
	for _, auth := range auths {
		// Exact names prevent provider metadata order or a later sibling scheme from changing registration identity.
		if strings.TrimSpace(auth.Name) == strings.TrimSpace(sourceName) && canonicalConnectAuthType(auth.Type) == canonicalConnectAuthType(targetType) {
			return true
		}
	}
	return false
}

// selectionRequiresAuth proves the reference targets one persisted AND-member rather than an unused preference.
func selectionRequiresAuth(selection models.SDKSelection, authType, authName string) bool {
	for _, required := range selection.RequiredAuth {
		// Exact family and scheme identity must both match the policy result.
		if canonicalWorkspaceStaticAuthType(required.AuthType) == canonicalWorkspaceStaticAuthType(authType) && strings.TrimSpace(required.AuthName) == strings.TrimSpace(authName) {
			return true
		}
	}
	return false
}

// appAuthPolicyPlanError preserves failure classification while giving typed
// selection errors the safe service labels already resolved for this plan.
func appAuthPolicyPlanError(err error, service sdkResolvedService) (workspaceConfigHTTPError, string) {
	// Contract defects require provider correction and must never be presented as missing bucket credentials.
	if errors.Is(err, errInvalidServiceAuthContract) {
		return workspaceConfigHTTPError{
			status:      http.StatusBadRequest,
			code:        "invalid_service_auth_contract",
			message:     "The selected service has an invalid authentication contract.",
			category:    "validation",
			remediation: "Correct or reimport the service contract before creating the plan.",
		}, "invalid_contract"
	}
	var selectionErr appServiceValidationError
	// Only typed selection errors can be relabelled; never parse or rewrite arbitrary error text.
	if errors.As(err, &selectionErr) {
		return selectionErr.httpError(service), "invalid_selection"
	}
	return workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()}, "invalid_selection"
}

func unavailableAuthTelemetry(selections []models.SDKSelection) sdkAuthResolutionTelemetry {
	telemetry := sdkAuthResolutionTelemetry{}
	for _, selection := range selections {
		if !selection.SelectAll && len(selection.OperationNames) == 0 {
			telemetry.webhookOnly++
			telemetry.none++
		}
	}
	return telemetry
}

func validateNoExecutionAuthContract(selections []models.SDKSelection) error {
	for _, selection := range selections {
		if selection.SelectAll || len(selection.OperationNames) > 0 || selection.AuthType != "" || selection.AuthName != "" || len(selection.ConnectScopes) > 0 || len(selection.RequiredAuth) > 0 {
			return workspaceConfigHTTPError{status: http.StatusBadRequest, message: "registry auth policy resolution is unavailable"}
		}
	}
	return nil
}

func sdkExecutionAuthContractSelections(services []sdkResolvedService, selections []models.SDKSelection) ([]sandbox.ServiceVersionExecutionAuthSelection, error) {
	if len(services) != len(selections) {
		return nil, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "resolved service selection mismatch"}
	}
	out := make([]sandbox.ServiceVersionExecutionAuthSelection, len(selections))
	for index, selection := range selections {
		out[index] = sandbox.ServiceVersionExecutionAuthSelection{
			ServiceID: selection.ServiceID, Version: services[index].Version,
			OperationNames: selection.OperationNames, SelectAll: selection.SelectAll,
		}
	}
	return out, nil
}

func executionAuthContractKey(serviceID uuid.UUID, version string, operationNames []string, selectAll bool) string {
	return serviceID.String() + "\x00" + version + "\x00" + strings.Join(sortedUniqueStrings(operationNames), "\x00") + fmt.Sprintf("\x00%t", selectAll)
}

// validateSelectedOperations retains typed service identity so the public plan
// boundary can name the configured service without changing operation checks.
func validateSelectedOperations(selection sandbox.ServiceVersionExecutionAuthSelection, operations []sandbox.OperationSecuritySummary) error {
	// Select-all has no individual requested names to reconcile.
	if selection.SelectAll {
		return nil
	}
	returned := make(map[string]struct{}, len(operations))
	// The fetched contract remains authoritative for selected operation membership.
	for _, operation := range operations {
		returned[operation.Name] = struct{}{}
	}
	// Fail on the first absent operation without weakening the selection contract.
	for _, name := range selection.OperationNames {
		// Preserve the operation label separately from the service's opaque identity.
		if _, exists := returned[name]; !exists {
			return appServiceValidationError{serviceID: selection.ServiceID, reason: fmt.Sprintf("selected operation %q was not found", name)}
		}
	}
	return nil
}

// resolveSelectionAuthPolicy pins a scheme only when at least one selected
// operation cannot run anonymously. This keeps webhook-only and anonymous SDK
// plans independent from provider credential readiness.
func resolveSelectionAuthPolicy(selection *models.SDKSelection, contract sandbox.ServiceVersionExecutionAuthContract, telemetry *sdkAuthResolutionTelemetry) error {
	secured := securedOperationSummaries(contract.Operations)
	recordSelectionSecurityShape(telemetry, *selection, len(contract.Operations), len(secured))
	if len(secured) == 0 {
		selection.AuthType, selection.AuthName, selection.ConnectScopes, selection.RequiredAuth = "", "", nil, nil
		telemetry.none++
		return nil
	}
	preferred, explicit, err := preferredAppAuth(*selection, contract.AuthConfigs, secured)
	if err != nil {
		return err
	}
	alternatives, err := selectOperationAuthAlternatives(selection.ServiceID, secured, preferred)
	if err != nil {
		return err
	}
	required, err := requiredSDKAuth(contract.AuthConfigs, alternatives)
	// Only definition/requirement defects reach this branch, so classify them as provider-contract failures.
	if err != nil {
		return fmt.Errorf("%w for service %s: %v", errInvalidServiceAuthContract, selection.ServiceID, err)
	}
	selection.RequiredAuth = required
	telemetry.required += len(required)
	if len(required) > 1 {
		telemetry.multiScheme++
	}
	selected := preferred
	if selected == nil {
		selected = commonAlternativeAuth(contract.AuthConfigs, alternatives)
	}
	selection.AuthType, selection.AuthName = "", ""
	if selected != nil {
		selection.AuthType = sandbox.CanonicalFusedAuthType(*selected)
		selection.AuthName = sandbox.AuthCredentialName(*selected)
	}
	if explicit {
		telemetry.explicit++
	} else {
		telemetry.inferred++
	}
	if selected == nil {
		return nil
	}
	return validateAppScopes(selection, declaredOAuth2Scopes(*selected))
}

// preferredAppAuth preserves provider compatibility rules while returning typed
// selection failures that can be labelled at the shared SDK/MCP plan boundary.
func preferredAppAuth(selection models.SDKSelection, auths fusedobject.AuthConfigs, operations []sandbox.OperationSecuritySummary) (*fusedobject.AuthConfig, bool, error) {
	explicit := selection.AuthType != "" || selection.AuthName != ""
	// Without an explicit preference, each operation keeps provider-declared auth ordering.
	if !explicit && len(selection.ConnectScopes) == 0 {
		return nil, false, nil
	}
	matches := compatibleAppAuths(auths, operations, selection.AuthType, selection.AuthName)
	scopeMatches := appAuthsAcceptingScopes(matches, selection.ConnectScopes)
	// A compatible scheme with an invalid scope deserves the more precise scope failure.
	if len(scopeMatches) == 0 && len(matches) > 0 && len(selection.ConnectScopes) > 0 {
		candidate := selection
		candidate.AuthType = sandbox.CanonicalFusedAuthType(matches[0])
		candidate.AuthName = sandbox.AuthCredentialName(matches[0])
		return nil, explicit, validateAppScopes(&candidate, declaredOAuth2Scopes(matches[0]))
	}
	// An explicit selector must remain compatible with every secured operation.
	if len(scopeMatches) == 0 {
		return nil, explicit, incompatibleAppAuthError(selection, auths, operations)
	}
	// Multiple matches need caller disambiguation, not an arbitrary default.
	if explicit && len(scopeMatches) > 1 {
		return nil, true, appServiceValidationError{serviceID: selection.ServiceID, reason: "auth selection is ambiguous; set auth.name"}
	}
	selected := scopeMatches[0]
	return &selected, explicit, nil
}

// selectOperationAuthAlternatives retains the service identity when an operation
// cannot satisfy the preferred scheme, without altering provider alternatives.
func selectOperationAuthAlternatives(serviceID uuid.UUID, operations []sandbox.OperationSecuritySummary, preferred *fusedobject.AuthConfig) ([]authrouting.Alternative, error) {
	selected := make([]authrouting.Alternative, 0, len(operations))
	preferredName := ""
	// Omitted preference preserves provider ordering rather than inventing a scheme.
	if preferred != nil {
		preferredName = preferred.Name
	}
	// Every secured operation must admit the selected auth branch.
	for _, operation := range operations {
		alternative, ok := firstOperationAuthAlternative(operation.SecurityRequirements, preferredName)
		// A typed failure lets the plan boundary add the correct human service label.
		if !ok {
			return nil, appServiceValidationError{serviceID: serviceID, reason: fmt.Sprintf("auth selection cannot satisfy operation %q", operation.Name)}
		}
		selected = append(selected, alternative)
	}
	return selected, nil
}

func firstOperationAuthAlternative(requirements authrouting.Requirements, preferredName string) (authrouting.Alternative, bool) {
	for _, alternative := range requirements {
		if len(alternative.Schemes) == 0 {
			continue
		}
		if preferredName == "" || alternativeContainsAuth(alternative, preferredName) {
			return alternative, true
		}
	}
	return authrouting.Alternative{}, false
}

func alternativeContainsAuth(alternative authrouting.Alternative, authName string) bool {
	for _, requirement := range alternative.Schemes {
		if requirement.Scheme == authName {
			return true
		}
	}
	return false
}

func requiredSDKAuth(auths fusedobject.AuthConfigs, alternatives []authrouting.Alternative) ([]models.SDKRequiredAuth, error) {
	definitions, err := sdkAuthDefinitions(auths)
	if err != nil {
		return nil, err
	}
	required := make(map[string]models.SDKRequiredAuth)
	for _, alternative := range alternatives {
		for _, requirement := range alternative.Schemes {
			auth, exists := definitions[requirement.Scheme]
			if !exists {
				return nil, fmt.Errorf("unknown auth scheme %q", requirement.Scheme)
			}
			required[auth.Name] = sdkRequiredAuth(auth)
		}
	}
	return sortedRequiredSDKAuth(required), nil
}

// sdkAuthDefinitions resolves named provider schemes and normalizes Basic defaults before requirements are persisted.
func sdkAuthDefinitions(auths fusedobject.AuthConfigs) (map[string]fusedobject.AuthConfig, error) {
	definitions := make(map[string]fusedobject.AuthConfig, len(auths))
	for _, auth := range auths {
		// Unique names are required because operation security requirements refer to schemes by exact name.
		if auth.Name == "" || definitions[auth.Name].Name != "" {
			return nil, errors.New("auth definitions require unique names")
		}
		// Basic contracts normalize omission once so persisted requirements expose the effective credential shape.
		if sandbox.CanonicalFusedAuthType(auth) == "basic" {
			mode, valid := authrouting.EffectiveBasicPasswordMode(auth.BasicPasswordMode)
			// Unknown explicit modes indicate a malformed provider contract rather than a missing user credential.
			if !valid {
				return nil, fmt.Errorf("auth definition %q has invalid basic password mode", auth.Name)
			}
			auth.BasicPasswordMode = mode
		}
		definitions[auth.Name] = auth
	}
	return definitions, nil
}

func sdkRequiredAuth(auth fusedobject.AuthConfig) models.SDKRequiredAuth {
	return models.SDKRequiredAuth{
		AuthType: sandbox.CanonicalFusedAuthType(auth), AuthName: sandbox.AuthCredentialName(auth),
		BasicPasswordMode: auth.BasicPasswordMode,
	}
}

func sortedRequiredSDKAuth(required map[string]models.SDKRequiredAuth) []models.SDKRequiredAuth {
	result := make([]models.SDKRequiredAuth, 0, len(required))
	for _, auth := range required {
		result = append(result, auth)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].AuthName == result[j].AuthName {
			return result[i].AuthType < result[j].AuthType
		}
		return result[i].AuthName < result[j].AuthName
	})
	return result
}

func commonAlternativeAuth(auths fusedobject.AuthConfigs, alternatives []authrouting.Alternative) *fusedobject.AuthConfig {
	if len(alternatives) == 0 {
		return nil
	}
	definitions, err := sdkAuthDefinitions(auths)
	if err != nil {
		return nil
	}
	for _, requirement := range alternatives[0].Schemes {
		if authAppearsInEveryAlternative(requirement.Scheme, alternatives) {
			auth := definitions[requirement.Scheme]
			return &auth
		}
	}
	return nil
}

func authAppearsInEveryAlternative(authName string, alternatives []authrouting.Alternative) bool {
	for _, alternative := range alternatives {
		if !alternativeContainsAuth(alternative, authName) {
			return false
		}
	}
	return true
}

func appAuthsAcceptingScopes(auths fusedobject.AuthConfigs, scopes []string) fusedobject.AuthConfigs {
	if len(scopes) == 0 {
		return auths
	}
	matches := make(fusedobject.AuthConfigs, 0, len(auths))
	for _, auth := range auths {
		authType := sandbox.CanonicalFusedAuthType(auth)
		if (authType == "oauth" || authType == "oidc") && scopesAllowed(scopes, declaredOAuth2Scopes(auth)) {
			matches = append(matches, auth)
		}
	}
	return matches
}

func declaredOAuth2Scopes(auth fusedobject.AuthConfig) []string {
	values := make(map[string]struct{})
	for _, flow := range auth.OAuth2Flows {
		for scope := range flow.Scopes {
			values[scope] = struct{}{}
		}
	}
	result := make([]string, 0, len(values))
	for scope := range values {
		result = append(result, scope)
	}
	sort.Strings(result)
	return result
}

func scopesAllowed(requested, allowed []string) bool {
	allowedSet := stringSet(allowed)
	for _, scope := range requested {
		if !allowedSet[scope] {
			return false
		}
	}
	return true
}

func securedOperationSummaries(operations []sandbox.OperationSecuritySummary) []sandbox.OperationSecuritySummary {
	secured := make([]sandbox.OperationSecuritySummary, 0, len(operations))
	for _, operation := range operations {
		if !operationPermitsAnonymous(operation) {
			secured = append(secured, operation)
		}
	}
	return secured
}

func operationPermitsAnonymous(operation sandbox.OperationSecuritySummary) bool {
	for _, alternative := range operation.SecurityRequirements {
		if len(alternative.Schemes) == 0 {
			return true
		}
	}
	return false
}

func compatibleAppAuths(auths fusedobject.AuthConfigs, operations []sandbox.OperationSecuritySummary, authType, authName string) fusedobject.AuthConfigs {
	candidates := append(fusedobject.AuthConfigs(nil), auths...)
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Name == candidates[j].Name {
			return sandbox.CanonicalFusedAuthType(candidates[i]) < sandbox.CanonicalFusedAuthType(candidates[j])
		}
		return candidates[i].Name < candidates[j].Name
	})
	matches := make(fusedobject.AuthConfigs, 0, len(candidates))
	for _, auth := range candidates {
		if authName != "" && auth.Name != authName {
			continue
		}
		if authType != "" && sandbox.CanonicalFusedAuthType(auth) != authType {
			continue
		}
		if authSupportsEveryOperation(auth, operations) {
			matches = append(matches, auth)
		}
	}
	return matches
}

func authSupportsEveryOperation(auth fusedobject.AuthConfig, operations []sandbox.OperationSecuritySummary) bool {
	for _, operation := range operations {
		if !operationSupportsAuth(operation, auth.Name) {
			return false
		}
	}
	return true
}

func operationSupportsAuth(operation sandbox.OperationSecuritySummary, authName string) bool {
	for _, alternative := range operation.SecurityRequirements {
		for _, requirement := range alternative.Schemes {
			if requirement.Scheme == authName {
				return true
			}
		}
	}
	return false
}

func recordSelectionSecurityShape(telemetry *sdkAuthResolutionTelemetry, selection models.SDKSelection, operationCount, securedCount int) {
	if !selection.SelectAll && len(selection.OperationNames) == 0 {
		telemetry.webhookOnly++
		return
	}
	if securedCount == 0 {
		telemetry.anonymousOnly++
		return
	}
	if securedCount == operationCount {
		telemetry.securedOnly++
		return
	}
	telemetry.mixed++
}

func recordSDKAuthResolution(ctx context.Context, telemetry sdkAuthResolutionTelemetry, outcome string) {
	trace.SpanFromContext(ctx).SetAttributes(
		attribute.Int("sdk.auth.anonymous_only_count", telemetry.anonymousOnly),
		attribute.Int("sdk.auth.secured_only_count", telemetry.securedOnly),
		attribute.Int("sdk.auth.mixed_count", telemetry.mixed),
		attribute.Int("sdk.auth.webhook_only_count", telemetry.webhookOnly),
		attribute.Int("sdk.auth.explicit_count", telemetry.explicit),
		attribute.Int("sdk.auth.inferred_count", telemetry.inferred),
		attribute.Int("sdk.auth.none_count", telemetry.none),
		attribute.Int("sdk.auth.required_scheme_count", telemetry.required),
		attribute.Int("sdk.auth.multi_scheme_selection_count", telemetry.multiScheme),
		attribute.String("sdk.auth.decision_source", authDecisionSource(telemetry)),
		attribute.String("sdk.auth.decision_outcome", outcome),
	)
}

func authDecisionSource(telemetry sdkAuthResolutionTelemetry) string {
	if telemetry.explicit > 0 && telemetry.inferred > 0 {
		return "mixed"
	}
	if telemetry.explicit > 0 {
		return "explicit"
	}
	if telemetry.inferred > 0 {
		return "inferred"
	}
	return "none"
}

// validateAppScopes lets an app narrow OAuth/OIDC permissions while
// preventing config from requesting scopes absent from the provider contract.
func validateAppScopes(selection *models.SDKSelection, allowed []string) error {
	// Empty scope selections impose no additional OAuth consent ceiling.
	if len(selection.ConnectScopes) == 0 {
		return nil
	}
	// Static auth cannot satisfy connected-user consent requirements.
	if selection.AuthType != "oauth" && selection.AuthType != "oidc" {
		return appServiceValidationError{serviceID: selection.ServiceID, reason: "connect scopes require oauth or oidc auth"}
	}
	allowedSet := stringSet(allowed)
	// Every requested scope must be declared by the provider contract.
	for _, scope := range selection.ConnectScopes {
		// Keep the rejection intact while allowing public error projection to name the service.
		if !allowedSet[scope] {
			return appServiceValidationError{serviceID: selection.ServiceID, reason: fmt.Sprintf("connect scope %q is not provider-approved", scope)}
		}
	}
	return nil
}

// sortedUniqueStrings produces deterministic policy data for plans, hashes,
// generated types, and consent URLs.
func sortedUniqueStrings(values []string) []string {
	set := map[string]bool{}
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			set[trimmed] = true
		}
	}
	out := make([]string, 0, len(set))
	for value := range set {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

// sdkReferencedServiceIDs collects the activated service IDs an SDK config
// actually names, so callers can fetch allowed versions for exactly that set
// in one batched call. Services the config names but that aren't activated
// are skipped here -- validateSDKServiceSelection's own "not allowed in this
// workspace" check reports those, so there's no version list to fetch for
// them anyway.
func sdkReferencedServiceIDs(doc sdkConfigDocument, services map[string]store.WorkspaceService) []uuid.UUID {
	ids := make([]uuid.UUID, 0, len(doc.Services))
	for serviceName := range doc.Services {
		if activation, ok := services[serviceName]; ok {
			ids = append(ids, activation.ServiceID)
		}
	}
	return ids
}

func collectSDKPlanNotifications(
	ctx context.Context,
	configStore store.ConfigRepository,
	registryClient sandbox.RegistryClient,
	call sdkPlanCall,
	services []sdkResolvedService,
) notificationInbox {
	serviceVersions := sdkServiceVersionMap(services)
	inbox := notificationInbox{}
	notifications, err := configStore.ListWorkspaceNotifications(ctx, store.WorkspaceNotificationStatusPending)
	if err != nil {
		inbox.Warnings = append(inbox.Warnings, "engine_notifications_unavailable")
	} else {
		inbox.Items = append(inbox.Items, filterSDKEngineNotifications(notifications, call.request.ConfigKey)...)
	}
	if registryClient == nil {
		return inbox
	}
	if !entitlement.LiveEntitlement.Load().DriftMonitoringEnabled {
		return inbox
	}
	// One batched Registry call for every service this SDK config
	// references, instead of one FetchDriftSnapshots call per service.
	snapshots, err := registryClient.FetchDriftSnapshotsForServices(ctx, sortedUUIDKeys(serviceVersions), call.apiKey)
	if err != nil {
		slog.WarnContext(ctx, "failed to fetch sdk drift snapshots", slog.Any("error", err))
		inbox.Warnings = append(inbox.Warnings, "registry_notifications_unavailable")
		return inbox
	}
	for _, snapshot := range snapshots {
		inbox.Items = append(inbox.Items, registryDriftInboxItem(snapshot))
	}
	return inbox
}

func sdkServiceVersionMap(services []sdkResolvedService) map[uuid.UUID]string {
	out := make(map[uuid.UUID]string, len(services))
	for _, service := range services {
		out[service.ServiceID] = service.Version
	}
	return out
}

func filterSDKEngineNotifications(
	notifications []store.WorkspaceNotification,
	configKey string,
) []workspaceNotificationInboxItem {
	var items []workspaceNotificationInboxItem
	for _, notification := range notifications {
		if sdkNotificationMatches(notification, configKey) {
			items = append(items, workspaceNotificationInboxItems([]store.WorkspaceNotification{notification})...)
		}
	}
	return items
}

func sdkNotificationMatches(notification store.WorkspaceNotification, configKey string) bool {
	for _, target := range strings.Split(notification.ConfigKey, ",") {
		if strings.TrimSpace(target) == configKey {
			return true
		}
	}
	return false
}

func sortedUUIDKeys(items map[uuid.UUID]string) []uuid.UUID {
	keys := make([]uuid.UUID, 0, len(items))
	for id := range items {
		keys = append(keys, id)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].String() < keys[j].String() })
	return keys
}

// registryDriftInboxItem builds an inbox item straight from a
// service-scoped DriftSnapshot -- ServiceID now comes from the snapshot
// itself (resolved by the repository's integration_objects/webhook_objects
// join), not a separately threaded loop variable, since the batched
// FetchDriftSnapshotsForServices call returns snapshots for many services
// at once and each one has to carry its own attribution.
func registryDriftInboxItem(snapshot models.DriftSnapshot) workspaceNotificationInboxItem {
	item := workspaceNotificationInboxItem{
		ID:                  "registry:" + snapshot.ID.String(),
		Source:              "registry",
		Type:                registryDriftType(snapshot),
		Severity:            driftSeverity(snapshot.Diff),
		Status:              snapshot.Status,
		ServiceID:           optionalUUIDString(snapshot.ServiceID),
		Message:             registryDriftMessage(snapshot),
		IntegrationObjectID: optionalUUIDString(snapshot.IntegrationObjectID),
		WebhookObjectID:     pointerUUIDString(snapshot.WebhookObjectID),
		Diff:                snapshot.Diff,
	}
	if !snapshot.DetectedAt.IsZero() {
		item.DetectedAt = snapshot.DetectedAt.UTC().Format(time.RFC3339)
	}
	return item
}

func registryDriftType(snapshot models.DriftSnapshot) string {
	if snapshot.WebhookObjectID != nil {
		return "webhook_drift"
	}
	return "endpoint_drift"
}

func driftSeverity(diff models.DriftChanges) string {
	for _, change := range diff {
		if change.Severity == "breaking" {
			return "breaking"
		}
	}
	return "non-breaking"
}

func registryDriftMessage(snapshot models.DriftSnapshot) string {
	for _, change := range snapshot.Diff {
		if strings.TrimSpace(change.Description) != "" {
			return change.Description
		}
	}
	return fmt.Sprintf("Drift detected for object %s", driftObjectID(snapshot))
}

func driftObjectID(snapshot models.DriftSnapshot) string {
	if snapshot.WebhookObjectID != nil {
		return snapshot.WebhookObjectID.String()
	}
	return snapshot.IntegrationObjectID.String()
}

func pointerUUIDString(id *uuid.UUID) string {
	if id == nil || *id == uuid.Nil {
		return ""
	}
	return id.String()
}

// workspaceServicesByConfigKey resolves local names and qualified references through one authoritative identity map before selecting versions.
func workspaceServicesByConfigKey(
	ctx context.Context,
	s store.Store,
	registryClient sandbox.RegistryClient,
	apiKey string,

	doc sdkConfigDocument,
) (map[string]store.WorkspaceService, error) {
	// Production planning filters exact requested identities in SQL before loading workspace metadata.
	if local, ok := registryClient.(*generationPlanningClient); ok {
		return local.workspaceServicesByKeys(ctx, s, doc)
	}
	workspaceServices, err := s.ListWorkspaceServices(ctx, nil)
	// Activation lookup failures cannot be interpreted as an empty workspace.
	if err != nil {
		return nil, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to list workspace services"}
	}
	services := workspaceServicesByDisplayName(workspaceServices)
	missing := unresolvedSDKServiceKeys(doc, services)
	// Complete legacy display-name resolution needs no additional dependency call.
	if len(missing) == 0 {
		return services, nil
	}
	resolver, ok := registryClient.(ServiceSlugResolver)
	// Focused clients without slug support retain their pre-existing display-name behavior.
	if !ok || resolver == nil {
		return services, nil
	}
	resolved, err := resolver.ResolveServiceIDsBySlugs(ctx, missing, apiKey)
	// Missing local provider proof keeps explicit refresh guidance instead of becoming a generic resolver failure.
	if err != nil {
		return nil, generationPinPlanError(err, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to resolve service slugs"})
	}
	byID := workspaceServicesByID(workspaceServices)
	for _, slug := range missing {
		// Only an identity both authorized by the resolver and activated locally can enter the plan.
		if activation, ok := byID[resolved[slug]]; ok {
			services[slug] = activation
		}
	}
	return services, nil
}

// workspaceServicesByDisplayName supports human-readable service keys. Display
// names are not unique, so slug binding uses the full activation list instead.
func workspaceServicesByDisplayName(workspaceServices []store.WorkspaceService) map[string]store.WorkspaceService {
	out := make(map[string]store.WorkspaceService, len(workspaceServices))
	for _, activation := range workspaceServices {
		out[activation.ServiceName] = activation
	}
	return out
}

func unresolvedSDKServiceKeys(doc sdkConfigDocument, services map[string]store.WorkspaceService) []string {
	var missing []string
	for _, serviceName := range sdkServiceIdentityKeys(doc) {
		// One identity batch includes credential-only sources without making them app selections.
		if _, ok := services[serviceName]; !ok {
			missing = append(missing, serviceName)
		}
	}
	sort.Strings(missing)
	return missing
}

// sdkServiceIdentityKeys returns selected targets plus credential-only reference sources for one set-based lookup.
func sdkServiceIdentityKeys(doc sdkConfigDocument) []string {
	keys := make(map[string]struct{}, len(doc.Services))
	for serviceName, service := range doc.Services {
		keys[serviceName] = struct{}{}
		// Invalid refs are rejected by document validation before identity resolution; skip them defensively here.
		if service.Auth == nil || strings.TrimSpace(service.Auth.Ref) == "" {
			continue
		}
		ref, err := parseAppAuthReference(service.Auth.Ref)
		// Keeping malformed refs out of identity lookup prevents dependency errors from hiding the authored validation error.
		if err != nil {
			continue
		}
		keys[ref.ServiceKey] = struct{}{}
	}
	result := make([]string, 0, len(keys))
	for key := range keys {
		result = append(result, key)
	}
	sort.Strings(result)
	return result
}

func workspaceServicesByID(workspaceServices []store.WorkspaceService) map[uuid.UUID]store.WorkspaceService {
	out := make(map[uuid.UUID]store.WorkspaceService, len(workspaceServices))
	for _, activation := range workspaceServices {
		out[activation.ServiceID] = activation
	}
	return out
}

// validateSDKServiceSelection checks already-loaded local activation and version membership without a network dependency.
func validateSDKServiceSelection(
	serviceName string,
	serviceDoc sdkConfigServiceDoc,
	activation store.WorkspaceService,
	found bool,
	allowedVersions map[uuid.UUID][]store.WorkspaceServiceVersion,
) (uuid.UUID, string, error) {
	// An empty physical scope cannot create a meaningful service selection.
	if !hasAppServiceCapabilities(serviceDoc) {
		return uuid.Nil, "", workspaceConfigHTTPError{status: http.StatusBadRequest, message: fmt.Sprintf("service %s requires at least one operation or webhook", serviceName)}
	}
	// Registry existence alone never authorizes a service that has not been activated locally.
	if !found {
		return uuid.Nil, "", workspaceConfigHTTPError{status: http.StatusBadRequest, message: fmt.Sprintf("service %s is not activated in this workspace. Run 'fused-cli workspace service add %s' to activate it.", serviceName, serviceName)}
	}
	resolvedVersion, err := resolveSDKVersionAllowed(serviceDoc.Version, serviceName, allowedVersions[activation.ServiceID])
	// Only an exact enabled version can be persisted into immutable app scope.
	if err != nil {
		return uuid.Nil, "", err
	}
	return resolvedVersion.ServiceVersionID, resolvedVersion.Version, nil
}

// resolveSDKVersionAllowed is a pure check against an already-fetched
// versions list -- callers fetch every referenced service's allowed
// versions once via ListWorkspaceServiceVersionsForServices and pass the relevant
// slice in, instead of this function querying the store itself once per
// service (the shape resolveSDKSelections uses).
func resolveSDKVersionAllowed(
	version string,
	serviceName string,
	allowedVersions []store.WorkspaceServiceVersion,
) (*store.WorkspaceServiceVersion, error) {
	// A service with no locally enabled version cannot contribute executable scope.
	if len(allowedVersions) == 0 {
		return nil, workspaceConfigHTTPError{
			status:  http.StatusBadRequest,
			message: fmt.Sprintf("no allowed versions found for service %s", serviceName),
		}
	}
	version = strings.TrimSpace(version)
	// Omitted versions preserve the established first-enabled-version selection rule.
	if version == "" {
		return &allowedVersions[0], nil
	}
	for _, allowed := range allowedVersions {
		// Explicit labels match exactly within the already-authorized local version set.
		if allowed.Version == version {
			return &allowed, nil
		}
	}
	return nil, workspaceConfigHTTPError{
		status:  http.StatusBadRequest,
		message: fmt.Sprintf("version %s for service %s is not allowed in this workspace", version, serviceName),
	}
}

// activationVersionExistsByUUID reports whether serviceVersionID is present in the service's activated versions.
func activationVersionExistsByUUID(versions []store.WorkspaceServiceVersion, serviceVersionID uuid.UUID) bool {
	// Never match an unset version UUID against a potentially zero-valued row.
	if serviceVersionID == uuid.Nil {
		return false
	}
	for _, allowed := range versions {
		// Match strictly by immutable version UUID so label changes cannot bypass activation checks.
		if allowed.ServiceVersionID == serviceVersionID {
			return true
		}
	}
	return false
}

func previousSDKDocument(state *store.ConfigState) sdkConfigDocument {
	var previous sdkConfigDocument
	if state != nil && len(state.DesiredState) > 0 {
		_ = json.Unmarshal(state.DesiredState, &previous)
	}
	return previous
}

// sdkGenerateRequest preserves authored app metadata in the immutable publication payload.
func sdkGenerateRequest(doc sdkConfigDocument, selections []models.SDKSelection, bindings []sdkContractBinding, defaultEngineURL string) GenerateSDKRequest {
	// Both optional Unified App fields resolve to the same hosted-only runtime contract.
	canonical := canonicalAppDocument(doc)
	return GenerateSDKRequest{
		Name:             doc.Name,
		Description:      canonical.Description,
		Version:          doc.Version,
		Selections:       selections,
		IncludeMCP:       false,
		TargetType:       appKindFromDocument(canonical).String(),
		TargetLanguage:   canonical.Language,
		DefaultEngineURL: strings.TrimSpace(defaultEngineURL),
		SkipPackaging:    !sdkConfigGeneratesPackage(canonical),
		ContractBindings: bindings,
	}
}

// resolvedSDKPayload packages compiled private definitions and public descriptors into the signed plan payload.
// serviceBuckets carries every per-service override (keyed by ServiceID) so
// apply can re-verify and persist them the same way it does the family
// default bucket; a nil/empty map means no service overrides its bucket.
func resolvedSDKPayload(request GenerateSDKRequest, bucketID, appID uuid.UUID, noop bool, serviceBuckets map[uuid.UUID]store.Bucket) appResolvedPayload {
	return appResolvedPayload{
		AppID: appID, Noop: noop, BucketID: bucketID, ServiceBuckets: appResolvedBucketRefs(serviceBuckets), Name: request.Name, Description: request.Description, Version: request.Version,
		Selections: request.Selections, IncludeMCP: request.IncludeMCP, TargetType: request.TargetType,
		TargetLanguage: request.TargetLanguage, DefaultEngineURL: request.DefaultEngineURL,
		SkipSandbox: request.SkipSandbox, SkipPackaging: request.SkipPackaging, ContractBindings: request.ContractBindings,
	}
}

// sdkPlanSummary presents delivery-specific review language while retaining the shared SDK config lifecycle.
func sdkPlanSummary(create, update bool, services []map[string]any, generatesPackage bool) map[string]any {
	resource := "sdk"
	// A package-free plan is presented as an API even though its persisted kind remains SDK.
	if !generatesPackage {
		resource = "api"
	}
	return map[string]any{
		"create_" + resource: create,
		"update_" + resource: update,
		"services":           services,
	}
}

func sdkServiceSummary(serviceName string, serviceDoc sdkConfigServiceDoc, oldOperations []string) map[string]any {
	added, removed := diffStrings(oldOperations, serviceDoc.Operations)
	return map[string]any{
		"name":               serviceName,
		"version":            serviceDoc.Version,
		"operations_added":   added,
		"operations_removed": removed,
	}
}

func diffStrings(oldItems, newItems []string) ([]string, []string) {
	oldSet := stringSet(oldItems)
	newSet := stringSet(newItems)
	added := missingFrom(newSet, oldSet)
	removed := missingFrom(oldSet, newSet)
	sort.Strings(added)
	sort.Strings(removed)
	return added, removed
}

func stringSet(items []string) map[string]bool {
	out := make(map[string]bool, len(items))
	for _, item := range items {
		out[item] = true
	}
	return out
}

func missingFrom(source, comparison map[string]bool) []string {
	out := make([]string, 0)
	for item := range source {
		if !comparison[item] {
			out = append(out, item)
		}
	}
	return out
}

func decodeSDKConfigApplyRequest(r *http.Request) (SDKConfigApplyRequest, uuid.UUID, error) {
	var req SDKConfigApplyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return req, uuid.Nil, errors.New("invalid request body")
	}
	planID, err := uuid.Parse(req.PlanID)
	if err != nil {
		return req, uuid.Nil, errors.New("invalid plan_id")
	}
	return req, planID, nil
}

// executeSDKConfigApply routes admitted work through the canonical app publication boundary and accounting path.
func executeSDKConfigApply(
	ctx context.Context,
	configStore store.ConfigRepository,
	s store.Store,
	proxy Forwarder,
	registryClient sandbox.RegistryClient,
	call sdkApplyCall,
) (sdkGenerationResult, error) {
	// A plan has one deterministic app identity. Serializing it prevents concurrent applies from publishing competing versions.
	unlockApp := sdkGenerationApplies.lock(stableAppIDForPlan(call.planID))
	defer unlockApp()
	plan, registryClient, err := prepareSDKApplyAdmission(ctx, configStore, s, registryClient, call)
	// Authorization, payload authority, snapshot support, and quota must pass before the apply lease is reserved.
	if err != nil {
		return sdkGenerationResult{}, err
	}
	// Admission already validated this immutable payload; retain its delivery bit for the final response.
	plannedDelivery, _ := appPayloadFromJSON(plan.ResolvedPayload)
	lease, err := configStore.ReserveConfigPlanApply(ctx, call.planID, call.planRevision)
	// Cross-process apply ownership must be established before Registry generation starts.
	if err != nil {
		return sdkGenerationResult{}, withWorkspaceConfigErrorMetadata(configPlanApplyReservationHTTPError(err), "apply_admission", call.planID.String(), "not_committed")
	}
	leaseGuard := workspaceApplyLeaseGuard{configStore: configStore, planID: call.planID, revision: call.planRevision, leaseID: lease.ID, releasable: true}
	defer leaseGuard.release()
	applyCtx, stopLease := workspaceApplyLeaseContextWithTimeout(ctx, configStore, call.planID, call.planRevision, lease.ID, sdkGenerationApplyTimeout+time.Minute)
	defer stopLease()
	call.applyLeaseID = lease.ID
	// A semantic no-op remains entirely local and does not require Registry package work.
	if payload, noop := noopSDKPayload(plan.ResolvedPayload); noop {
		result, applyErr := applyNoopSDKPlan(applyCtx, configStore, s, call, plan, payload)
		// No external system was contacted, so a failed local transaction is
		// always safe to release and retry immediately.
		leaseGuard.releasable = true
		// A post-commit read can fail after the no-op transaction succeeds, so the
		// public outcome remains unknown unless the inner error proves otherwise.
		if applyErr != nil {
			return result, withWorkspaceConfigErrorMetadata(applyErr, "workspace_commit", call.planID.String(), "unknown")
		}
		result.HostedMCP = payload.HostedMCP
		return result, nil
	}
	// Publication starts conservatively fenced; a local-only result or confirmed Registry outcome can release the lease safely.
	leaseGuard.releasable = false

	plan, result, err := generateSDKForApply(applyCtx, configStore, s, proxy, registryClient, call)
	// Failed generation may release its lease only when the external outcome is known.
	if err != nil {
		leaseGuard.releasable = sdkGenerationFailureReleasable(applyCtx, proxy, result)
		phase := "registry_generation"
		commitState := "unknown"
		// Validation failures before any Registry generation request prove no remote package or local app version committed.
		if !result.registryGenerationAttempted {
			phase = "apply_validation"
			commitState = "not_committed"
		}
		return sdkGenerationResult{}, withWorkspaceConfigErrorMetadata(err, phase, call.planID.String(), commitState)
	}
	applyCtx, scopeSpan := otel.Tracer("engine").Start(applyCtx, "engine.sdk_scope.persist")
	defer scopeSpan.End()
	scopeSpan.SetAttributes(
		attribute.String("app.id", result.AppID.String()),
		attribute.String("sdk_generation_status", result.Status),
		attribute.Int("scope_schema_version", result.ScopeSchemaVersion),
	)
	// Registry output must preserve the app identity and exact selected scope before publication.
	if err := validateSDKGenerationResult(plan.ResolvedPayload, call, result.SDKGenerationResult); err != nil {
		scopeSpan.SetStatus(codes.Error, "sdk_generation_validation_failed")
		scopeSpan.SetAttributes(attribute.String("outcome", "validation_failed"), attribute.String("error.code", "sdk_generation_validation_failed"))
		leaseGuard.releasable = compensateNewRegistryPackage(applyCtx, proxy, result)
		return sdkGenerationResult{}, withWorkspaceConfigErrorMetadata(err, "generation_validation", call.planID.String(), "unknown")
	}
	// A snapshot refreshed during generation invalidates the plan instead of silently mixing revisions.
	if err := ensureAppPayloadContractsCurrent(applyCtx, registryClient, call.apiKey, plan.ResolvedPayload); err != nil {
		scopeSpan.SetStatus(codes.Error, "contract_revalidation_failed")
		scopeSpan.SetAttributes(attribute.String("outcome", "contract_revalidation_failed"))
		leaseGuard.releasable = compensateNewRegistryPackage(applyCtx, proxy, result)
		return sdkGenerationResult{}, withWorkspaceConfigErrorMetadata(err, "contract_revalidation", call.planID.String(), "unknown")
	}
	// Stage per-language v2 app SDK artifacts outside any Postgres transaction before promoting traffic.
	var stagedArtifacts []store.AppSDKArtifact
	if call.kind == store.ConfigTypeUnifiedApp && len(plannedDelivery.SDKLanguages) > 0 {
		var applyDoc sdkConfigDocument
		_ = json.Unmarshal(plan.DesiredState, &applyDoc)
		bundle, bundleErr := executionPlanBundleForApply(applyDoc, plannedDelivery.ExecutionBundle, plan.SourceHash, result.AppID)
		if bundleErr != nil {
			leaseGuard.releasable = true
			return sdkGenerationResult{}, withWorkspaceConfigErrorMetadata(bundleErr, "generation_validation", call.planID.String(), "not_committed")
		}
		artifacts, stageErr := stageAppSDKArtifactsForApply(applyCtx, proxy, call.apiKey, call.planID, result.AppFamilyID, result.AppID, plannedDelivery, bundle)
		if stageErr != nil {
			// Best-effort compensation already ran; leave the prior active version untouched and release the lease.
			leaseGuard.releasable = true
			return sdkGenerationResult{}, withWorkspaceConfigErrorMetadata(stageErr, "registry_generation", call.planID.String(), "not_committed")
		}
		stagedArtifacts = artifacts
	}
	token, familyID, appID, _, err := applyGeneratedAppRuntime(applyCtx, configStore, s, call, plan, result, stagedArtifacts...)
	// Failed local publication compensates only the package owned by this attempted plan.
	if err != nil {
		scopeSpan.SetStatus(codes.Error, "sdk_scope_persist_failed")
		scopeSpan.SetAttributes(attribute.String("outcome", "scope_persist_failed"), attribute.String("error.code", "sdk_scope_persist_failed"))
		// Check config state before compensating staged artifacts so a concurrent commit or ambiguous read never wipes live bytes.
		if len(stagedArtifacts) > 0 {
			state, stateErr := configStore.GetConfigState(applyCtx, plan.ConfigKey)
			committed := stateErr == nil && state != nil && state.LatestResourceID != nil && *state.LatestResourceID == result.AppID
			// Delete staged artifacts only when state is readable and proves this exact version did not commit.
			if stateErr == nil && !committed {
				compensateAppSDKArtifacts(applyCtx, proxy, result.AppID)
			}
		}
		leaseGuard.releasable = compensateRejectedSDKPackage(applyCtx, configStore, plan.ConfigKey, proxy, result)
		return sdkGenerationResult{}, withWorkspaceConfigErrorMetadata(err, "workspace_commit", call.planID.String(), "unknown")
	}
	leaseGuard.releasable = true
	result.AppFamilyID = familyID
	result.AppID = appID
	result.ExecutionToken = token
	result.HostedMCP = plannedDelivery.HostedMCP
	scopeSpan.SetAttributes(attribute.String("outcome", "success"))
	return result, nil
}

// prepareSDKApplyAdmission proves every pre-mutation SDK dependency before lease, identity, or Registry work begins.
func prepareSDKApplyAdmission(ctx context.Context, configStore store.ConfigRepository, s store.Store, registryClient sandbox.RegistryClient, call sdkApplyCall) (*store.ConfigPlan, sandbox.RegistryClient, error) {
	plan, err := loadAuthorizedSDKAppPlanForApply(ctx, configStore, s, call)
	// Only an authorized, exact stored plan can use its retained generation references.
	if err != nil {
		return nil, nil, withWorkspaceConfigErrorMetadata(err, "apply_admission", call.planID.String(), "not_committed")
	}
	resolved, err := appPayloadFromJSON(plan.ResolvedPayload)
	// The immutable plan decides whether apply needs Registry package authority; request flags cannot change that decision.
	if err != nil {
		return nil, nil, withWorkspaceConfigErrorMetadata(err, "apply_admission", call.planID.String(), "not_committed")
	}
	registryClient, err = localSnapshotPlanningClient(s, registryClient, !resolved.SkipPackaging)
	// Apply must prove local snapshot capability before reserving app identity or contacting Registry.
	if err != nil {
		return nil, nil, withWorkspaceConfigErrorMetadata(err, "apply_admission", call.planID.String(), "not_committed")
	}
	// Recheck immutable identity first so a quota race cannot mask a conflicting or retired family.
	if err := preflightSDKPlanFamilyLifecycle(ctx, s, call.accountID, plan); err != nil {
		return nil, nil, withWorkspaceConfigErrorMetadata(err, "apply_admission", call.planID.String(), "not_committed")
	}
	// A second quota check then protects the plan/apply capacity race before lease reservation or Registry work.
	if err := enforceSDKPlanFamilyLimit(ctx, s, call.accountID, plan); err != nil {
		return nil, nil, withWorkspaceConfigErrorMetadata(err, "apply_admission", call.planID.String(), "not_committed")
	}
	return plan, registryClient, nil
}

// enforceSDKPlanFamilyLimit decodes only the authored family name needed for pre-mutation quota admission.
func enforceSDKPlanFamilyLimit(ctx context.Context, s store.Store, accountID uuid.UUID, plan *store.ConfigPlan) error {
	var doc sdkConfigDocument
	// Stored desired state must remain decodable before it can name an entitlement target.
	if plan == nil || json.Unmarshal(plan.DesiredState, &doc) != nil {
		return workspaceConfigHTTPError{status: http.StatusConflict, message: "invalid resolved sdk plan"}
	}
	return enforceConfiguredFamilyLimit(ctx, s, accountID, doc)
}

// preflightSDKPlanFamilyLifecycle decodes the reviewed document and reapplies immutable local lifecycle fences.
func preflightSDKPlanFamilyLifecycle(ctx context.Context, s store.Store, accountID uuid.UUID, plan *store.ConfigPlan) error {
	var doc sdkConfigDocument
	// Invalid stored desired state cannot safely identify the family/version being rechecked.
	if plan == nil || json.Unmarshal(plan.DesiredState, &doc) != nil {
		return workspaceConfigHTTPError{status: http.StatusConflict, message: "invalid resolved sdk plan"}
	}
	return preflightSDKFamilyLifecycle(ctx, s, accountID, doc)
}

func compensateRejectedSDKPackage(ctx context.Context, configStore store.ConfigRepository, configKey string, proxy Forwarder, result sdkGenerationResult) bool {
	state, err := configStore.GetConfigState(ctx, configKey)
	if err == nil && state != nil && state.LatestResourceID != nil && *state.LatestResourceID == result.AppID {
		// A concurrent apply may have committed this exact immutable app. Its
		// package is now referenced and must not be removed by the losing caller.
		return true
	}
	return compensateNewRegistryPackage(ctx, proxy, result)
}

func noopSDKPayload(raw json.RawMessage) (appResolvedPayload, bool) {
	payload, err := appPayloadFromJSON(raw)
	return payload, err == nil && payload.Noop
}

func sdkGenerationFailureReleasable(ctx context.Context, proxy Forwarder, result sdkGenerationResult) bool {
	if result.createdForPlan {
		return compensateNewRegistryPackage(ctx, proxy, result)
	}
	return !result.registryGenerationAttempted || result.registryGenerationOutcomeConfirmed
}

// applyNoopSDKPlan advances config state for a no-op plan only while the pinned
// app version still matches current state, exists, and remains runnable, without
// invoking external package generation.
func applyNoopSDKPlan(ctx context.Context, configStore store.ConfigRepository, s store.Store, call sdkApplyCall, plan *store.ConfigPlan, payload appResolvedPayload) (sdkGenerationResult, error) {
	current, err := configStore.GetConfigState(ctx, plan.ConfigKey)
	// Refuse convergence if current state drifted away from the app version pinned by the plan.
	if err != nil || current == nil || current.LatestResourceID == nil || *current.LatestResourceID != payload.AppID {
		return sdkGenerationResult{}, workspaceConfigHTTPError{status: http.StatusConflict, message: "plan_stale_or_mismatched"}
	}
	app, err := s.GetApp(ctx, payload.AppID)
	// Confirm the target app version still exists before advancing plan state as a no-op.
	if err != nil {
		return sdkGenerationResult{}, workspaceConfigHTTPError{status: http.StatusConflict, message: "app_scope_not_found"}
	}
	// Reject no-op convergence if the target app version became non-runnable after planning.
	if !app.Status.Runnable() {
		return sdkGenerationResult{}, workspaceConfigHTTPError{status: http.StatusConflict, message: "plan_stale_or_mismatched"}
	}
	_, err = configStore.ApplyConfigPlan(ctx, store.ApplyConfigPlanParams{
		State: store.UpsertConfigStateParams{
			ConfigKey: plan.ConfigKey, ConfigType: plan.ConfigType, SourceHash: plan.SourceHash,
			DesiredState: plan.DesiredState, ManagedResources: current.ManagedResources,
			LatestResourceID: current.LatestResourceID, UpdatedBy: call.accountID,
		},
		PlanID: plan.ID, BaseGeneration: plan.BaseGeneration, ExpectedRevision: call.planRevision, ApplyLeaseID: call.applyLeaseID,
	})
	// Translate lease, generation, or persistence conflicts before emitting success telemetry.
	if err != nil {
		return sdkGenerationResult{}, appApplyPersistenceError(ctx, err, payload.AppID)
	}
	span := trace.SpanFromContext(ctx)
	span.SetAttributes(attribute.String("sdk.apply_mode", "noop"), attribute.String("outcome", "success"))
	span.AddEvent("sdk configuration apply skipped registry generation")
	// immutable no-op convergence is a meaningful mutation outcome, while
	// the response and plan payload are intentionally excluded from durable audit.
	accesscontrol.MarkMutationAuditUnchanged(ctx)
	return sdkGenerationResult{SDKGenerationResult: models.SDKGenerationResult{
		AppFamilyID: app.AppFamilyID,
		AppID:       app.AppID,
		Status:      models.SDKGenerationStatusComplete,
	}}, nil
}

func generateSDKForApply(
	ctx context.Context,
	configStore store.ConfigRepository,
	s store.Store,
	proxy Forwarder,
	registryClient sandbox.RegistryClient,
	call sdkApplyCall,
) (*store.ConfigPlan, sdkGenerationResult, error) {
	input, err := prepareSDKGenerationForApply(ctx, configStore, s, registryClient, call)
	if err != nil {
		return nil, sdkGenerationResult{}, err
	}
	resolver, _ := s.(store.GenerationSelectionResolver)
	result, err := executeSDKGenerationForApply(ctx, resolver, proxy, call, input.payload)
	if err != nil {
		return input.plan, result, err
	}
	if err := validateRegistryAppIdentity(input.payload, result.AppID); err != nil {
		// Preserve the unexpected Registry identity so the caller retains the
		// lease instead of treating this external outcome as safely untouched.
		return input.plan, result, err
	}
	// Compensation owns only a Registry package actually attempted for this new version; direct API created no remote package to delete.
	result.createdForPlan = input.existingConfigResourceID == uuid.Nil && result.registryGenerationAttempted
	// Pending Registry work is now a durable Engine building state; holding this
	// mutation open until code generation completes recreates the proxy timeout.
	return input.plan, result, nil
}

// executeSDKGenerationForApply selects Engine-local publication or Registry package generation from the immutable plan payload.
func executeSDKGenerationForApply(ctx context.Context, resolver store.GenerationSelectionResolver, proxy Forwarder, call sdkApplyCall, payload json.RawMessage) (sdkGenerationResult, error) {
	var request GenerateSDKRequest
	// The retained payload must prove its immutable packaging choice before apply selects a local or Registry path.
	if err := json.Unmarshal(payload, &request); err != nil {
		return sdkGenerationResult{}, workspaceConfigHTTPError{status: http.StatusConflict, message: "invalid sdk generation payload"}
	}
	// Direct API and v2 Unified Apps publish the Engine-owned runtime scope without calling legacy /sdks/generate.
	// Multi-language v2 artifacts are staged separately via /app-sdk-artifacts/generate outside any Postgres tx.
	if request.SkipPackaging || applyConfigKind(call) == store.ConfigTypeUnifiedApp {
		return localSkippedSDKGenerationResult(ctx, resolver, call, request)
	}
	return runTrackedSDKGeneration(ctx, proxy, call.apiKey, payload)
}

// localSkippedSDKGenerationResult projects the already-admitted plan into the terminal envelope shared by runtime persistence.
func localSkippedSDKGenerationResult(ctx context.Context, resolver store.GenerationSelectionResolver, call sdkApplyCall, request GenerateSDKRequest) (sdkGenerationResult, error) {
	// Direct API publication needs the same concrete immutable scope that Registry returns for generated packages.
	if resolver == nil {
		return sdkGenerationResult{}, workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: "local generation selection resolver unavailable"}
	}
	selections, err := resolver.ResolveGenerationSelections(ctx, request.Selections)
	// A partial or stale local snapshot must never broaden or silently narrow the published runtime.
	if err != nil {
		return sdkGenerationResult{}, workspaceConfigHTTPError{status: http.StatusConflict, message: "sdk_scope_selection_mismatch"}
	}
	return sdkGenerationResult{
		SDKGenerationResult: models.SDKGenerationResult{
			AppFamilyID: request.AppFamilyID, AppID: request.AppID, AccountID: call.accountID,
			Status:             models.SDKGenerationStatusSkipped,
			ScopeSchemaVersion: models.AppScopeSchemaVersion, GeneratorVersion: request.GeneratorVersion,
			Selections: selections,
		},
	}, nil
}

type sdkGenerationApplyInput struct {
	plan                     *store.ConfigPlan
	existingConfigResourceID uuid.UUID
	payload                  json.RawMessage
}

// prepareSDKGenerationForApply assembles sdk generation for apply without starting persistence, accounting, or provider work.
func prepareSDKGenerationForApply(
	ctx context.Context,
	configStore store.ConfigRepository,
	s store.Store,
	registryClient sandbox.RegistryClient,
	call sdkApplyCall,
) (sdkGenerationApplyInput, error) {
	plan, err := loadAuthorizedSDKAppPlanForApply(ctx, configStore, s, call)
	// Stored authorization and plan revision remain authoritative on every retry.
	if err != nil {
		return sdkGenerationApplyInput{}, err
	}
	// Retention cannot re-enable a workspace version removed after planning.
	if err := ensureSDKSelectionsStillAllowed(ctx, s, plan.ResolvedPayload); err != nil {
		return sdkGenerationApplyInput{}, err
	}
	// The planned object hash must still match the selected local runtime revision.
	if err := ensureAppPayloadContractsCurrent(ctx, registryClient, call.apiKey, plan.ResolvedPayload); err != nil {
		return sdkGenerationApplyInput{}, err
	}
	doc, resolvedPayload, err := decodeAppApplyPlan(ctx, configStore, s, plan, string(applyConfigKind(call)))
	// SDK-specific plan decoding must succeed before reserving app identity.
	if err != nil {
		return sdkGenerationApplyInput{}, err
	}
	familyID, appID, existing, err := reserveSDKGenerationIdentity(ctx, s, call, plan, doc, resolvedPayload)
	// Immutable app identity must be secured before sending any generation request.
	if err != nil {
		return sdkGenerationApplyInput{}, err
	}
	generationPayload, err := sdkGenerationPayloadForPlan(plan.ResolvedPayload, call, familyID, appID, plan.SourceHash)
	// Registry receives only a fully encoded request carrying compact retained references.
	if err != nil {
		return sdkGenerationApplyInput{}, err
	}
	return sdkGenerationApplyInput{plan: plan, existingConfigResourceID: existing, payload: generationPayload}, nil
}

// reserveSDKGenerationIdentity persists immutable app identity atomically while preserving immutability checks.
func reserveSDKGenerationIdentity(ctx context.Context, s store.Store, call sdkApplyCall, plan *store.ConfigPlan, doc sdkConfigDocument, resolved appResolvedPayload) (uuid.UUID, uuid.UUID, uuid.UUID, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.sdk_config.reserve_identity")
	defer span.End()

	canonicalName, displayName, err := canonical.AppName(doc.Name)
	if err != nil {
		return uuid.Nil, uuid.Nil, uuid.Nil, workspaceConfigHTTPError{status: http.StatusConflict, message: "invalid_app_name"}
	}
	// Rechecking immediately before family creation remains authoritative when capacity changed after plan or early apply admission.
	if err := enforceConfiguredFamilyLimit(ctx, s, call.accountID, doc); err != nil {
		return uuid.Nil, uuid.Nil, uuid.Nil, withWorkspaceConfigErrorMetadata(err, "apply_admission", call.planID.String(), "not_committed")
	}
	// Retry or concurrent publication must recheck the hosted transport allowance before reserving identity.
	if doc.MCP != nil {
		if err := enforceMCPFamilyLimit(ctx, s, call.accountID, doc.Name, true); err != nil {
			return uuid.Nil, uuid.Nil, uuid.Nil, withWorkspaceConfigErrorMetadata(err, "apply_admission", call.planID.String(), "not_committed")
		}
	}

	family, _, err := applifecycle.New(s).CreateOrGetFamily(ctx, applifecycle.CreateFamilyParams{
		AccountID: call.accountID, Kind: appKindFromDocument(doc), CanonicalName: canonicalName,
		DisplayName: displayName, TargetLanguage: doc.Language, DeliveryMode: sdkConfigDeliveryMode(doc),
		OwnerSubjectID: planOwnerSubjectID(plan), OwnerTeamID: planOwnerTeamID(plan),
	})
	if err != nil {
		return uuid.Nil, uuid.Nil, uuid.Nil, workspaceConfigHTTPError{status: http.StatusConflict, message: "app_family_conflict"}
	}
	appID, existingID, err := reserveSDKVersionIdentityWithRuntime(ctx, s, call.planID, family.AppFamilyID, doc.Version, plan.SourceHash, doc.BundleDigest, resolved)
	if err != nil {
		return uuid.Nil, uuid.Nil, uuid.Nil, err
	}
	span.SetAttributes(
		attribute.String("app.family_id", family.AppFamilyID.String()),
		attribute.String("app.id", appID.String()),
		attribute.Bool("app.version_existing", existingID != uuid.Nil),
		attribute.String("outcome", "success"),
	)
	return family.AppFamilyID, appID, existingID, nil
}

// checkSDKFamilyCapacity selects the API or generated-SDK quota presentation for the shared family admission rule.
func checkSDKFamilyCapacity(ctx context.Context, s store.Store, span trace.Span, accountID uuid.UUID, canonicalName string, generatesPackage bool) error {
	// Package-free versions are direct APIs and consume the independent API-family entitlement.
	if !generatesPackage {
		return enforceAppFamilyCapacity(ctx, s, span, accountID, canonicalName, appFamilyCapacityPolicy{
			quotaClass: "api", resource: "api_families", errorCode: "api_family_limit_exceeded", displayName: "API",
			remediation: "Deactivate all active or deprecated versions of an unused API, or upgrade the workspace plan, then retry.",
			limit:       entitlement.LiveEntitlement.Load().MaxAPIFamilies,
		})
	}
	return enforceAppFamilyCapacity(ctx, s, span, accountID, canonicalName, appFamilyCapacityPolicy{
		quotaClass:  store.AppKindSDK.String(),
		resource:    "sdk_families",
		errorCode:   "sdk_family_limit_exceeded",
		displayName: "SDK",
		remediation: "Deactivate all active or deprecated versions of an unused SDK, or upgrade the workspace plan, then retry.",
		limit:       entitlement.LiveEntitlement.Load().MaxSDKFamilies,
	})
}

// enforceConfiguredFamilyLimit applies each app kind's independent family entitlement.
func enforceConfiguredFamilyLimit(ctx context.Context, s store.Store, accountID uuid.UUID, doc sdkConfigDocument) error {
	canonicalName, _, err := canonical.AppName(doc.Name)
	// Invalid names must fail before any quota lookup could imply a reusable family.
	if err != nil {
		return workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()}
	}
	// Hosted code has its own family quota because it occupies a warm sandbox slot.
	if doc.Kind == store.AppKindUnifiedApp.String() {
		return enforceAppFamilyCapacity(ctx, s, trace.SpanFromContext(ctx), accountID, canonicalName, appFamilyCapacityPolicy{
			quotaClass: store.AppKindUnifiedApp.String(), resource: "unified_app_families", errorCode: "unified_app_family_limit_exceeded", displayName: "Unified App",
			remediation: "Deactivate an unused Unified App or upgrade the workspace plan, then retry.",
			limit:       entitlement.LiveEntitlement.Load().MaxUnifiedAppFamilies,
		})
	}
	return checkSDKFamilyCapacity(ctx, s, trace.SpanFromContext(ctx), accountID, canonicalName, sdkConfigGeneratesPackage(doc))
}

// preflightSDKFamilyLifecycle rejects immutable local family conflicts before a plan is created.
func preflightSDKFamilyLifecycle(ctx context.Context, s store.Store, accountID uuid.UUID, doc sdkConfigDocument) error {
	canonicalName, _, err := canonical.AppName(doc.Name)
	// Invalid identity must fail before it becomes a family lookup key.
	if err != nil {
		return workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()}
	}
	family, err := s.GetAppFamilyByIdentity(ctx, accountID, appKindFromDocument(doc).String(), canonicalName)
	// A new family has no locked mode or retained tombstone to validate yet.
	if errors.Is(err, store.ErrAppFamilyNotFound) {
		return nil
	}
	// Unknown lookup failures cannot establish immutable family safety.
	if err != nil {
		return workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed_to_check_app_family"}
	}
	tombstoned, err := s.AppTombstoneExists(ctx, family.AppFamilyID, doc.Version)
	// An unavailable tombstone lookup cannot prove the authored identity is reusable.
	if err != nil {
		return workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed_to_check_app_version"}
	}
	// Exact tombstone identity is the most actionable conflict even when historical families lack a delivery-mode binding.
	if tombstoned {
		return workspaceConfigHTTPError{
			status: http.StatusConflict, code: "app_version_deactivated", category: "conflict",
			message:     "This app version was deactivated and cannot be reused.",
			remediation: "Choose a new app version, then retry.",
		}
	}
	// Execution families have no SDK package delivery mode to fence across versions.
	if doc.Kind == store.AppKindUnifiedApp.String() {
		return nil
	}
	return validateSDKFamilyDeliveryMode(ctx, s, family, doc)
}

// validateSDKFamilyDeliveryMode keeps package and direct REST identities stable across SDK versions.
func validateSDKFamilyDeliveryMode(ctx context.Context, s store.Store, family *store.AppFamily, doc sdkConfigDocument) error {
	expectedMode := sdkConfigDeliveryMode(doc)
	if family.DeliveryMode == "" {
		hasHistory, historyErr := s.AppFamilyHasHistory(ctx, family.AppFamilyID)
		// History lookup must fail closed because an unseen tombstone is permanent authority.
		if historyErr != nil {
			return workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed_to_check_app_family_history"}
		}
		// Only a versionless reservation shell may acquire the concrete delivery mode on retry.
		if hasHistory {
			return workspaceConfigHTTPError{
				status: http.StatusConflict, code: "app_delivery_mode_immutable", category: "conflict",
				message:     "App delivery mode is immutable within an app family.",
				remediation: "Choose a different app name for the API or generated SDK, then retry.",
			}
		}
	}
	// One family cannot alternate between package generation and direct REST delivery across versions.
	if family.DeliveryMode != "" && family.DeliveryMode != expectedMode {
		return workspaceConfigHTTPError{
			status: http.StatusConflict, code: "app_delivery_mode_immutable", category: "conflict",
			message:     "App delivery mode is immutable within an app family.",
			remediation: "Choose a different app name for the API or generated SDK, then retry.",
		}
	}
	return nil
}

// sdkConfigDeliveryMode maps the authored generate flag to the family mode persisted at reservation.
func sdkConfigDeliveryMode(doc sdkConfigDocument) store.AppDeliveryMode {
	// Execution is a distinct hosted family and has no SDK package delivery submode.
	if doc.Kind == store.AppKindUnifiedApp.String() {
		return ""
	}
	// Explicit generate:false selects direct REST; absent or true retains generated-package delivery.
	if !sdkConfigGeneratesPackage(doc) {
		return store.AppDeliveryModeAPI
	}
	return store.AppDeliveryModeSDK
}

// reserveSDKVersionIdentity persists immutable app identity atomically while preserving immutability checks.
func reserveSDKVersionIdentity(ctx context.Context, s store.Store, planID, familyID uuid.UUID, version, sourceHash string) (uuid.UUID, uuid.UUID, error) {
	return reserveSDKVersionIdentityWithRuntime(ctx, s, planID, familyID, version, sourceHash, "", appResolvedPayload{})
}

// reserveSDKVersionIdentityWithRuntime persists immutable app identity atomically while preserving immutability checks.
func reserveSDKVersionIdentityWithRuntime(ctx context.Context, s store.Store, planID, familyID uuid.UUID, version, sourceHash, bundleDigest string, resolved appResolvedPayload) (uuid.UUID, uuid.UUID, error) {
	tombstoned, err := s.AppTombstoneExists(ctx, familyID, version)
	// Failed identity reads never prove that a version may be reused.
	if err != nil {
		return uuid.Nil, uuid.Nil, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed_to_check_app_version"}
	}
	// Tombstones are permanent admission failures, before version publication.
	if tombstoned {
		return uuid.Nil, uuid.Nil, workspaceConfigHTTPError{status: http.StatusConflict, message: "app_version_deactivated"}
	}
	existing, err := s.GetAppByFamilyAndVersion(ctx, familyID, version)
	// Only authoritative absence permits a new stable version ID.
	if errors.Is(err, store.ErrAppNotFound) {
		return stableAppIDForPlan(planID), uuid.Nil, nil
	}
	// Unknown storage failures stay distinct from absence.
	if err != nil {
		return uuid.Nil, uuid.Nil, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed_to_check_app_version"}
	}
	// Repeat code and scope immutability at apply so a reused source label cannot swap compiler output.
	if existing.SourceHash != sourceHash || existing.BundleDigest != bundleDigest || existing.HostedMCP != resolved.HostedMCP {
		return uuid.Nil, uuid.Nil, immutableAppVersionError("apply_admission")
	}
	return existing.AppID, existing.AppID, nil
}

// immutableAppVersionError preserves known non-commit through the generic apply error wrapper.
func immutableAppVersionError(phase string) workspaceConfigHTTPError {
	return workspaceConfigHTTPError{status: http.StatusConflict, code: "app_version_immutable", message: "app_version_immutable", category: "conflict", phase: phase, commitState: "not_committed", remediation: "Choose a new app version, then run plan and apply again."}
}

func runTrackedSDKGeneration(ctx context.Context, proxy Forwarder, apiKey string, payload json.RawMessage) (sdkGenerationResult, error) {
	result := sdkGenerationResult{registryGenerationAttempted: true}
	for attempt := 0; ; attempt++ {
		generated, err := runSDKGeneration(ctx, proxy, apiKey, payload)
		if err == nil {
			generated.registryGenerationAttempted = true
			return generated, nil
		}
		var proxyErr sdkProxyError
		if errors.As(err, &proxyErr) && proxyErr.status >= 400 && proxyErr.status < 500 {
			result.registryGenerationOutcomeConfirmed = true
			return result, err
		}
		if attempt >= len(sdkGenerationRequestRetryDelays) || !waitForSDKGenerationRetry(ctx, sdkGenerationRequestRetryDelays[attempt]) {
			return result, err
		}
	}
}

// Registry generation is durably idempotent on the plan ID and deterministic
// app identity embedded in payload. Replaying the exact request while this
// apply still owns its lease resolves transient proxy/5xx ambiguity without
// allowing a second package or app version to be created.
var sdkGenerationRequestRetryDelays = [...]time.Duration{100 * time.Millisecond, 500 * time.Millisecond}

func waitForSDKGenerationRetry(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func compensateNewRegistryPackage(ctx context.Context, proxy Forwarder, result sdkGenerationResult) bool {
	if !result.createdForPlan || result.AppID == uuid.Nil {
		return true
	}
	// Cleanup must outlive a disconnected caller, but remains bounded so a
	// Registry outage cannot strand an Engine request indefinitely.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	cleanupCtx, span := otel.Tracer("engine").Start(cleanupCtx, "engine.sdk_generation.compensate")
	defer span.End()
	span.SetAttributes(attribute.String("app.id", result.AppID.String()))
	if err := deleteRegistryPackage(cleanupCtx, proxy, result.AppID); err != nil {
		// The plan remains pending and keeps the same deterministic app ID,
		// so a retry reclaims the same Registry record and retries compensation.
		slog.ErrorContext(cleanupCtx, "failed to compensate rejected Registry package", slog.String("app_id", result.AppID.String()))
		span.SetStatus(codes.Error, "registry package compensation failed")
		span.SetAttributes(attribute.String("outcome", "failed"))
		return false
	}
	span.SetAttributes(attribute.String("outcome", "deleted"))
	return true
}

func validateRegistryAppIdentity(payload json.RawMessage, returnedID uuid.UUID) error {
	var request GenerateSDKRequest
	if err := json.Unmarshal(payload, &request); err != nil || request.AppID == uuid.Nil {
		return workspaceConfigHTTPError{status: http.StatusConflict, message: "sdk_requested_app_id_invalid"}
	}
	// Registry may update bytes and job state, but it cannot replace the stable
	// identity Engine authorized and placed in the generation request.
	if returnedID != request.AppID {
		return workspaceConfigHTTPError{status: http.StatusConflict, message: "sdk_app_id_mismatch"}
	}
	return nil
}

const (
	sdkGenerationApplyTimeout = 2 * time.Minute
)

func awaitSDKGenerationCompletion(
	ctx context.Context,
	proxy Forwarder,
	apiKey string,
	initial sdkGenerationResult,
) (sdkGenerationResult, error) {
	if initial.Status != models.SDKGenerationStatusPending {
		return initial, nil
	}
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.sdk_generation.await")
	defer span.End()
	span.SetAttributes(
		attribute.String("app.id", initial.AppID.String()),
		attribute.String("job_id", initial.JobID),
		attribute.String("initial_status", initial.Status),
	)
	if strings.TrimSpace(initial.JobID) == "" {
		span.SetStatus(codes.Error, "sdk_job_id_required")
		span.SetAttributes(attribute.String("outcome", "missing_job_id"))
		return sdkGenerationResult{}, workspaceConfigHTTPError{status: http.StatusConflict, message: "sdk_job_id_required"}
	}
	if err := waitForSDKGenerationEvent(ctx, proxy, apiKey, initial.JobID); err != nil {
		span.SetStatus(codes.Error, "sdk_generation_stream_failed")
		span.SetAttributes(attribute.String("outcome", "stream_failed"))
		return sdkGenerationResult{}, err
	}
	span.SetAttributes(attribute.String("outcome", "complete"))
	initial.Status = models.SDKGenerationStatusComplete
	return initial, nil
}

func appInjections(injections []InjectionConfig) []models.SDKInjectionConfig {
	if len(injections) == 0 {
		return nil
	}
	out := make([]models.SDKInjectionConfig, len(injections))
	for i, inj := range injections {
		out[i] = models.SDKInjectionConfig{
			Location: inj.Location,
			Name:     inj.Name,
			Value:    inj.Value,
			Mode:     inj.Mode,
		}
	}
	return out
}

type sdkGenerationStreamEvent struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

func waitForSDKGenerationEvent(ctx context.Context, proxy Forwarder, apiKey, jobID string) error {
	streamCtx, cancel := context.WithTimeout(ctx, sdkGenerationApplyTimeout)
	defer cancel()
	proxyReq, err := http.NewRequestWithContext(streamCtx, "GET", "/sdks/job/"+jobID+"/stream", nil)
	if err != nil {
		return workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to create sdk generation stream request"}
	}
	proxyReq.Header.Set("Accept", "text/event-stream")
	proxyReq.Header.Set("X-API-Key", apiKey)

	recorder := httptest.NewRecorder()
	proxy.Forward(recorder, proxyReq, "")
	if recorder.Code >= 400 {
		return sdkProxyError{status: recorder.Code, body: recorder.Body.Bytes()}
	}
	return terminalSDKGenerationEvent(recorder.Body.Bytes())
}

func terminalSDKGenerationEvent(body []byte) error {
	scanner := bufio.NewScanner(bytes.NewReader(body))
	for scanner.Scan() {
		event, ok := parseSDKGenerationEventLine(scanner.Bytes())
		if !ok {
			continue
		}
		switch event.Type {
		case "complete", "auth_key_generated":
			return nil
		case "error":
			// Registry-controlled event text may echo generated configuration or
			// secrets. Keep both the HTTP error and OTEL status fixed and safe.
			return workspaceConfigHTTPError{status: http.StatusConflict, message: "sdk_generation_failed"}
		}
	}
	if err := scanner.Err(); err != nil {
		return workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to read sdk generation stream"}
	}
	return workspaceConfigHTTPError{status: http.StatusConflict, message: "sdk_generation_pending"}
}

func parseSDKGenerationEventLine(line []byte) (sdkGenerationStreamEvent, bool) {
	var event sdkGenerationStreamEvent
	if !bytes.HasPrefix(line, []byte("data: ")) {
		return event, false
	}
	data := bytes.TrimPrefix(line, []byte("data: "))
	if err := json.Unmarshal(data, &event); err != nil {
		return sdkGenerationStreamEvent{}, false
	}
	return event, true
}

func sdkGenerationPayloadForPlan(payload json.RawMessage, call sdkApplyCall, appFamilyID, appID uuid.UUID, sourceHash string) (json.RawMessage, error) {
	var request GenerateSDKRequest
	if err := json.Unmarshal(payload, &request); err != nil {
		return nil, workspaceConfigHTTPError{status: http.StatusConflict, message: "invalid sdk generation payload"}
	}
	request.IdempotencyKey = call.planID.String()
	request.AppFamilyID = appFamilyID
	request.AppID = appID
	request.SourceHash = sourceHash
	request.GeneratorVersion = models.SDKGeneratorVersion
	// Execution uses the local operation resolver but has no Registry SDK generator identity.
	if applyConfigKind(call) == store.ConfigTypeUnifiedApp {
		request.GeneratorVersion = ""
	}
	out, _ := json.Marshal(request)
	return out, nil
}

// stableAppIDForPlan derives a deterministic App ID from planID alone --
// Engine is mono-workspace, so there is no separate workspace dimension left
// to fold into the hash for cross-workspace disambiguation.
func stableAppIDForPlan(planID uuid.UUID) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("sdk-config:"+planID.String()))
}

func resolveSDKContractBindings(ctx context.Context, registryClient sandbox.RegistryClient, apiKey string, services []sdkResolvedService) ([]sdkContractBinding, error) {
	if len(services) == 0 {
		return nil, nil
	}
	if registryClient == nil {
		return nil, errors.New("contract_revision_unavailable")
	}
	return resolveSDKContractBindingsBatch(ctx, registryClient, apiKey, services)
}

func resolveSDKContractBindingsBatch(ctx context.Context, resolver sandbox.RegistryClient, apiKey string, services []sdkResolvedService) ([]sdkContractBinding, error) {
	revisions, err := resolver.FetchServiceVersionRevisions(ctx, sdkServiceVersionRefs(services), apiKey)
	if err != nil {
		return nil, err
	}
	byVersion := sdkRevisionMap(revisions)
	bindings := make([]sdkContractBinding, 0, len(services))
	for _, service := range services {
		revision, ok := byVersion[sdkServiceVersionKey{serviceID: service.ServiceID, version: service.Version}]
		if !ok || revision.ServiceVersionID == uuid.Nil {
			return nil, fmt.Errorf("service version %s for service %s was not resolved", service.Version, service.ServiceID)
		}
		bindings = append(bindings, sdkBindingFromRevision(revision))
	}
	return bindings, nil
}

func sdkServiceVersionRefs(services []sdkResolvedService) []sandbox.ServiceVersionRef {
	refs := make([]sandbox.ServiceVersionRef, 0, len(services))
	for _, service := range services {
		refs = append(refs, sandbox.ServiceVersionRef{ServiceID: service.ServiceID, Version: service.Version})
	}
	return refs
}

// sdkBindingFromRevision retains Registry's immutable generation object beside the exact local runtime revision.
func sdkBindingFromRevision(revision sandbox.ServiceVersionRevision) sdkContractBinding {
	return sdkContractBinding{
		ServiceID:              revision.ServiceID,
		Version:                revision.Version,
		ServiceVersionID:       revision.ServiceVersionID,
		Revision:               revision.Revision,
		SourceHash:             revision.SourceHash,
		GenerationContractHash: revision.GenerationContractHash,
		RuntimeContractHash:    revision.RuntimeContractHash,
	}
}

// finalizeAppSelections pins every selection to the current selection schema and exact service revision.
func finalizeAppSelections(selections []models.SDKSelection, bindings []sdkContractBinding) []models.SDKSelection {
	byService := sdkBindingMap(bindings)
	for i := range selections {
		// Consumers must validate schema identity rather than infer it from a missing value.
		selections[i].SchemaVersion = models.AppSelectionSchemaVersion
		// A resolved binding is the only authoritative source for an immutable service version ID.
		if binding, ok := byService[selections[i].ServiceID]; ok && binding.ServiceVersionID != uuid.Nil {
			selections[i].ServiceVersionID = binding.ServiceVersionID
		}
	}
	return selections
}

// splitAppContractBindings keeps generated selections separate from metadata-only credential-source revision fences.
func splitAppContractBindings(bindings []sdkContractBinding, targets []sdkResolvedService) ([]sdkContractBinding, []sdkContractBinding) {
	targetIDs := make(map[sdkServiceVersionKey]bool, len(targets))
	for _, target := range targets {
		targetIDs[sdkServiceVersionKey{serviceID: target.ServiceID, version: target.Version}] = true
	}
	targetBindings := make([]sdkContractBinding, 0, len(targets))
	sourceBindings := make([]sdkContractBinding, 0, len(bindings))
	seen := make(map[sdkServiceVersionKey]bool, len(bindings))
	for _, binding := range bindings {
		identity := sdkServiceVersionKey{serviceID: binding.ServiceID, version: binding.Version}
		// A service selected as both an operation target and auth source needs only its target binding.
		if seen[identity] {
			continue
		}
		seen[identity] = true
		// Registry generation accepts exactly one binding per generated target selection.
		if targetIDs[identity] {
			targetBindings = append(targetBindings, binding)
			continue
		}
		sourceBindings = append(sourceBindings, binding)
	}
	return targetBindings, sourceBindings
}

// allAppContractBindings combines generated targets and hidden auth sources for concurrency and activation checks.
func allAppContractBindings(payload appResolvedPayload) []sdkContractBinding {
	bindings := make([]sdkContractBinding, 0, len(payload.ContractBindings)+len(payload.CredentialSourceBindings))
	bindings = append(bindings, payload.ContractBindings...)
	bindings = append(bindings, payload.CredentialSourceBindings...)
	return bindings
}

// sdkContractBindingsFromPayload returns every revision fence without exposing auth-source services to generation.
func sdkContractBindingsFromPayload(payload json.RawMessage) ([]sdkContractBinding, error) {
	resolved, err := appPayloadFromJSON(payload)
	// Invalid plan payloads cannot participate in optimistic-concurrency checks.
	if err != nil {
		return nil, err
	}
	return allAppContractBindings(resolved), nil
}

// appPayloadFromJSON strictly decodes the Registry plan payload before post-generation contract checks.
func appPayloadFromJSON(payload json.RawMessage) (appResolvedPayload, error) {
	var resolved appResolvedPayload
	if err := json.Unmarshal(payload, &resolved); err != nil {
		return appResolvedPayload{}, workspaceConfigHTTPError{status: http.StatusConflict, message: "invalid app resolved payload"}
	}
	return resolved, nil
}

func ensureSDKContractBindingsCurrent(ctx context.Context, registryClient sandbox.RegistryClient, apiKey string, bindings []sdkContractBinding) error {
	if len(bindings) == 0 {
		return errors.New("contract_revision_unavailable")
	}
	if registryClient == nil {
		return errors.New("contract_revision_unavailable")
	}
	return ensureSDKContractBindingsCurrentBatch(ctx, registryClient, apiKey, bindings)
}

// ensureAppPayloadContractsCurrent shares the exact payload fence across MCP apply and SDK's before/after-generation checks.
func ensureAppPayloadContractsCurrent(ctx context.Context, registryClient sandbox.RegistryClient, apiKey string, raw json.RawMessage) error {
	resolved, err := appPayloadFromJSON(raw)
	// Failed decoding cannot bypass an optimistic-concurrency check.
	if err != nil {
		return err
	}
	// Apply reconstructs generated-target pin requirements from the immutable plan rather than treating auth sources as generator input.
	if local, ok := registryClient.(*generationPlanningClient); ok {
		// For v2 Unified Apps, pin generation contracts ONLY for exported native passthrough entries, never private service calls.
		if resolved.TargetType == store.AppKindUnifiedApp.String() && resolved.ExecutionBundle != nil && len(resolved.ExecutionBundle.Manifest) > 0 {
			manifest, parseErr := ParseUnifiedAppManifestV2(resolved.ExecutionBundle.Manifest)
			// Fail closed on corrupt stored manifests so contract pins are never silently skipped.
			if parseErr != nil {
				return workspaceConfigHTTPError{
					status:  http.StatusConflict,
					code:    "invalid_unified_app_manifest",
					message: "Stored Unified App manifest is invalid and cannot be verified for apply.",
				}
			}
			nativeBindings := exportedNativeOperationBindings(manifest, resolved.ContractBindings)
			if len(nativeBindings) == 0 {
				local.requireGenerationPin = false
			} else {
				// v2 Unified App plans store full RuntimeContractHash alongside generation pins, so keep both in the apply fence.
				local.preserveRuntimeHash = true
				local.setGenerationTargetBindings(nativeBindings)
			}
		} else {
			local.setGenerationTargetBindings(resolved.ContractBindings)
		}
	}
	bindings := allAppContractBindings(resolved)
	// Bridge-only, agent-only, or pure-compute v2 Unified App scopes have no provider revisions to revalidate.
	if len(bindings) == 0 && len(resolved.Selections) == 0 && (len(resolved.Bridges) > 0 || len(resolved.Agents) > 0 || (resolved.TargetType == store.AppKindUnifiedApp.String() && resolved.Project != nil)) {
		return nil
	}
	// Local runtime or retained generation identity must remain unchanged at each publication checkpoint.
	if err := ensureSDKContractBindingsCurrent(ctx, registryClient, apiKey, bindings); err != nil {
		return generationPinPlanError(err, workspaceConfigHTTPError{status: http.StatusConflict, message: err.Error()})
	}
	return nil
}

// ensureSDKContractBindingsCurrentBatch rejects a snapshot refresh before or during generation using the same local pin projection.
func ensureSDKContractBindingsCurrentBatch(ctx context.Context, resolver sandbox.RegistryClient, apiKey string, bindings []sdkContractBinding) error {
	current, err := resolver.FetchServiceVersionRevisions(ctx, sdkBindingVersionRefs(bindings), apiKey)
	// Missing pins need explicit refresh guidance; unrelated dependency errors keep their bounded classification.
	if err != nil {
		return generationPinPlanError(err, errors.New("contract_revision_unavailable"))
	}
	currentByVersion := sdkRevisionMap(current)
	for _, binding := range bindings {
		revision, ok := currentByVersion[sdkServiceVersionKey{serviceID: binding.ServiceID, version: binding.Version}]
		// All identity dimensions are required; matching only the public version label could admit replacement content.
		if !ok || !sdkRevisionMatchesBinding(revision, binding) {
			return errors.New("contract_revision_stale")
		}
	}
	return nil
}

func sdkBindingVersionRefs(bindings []sdkContractBinding) []sandbox.ServiceVersionRef {
	refs := make([]sandbox.ServiceVersionRef, 0, len(bindings))
	for _, binding := range bindings {
		refs = append(refs, sandbox.ServiceVersionRef{ServiceID: binding.ServiceID, Version: binding.Version})
	}
	return refs
}

type sdkServiceVersionKey struct {
	serviceID uuid.UUID
	version   string
}

// sdkRevisionMap indexes revisions by exact service-version identity instead of collapsing sibling versions.
func sdkRevisionMap(revisions []sandbox.ServiceVersionRevision) map[sdkServiceVersionKey]sandbox.ServiceVersionRevision {
	out := make(map[sdkServiceVersionKey]sandbox.ServiceVersionRevision, len(revisions))
	for _, revision := range revisions {
		out[sdkServiceVersionKey{serviceID: revision.ServiceID, version: revision.Version}] = revision
	}
	return out
}

// sdkRevisionMatchesBinding keeps the archive reference in the existing optimistic concurrency boundary.
func sdkRevisionMatchesBinding(current sandbox.ServiceVersionRevision, binding sdkContractBinding) bool {
	return current.ServiceVersionID == binding.ServiceVersionID &&
		current.Revision == binding.Revision &&
		current.SourceHash == binding.SourceHash &&
		current.GenerationContractHash == binding.GenerationContractHash &&
		current.RuntimeContractHash == binding.RuntimeContractHash
}

func loadSDKPlanForApply(ctx context.Context, configStore store.ConfigRepository, call sdkApplyCall) (*store.ConfigPlan, *store.ConfigState, error) {
	plan, err := configStore.GetConfigPlan(ctx, call.planID)
	if err != nil {
		return nil, nil, planFetchHTTPError(err)
	}
	if err := validateAppPlanForApply(plan, call.sourceHash, applyConfigKind(call)); err != nil {
		return nil, nil, workspaceConfigHTTPError{status: http.StatusConflict, message: err.Error()}
	}
	if call.planRevision <= 0 || plan.Revision != call.planRevision {
		return nil, nil, workspaceConfigHTTPError{status: http.StatusConflict, message: "plan_revision_changed"}
	}
	state, err := configStore.GetConfigState(ctx, plan.ConfigKey)
	if err != nil {
		return nil, nil, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to fetch config state"}
	}
	if currentGeneration(state) != plan.BaseGeneration {
		return nil, nil, workspaceConfigHTTPError{status: http.StatusConflict, message: "plan_stale"}
	}
	return plan, state, nil
}

// validateAppPlanForApply binds a plan to its exact route kind before any apply lease is reserved.
func validateAppPlanForApply(plan *store.ConfigPlan, sourceHash string, kind store.ConfigType) error {
	if plan.Status == store.ConfigPlanStatusSuperseded {
		return errors.New("plan_superseded")
	}
	if plan.Status != store.ConfigPlanStatusPending {
		return errors.New("plan_stale")
	}
	if plan.ConfigType != kind {
		return errors.New("plan_type_mismatch")
	}
	if sourceHash != "" && sourceHash != plan.SourceHash {
		return errors.New("source_hash_mismatch")
	}
	return nil
}

func ensureSDKSelectionsStillAllowed(ctx context.Context, s store.Store, payload json.RawMessage) error {
	resolved, err := appPayloadFromJSON(payload)
	// Malformed immutable payloads must fail closed before membership checks.
	if err != nil {
		return err
	}
	bindings := sdkBindingMap(resolved.ContractBindings)
	for _, selection := range resolved.Selections {
		if err := ensurePinnedSDKSelection(selection, bindings[selection.ServiceID]); err != nil {
			return err
		}
	}
	allBindings := allAppContractBindings(resolved)
	allowedVersions, err := s.ListWorkspaceServiceVersionsForServices(ctx, sdkBindingServiceIDs(allBindings))
	// Target and credential-source services must remain admitted to the workspace.
	if err != nil {
		return workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to list allowed versions"}
	}
	for _, selection := range resolved.Selections {
		if err := ensurePinnedSDKSelectionAllowed(selection, bindings[selection.ServiceID], allowedVersions[selection.ServiceID]); err != nil {
			return err
		}
	}
	for _, binding := range allBindings {
		// Metadata-only credential sources must remain enabled even though they intentionally have no app selection.
		if !activationVersionExistsByUUID(allowedVersions[binding.ServiceID], binding.ServiceVersionID) {
			return workspaceConfigHTTPError{status: http.StatusConflict, message: fmt.Sprintf("version %s for service %s is no longer allowed in this workspace", binding.Version, binding.ServiceID)}
		}
	}
	return nil
}

// sdkBindingServiceIDs deduplicates target and metadata-only source identities for one apply membership batch.
func sdkBindingServiceIDs(bindings []sdkContractBinding) []uuid.UUID {
	ids := make([]uuid.UUID, 0, len(bindings))
	seen := make(map[uuid.UUID]bool, len(bindings))
	for _, binding := range bindings {
		// Reused source contracts should not multiply workspace version reads.
		if !seen[binding.ServiceID] {
			ids = append(ids, binding.ServiceID)
			seen[binding.ServiceID] = true
		}
	}
	return ids
}

func ensurePinnedSDKSelection(selection models.SDKSelection, binding sdkContractBinding) error {
	if selection.ServiceVersionID == uuid.Nil {
		return workspaceConfigHTTPError{status: http.StatusConflict, message: fmt.Sprintf("service %s is missing service_version_id", selection.ServiceID)}
	}
	if binding.ServiceID == uuid.Nil || binding.ServiceVersionID != selection.ServiceVersionID {
		return workspaceConfigHTTPError{status: http.StatusConflict, message: fmt.Sprintf("service %s has an invalid pinned SDK version", selection.ServiceID)}
	}
	return nil
}

func ensurePinnedSDKSelectionAllowed(selection models.SDKSelection, binding sdkContractBinding, allowed []store.WorkspaceServiceVersion) error {
	if selection.ServiceVersionID == uuid.Nil {
		return workspaceConfigHTTPError{status: http.StatusConflict, message: fmt.Sprintf("service %s is missing service_version_id", selection.ServiceID)}
	}
	if !activationVersionExistsByUUID(allowed, selection.ServiceVersionID) {
		return workspaceConfigHTTPError{status: http.StatusConflict, message: fmt.Sprintf("version %s for service %s is no longer allowed in this workspace", binding.Version, selection.ServiceID)}
	}
	return nil
}

func sdkBindingMap(bindings []sdkContractBinding) map[uuid.UUID]sdkContractBinding {
	out := make(map[uuid.UUID]sdkContractBinding, len(bindings))
	for _, binding := range bindings {
		out[binding.ServiceID] = binding
	}
	return out
}

func runSDKGeneration(ctx context.Context, proxy Forwarder, apiKey string, payload json.RawMessage) (sdkGenerationResult, error) {
	proxyReq, err := http.NewRequestWithContext(ctx, "POST", "/sdks/generate", bytes.NewReader(payload))
	if err != nil {
		return sdkGenerationResult{}, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to create internal generation request"}
	}
	proxyReq.Header.Set("Content-Type", "application/json")
	proxyReq.Header.Set("X-API-Key", apiKey)

	recorder := httptest.NewRecorder()
	proxy.Forward(recorder, proxyReq, "")
	bodyBytes, _ := io.ReadAll(recorder.Result().Body)
	if recorder.Code >= 400 {
		// Registry errors may echo user configuration, including secret values.
		// Record fixed metadata only; the typed response still reaches the caller.
		slog.ErrorContext(ctx, "SDK generation proxy failed", slog.Int("status", recorder.Code), slog.Int("response_bytes", len(bodyBytes)))
		return sdkGenerationResult{}, sdkProxyError{status: recorder.Code, body: bodyBytes}
	}
	return parseSDKGenerationResponse(ctx, bodyBytes)
}

func parseSDKGenerationResponse(ctx context.Context, bodyBytes []byte) (sdkGenerationResult, error) {
	var result sdkGenerationResult
	if err := json.Unmarshal(bodyBytes, &result); err != nil {
		slog.ErrorContext(ctx, "failed to parse SDK generation response", slog.Any("error", err))
		return result, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to parse generation response"}
	}
	if result.AppID == uuid.Nil {
		return result, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "invalid sdk ID returned from generator"}
	}
	return result, nil
}

func resolveAppBucket(ctx context.Context, s store.Store, bucketName string) (*store.Bucket, error) {
	bucketName = strings.TrimSpace(bucketName)
	if bucketName == "" {
		return nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: "app config requires exactly one bucket"}
	}
	b, err := s.GetBucketByName(ctx, bucketName)
	if err != nil || b == nil || b.ID == uuid.Nil {
		return nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: "bucket not found: " + bucketName}
	}
	return b, nil
}

func validateAppBucketIdentity(ctx context.Context, s store.Store, bucketName string, authorizedBucketID uuid.UUID) (*store.Bucket, error) {
	bucket, err := resolveAppBucket(ctx, s, bucketName)
	if err != nil || authorizedBucketID == uuid.Nil || bucket.ID != authorizedBucketID {
		return nil, workspaceConfigHTTPError{status: http.StatusConflict, message: "app bucket identity changed; create a new plan"}
	}
	return bucket, nil
}

// validateAppServiceBucketIdentities re-verifies every per-service bucket
// override the same way validateAppBucketIdentity re-verifies the family
// default: a bucket renamed or recreated between plan and apply must not
// silently bind a different bucket than the one reviewed at plan time.
// Returns a store.AppServiceBucketBinding per ServiceID for apply persistence.
func validateAppServiceBucketIdentities(ctx context.Context, s store.Store, refs map[uuid.UUID]appResolvedBucketRef) (map[uuid.UUID]store.AppServiceBucketBinding, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	verified := make(map[uuid.UUID]store.AppServiceBucketBinding, len(refs))
	for serviceID, ref := range refs {
		if _, err := validateAppBucketIdentity(ctx, s, ref.BucketName, ref.BucketID); err != nil {
			return nil, err
		}
		verified[serviceID] = store.AppServiceBucketBinding{BucketID: ref.BucketID, BucketName: ref.BucketName}
	}
	return verified, nil
}

type appReadinessBucket struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type appMissingCredential struct {
	ServiceID string `json:"service_id"`
	Service   string `json:"service,omitempty"`
	// BucketID/BucketName identify which bucket this credential is missing
	// from -- the family default, or this service's own override -- so
	// remediation targets the correct bucket once overrides exist.
	BucketID          string                        `json:"bucket_id"`
	BucketName        string                        `json:"bucket_name,omitempty"`
	AuthType          string                        `json:"auth_type"`
	AuthName          string                        `json:"auth_name"`
	BasicPasswordMode authrouting.BasicPasswordMode `json:"basic_password_mode,omitempty"`
	RequiredFields    []appMissingCredentialField   `json:"required_fields"`
}

type appMissingCredentialField struct {
	Name      string `json:"name"`
	SecretKey string `json:"secret_key,omitempty"`
}

type appCredentialReadiness struct {
	// Buckets lists every bucket this plan/apply reads credentials from --
	// the family default plus any per-service overrides -- so a caller can
	// see the full readiness surface even when MissingCredentials only
	// covers a subset of them.
	Buckets            []appReadinessBucket   `json:"buckets"`
	MissingCredentials []appMissingCredential `json:"missing_credentials"`
}

// inspectAppBucketReadiness reports mutable credential availability without
// making it authority for publishing an otherwise valid immutable app.
func inspectAppBucketReadiness(ctx context.Context, s store.Store, buckets appBucketSet, selections []models.SDKSelection, serviceNames map[uuid.UUID]string) (*appCredentialReadiness, error) {
	// An attachment has no provider material to inspect, even when the destination uses a bearer token.
	if len(selections) == 0 {
		return nil, nil
	}
	// Physical services always require a pinned default, including anonymous endpoints.
	if buckets.Default.ID == uuid.Nil {
		return nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: "app config requires exactly one bucket"}
	}
	// Anonymous and webhook-only selections have no provider credential dependency to report.
	if !appSelectionsRequireAuth(selections) {
		return nil, nil
	}
	// Group selections by their resolved bucket so credential presence is read
	// once per distinct bucket (not once per selection), mirroring the
	// existing no-N+1 discipline for the single-bucket case.
	grouped := make(map[uuid.UUID][]models.SDKSelection)
	bucketsByID := make(map[uuid.UUID]store.Bucket)
	for _, selection := range selections {
		// A managed selection's credential lives on the broker, not this bucket.
		if selection.ManagedAuth {
			continue
		}
		bucket := buckets.forService(selection.ServiceID)
		grouped[bucket.ID] = append(grouped[bucket.ID], selection)
		bucketsByID[bucket.ID] = bucket
	}
	missing := make([]appMissingCredential, 0)
	responseBuckets := make([]appReadinessBucket, 0, len(grouped))
	for bucketID, group := range grouped {
		ready, secretKeys, err := loadAppBucketMaterial(ctx, s, bucketID, group)
		// Store failures cannot be represented as an authoritative "not configured" warning.
		if err != nil {
			return nil, err
		}
		for _, selection := range group {
			for _, item := range missingAppBucketMaterial(selection, serviceNames, ready, secretKeys) {
				item.BucketID = bucketID.String()
				item.BucketName = bucketsByID[bucketID].Name
				missing = append(missing, item)
			}
		}
		responseBuckets = append(responseBuckets, appReadinessBucket{ID: bucketID.String(), Name: bucketsByID[bucketID].Name})
	}
	// A fully ready bucket set needs no response field or warning.
	if len(missing) == 0 {
		return nil, nil
	}
	// Stable ordering keeps warnings, prompts, and JSON plans reproducible across map-backed metadata sources.
	sort.Slice(responseBuckets, func(i, j int) bool { return responseBuckets[i].ID < responseBuckets[j].ID })
	sort.Slice(missing, func(i, j int) bool { return appMissingCredentialKey(missing[i]) < appMissingCredentialKey(missing[j]) })
	return &appCredentialReadiness{
		Buckets:            responseBuckets,
		MissingCredentials: missing,
	}, nil
}

// appCredentialPlanWarnings persists safe readiness metadata with the plan so
// audit/review surfaces retain why an app may not execute yet.
func appCredentialPlanWarnings(readiness *appCredentialReadiness) json.RawMessage {
	// Ready apps keep the established empty warning representation.
	if readiness == nil || len(readiness.MissingCredentials) == 0 {
		return json.RawMessage("[]")
	}
	warnings, err := json.Marshal([]map[string]any{{
		"code": "bucket_credentials_missing", "credential_readiness": readiness,
	}})
	// The readiness shape contains only bounded primitive DTOs, so marshal
	// failure is defensive and must not turn mutable absence back into a blocker.
	if err != nil {
		return json.RawMessage("[]")
	}
	return warnings
}

// withAppCredentialReadinessWarning adds one human-readable warning while the
// structured sibling field remains authoritative for automation and prompts.
func withAppCredentialReadinessWarning(inbox notificationInbox, readiness *appCredentialReadiness) notificationInbox {
	// No warning is needed when every selected credential family is ready.
	if readiness == nil || len(readiness.MissingCredentials) == 0 {
		return inbox
	}
	// Missing credentials may now span more than one bucket once per-service
	// overrides exist, so the human-readable summary names every affected
	// bucket instead of assuming a single one.
	labels := make([]string, 0, len(readiness.Buckets))
	for _, bucket := range readiness.Buckets {
		label := strings.TrimSpace(bucket.Name)
		// A valid UUID remains useful when an older bucket row has no display name.
		if label == "" {
			label = bucket.ID
		}
		labels = append(labels, label)
	}
	inbox.Warnings = append(inbox.Warnings, fmt.Sprintf(
		"bucket_credentials_missing: %d credential requirement(s) are not configured in bucket(s) %s; the app can be published, but affected calls will fail until configured",
		len(readiness.MissingCredentials), strings.Join(labels, ", "),
	))
	return inbox
}

func appMissingCredentialKey(missing appMissingCredential) string {
	return missing.ServiceID + "\x00" + missing.AuthType + "\x00" + missing.AuthName
}

// appReadinessServiceNames reuses the bounded plan resolution result for
// friendlier prompts. Apply intentionally passes no names because the persisted
// execution scope is ID-authoritative and readiness must never add a lookup.
func appReadinessServiceNames(resolved []sdkResolvedService, workspaceServices map[string]store.WorkspaceService) map[uuid.UUID]string {
	names := make(map[uuid.UUID]string, len(resolved)+len(workspaceServices))
	for _, service := range resolved {
		names[service.ServiceID] = service.ServiceName
	}
	for _, service := range workspaceServices {
		// Source-only services are already present in the same identity batch; no extra metadata read is needed for remediation.
		if _, exists := names[service.ServiceID]; !exists {
			names[service.ServiceID] = service.ServiceName
		}
	}
	return names
}

func appSelectionsRequireAuth(selections []models.SDKSelection) bool {
	for _, selection := range selections {
		if len(selection.RequiredAuth) > 0 {
			return true
		}
	}
	return false
}

func loadAppBucketMaterial(ctx context.Context, s store.Store, bucketID uuid.UUID, selections []models.SDKSelection) (map[string]bool, map[string]bool, error) {
	repository, ok := s.(store.AppBucketReadinessStore)
	if !ok {
		return nil, nil, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to read bucket readiness"}
	}
	requirements := appBucketCredentialRequirements(selections)
	presence, err := repository.GetAppBucketCredentialPresence(ctx, bucketID, requirements)
	if err != nil {
		return nil, nil, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to read bucket readiness"}
	}
	ready := make(map[string]bool, len(presence))
	secretKeys := make(map[string]bool)
	for _, item := range presence {
		if item.Connected {
			ready[appConnectReadinessKey(item.ServiceID, item.AuthType, item.AuthName)] = true
		}
		for _, key := range item.SecretKeys {
			secretKeys[item.ServiceID.String()+"\x00"+key] = true
		}
	}
	trace.SpanFromContext(ctx).SetAttributes(
		attribute.Int("bucket_credential_requirement_count", len(requirements)),
		attribute.Int("bucket_credential_presence_count", len(presence)),
	)
	return ready, secretKeys, nil
}

func appBucketCredentialRequirements(selections []models.SDKSelection) []store.AppCredentialRequirement {
	requirements := make([]store.AppCredentialRequirement, 0)
	for _, selection := range selections {
		for _, required := range selection.RequiredAuth {
			keys := make([]string, 0)
			for _, field := range appRequiredSecretFields(required) {
				// Readiness asks SQL for storage keys only; prompt metadata stays keyed to the app's target scheme.
				if field.SecretKey != "" {
					keys = append(keys, field.SecretKey)
				}
			}
			requirement := store.AppCredentialRequirement{
				ServiceID: selection.ServiceID, AuthType: canonicalWorkspaceStaticAuthType(required.AuthType),
				AuthName: strings.TrimSpace(required.AuthName), SecretKeys: keys,
			}
			// Only the selected target OAuth/OIDC family is rebased; other AND-members remain direct.
			if selectionAuthMatchesRequired(selection, required) {
				requirement.SourceServiceID = selection.CredentialSourceServiceID
				requirement.SourceAuthType = selection.CredentialSourceAuthType
				requirement.SourceAuthName = selection.CredentialSourceAuthName
			}
			requirements = append(requirements, requirement)
		}
	}
	return requirements
}

// selectionAuthMatchesRequired identifies the one selected family that an app auth reference may rebase.
func selectionAuthMatchesRequired(selection models.SDKSelection, required models.SDKRequiredAuth) bool {
	// Direct selections carry no source fields and need no rebasing.
	if selection.CredentialSourceServiceID == uuid.Nil {
		return false
	}
	return canonicalWorkspaceStaticAuthType(selection.AuthType) == canonicalWorkspaceStaticAuthType(required.AuthType) &&
		strings.TrimSpace(selection.AuthName) == strings.TrimSpace(required.AuthName)
}

func missingAppBucketMaterial(selection models.SDKSelection, serviceNames map[uuid.UUID]string, ready, secretKeys map[string]bool) []appMissingCredential {
	missing := make([]appMissingCredential, 0)
	for _, required := range selection.RequiredAuth {
		if required.AuthType == "oauth" || required.AuthType == "oidc" {
			// A failed exact-family readiness check reports the complete atomic pair expected by connect.
			if !ready[appConnectReadinessKey(selection.ServiceID, required.AuthType, required.AuthName)] {
				serviceID, reported := appReadinessCredentialIdentity(selection, required)
				missing = append(missing, newAppMissingCredential(serviceID, serviceNames[serviceID], reported, appRequiredOAuthSecretFields(reported.AuthName)))
			}
			continue
		}
		fields := missingAppSecretFields(selection.ServiceID, required, secretKeys)
		if len(fields) > 0 {
			missing = append(missing, newAppMissingCredential(selection.ServiceID, serviceNames[selection.ServiceID], required, fields))
		}
	}
	return missing
}

// appReadinessCredentialIdentity points remediation at the source family selected by an app reference.
func appReadinessCredentialIdentity(selection models.SDKSelection, required models.SDKRequiredAuth) (uuid.UUID, models.SDKRequiredAuth) {
	// Direct and non-selected required families remain owned by the target service.
	if !selectionAuthMatchesRequired(selection, required) {
		return selection.ServiceID, required
	}
	reported := required
	reported.AuthType = selection.CredentialSourceAuthType
	reported.AuthName = selection.CredentialSourceAuthName
	return selection.CredentialSourceServiceID, reported
}

func newAppMissingCredential(serviceID uuid.UUID, serviceName string, required models.SDKRequiredAuth, fields []appMissingCredentialField) appMissingCredential {
	return appMissingCredential{
		ServiceID: serviceID.String(), Service: serviceName,
		AuthType: canonicalWorkspaceStaticAuthType(required.AuthType), AuthName: strings.TrimSpace(required.AuthName), BasicPasswordMode: required.BasicPasswordMode,
		RequiredFields: fields,
	}
}

func missingAppSecretFields(serviceID uuid.UUID, required models.SDKRequiredAuth, secretKeys map[string]bool) []appMissingCredentialField {
	fields := make([]appMissingCredentialField, 0)
	for _, field := range appRequiredSecretFields(required) {
		if !secretKeys[serviceID.String()+"\x00"+field.SecretKey] {
			fields = append(fields, field)
		}
	}
	return fields
}

func appConnectReadinessKey(serviceID uuid.UUID, authType, authName string) string {
	return serviceID.String() + "\x00" + canonicalWorkspaceStaticAuthType(authType) + "\x00" + strings.TrimSpace(authName)
}

// appRequiredSecretFields keeps prompt-safe field labels beside the exact
// Engine secret keys. Exact scheme identity and Basic mode were pinned during
// Registry policy resolution, so readiness needs neither provider rules nor
// decrypted values.
func appRequiredSecretFields(required models.SDKRequiredAuth) []appMissingCredentialField {
	name := strings.TrimSpace(required.AuthName)
	// A missing scheme identity cannot map safely to an Engine-local secret key.
	if name == "" {
		return []appMissingCredentialField{{Name: "credential_name", SecretKey: "<credential-name>"}}
	}
	switch required.AuthType {
	case "basic":
		return appRequiredBasicSecretFields(required, name)
	case "mtls":
		return []appMissingCredentialField{{Name: "certificate", SecretKey: name + "_cert"}, {Name: "private_key", SecretKey: name + "_key"}}
	case "api_key":
		return []appMissingCredentialField{{Name: "api_key", SecretKey: name}}
	case "bearer":
		return []appMissingCredentialField{{Name: "token", SecretKey: name}}
	case "oauth", "oidc":
		return appRequiredOAuthSecretFields(name)
	default:
		return []appMissingCredentialField{{Name: "invalid_auth_type", SecretKey: "<invalid-auth-type>"}}
	}
}

// appRequiredBasicSecretFields maps one normalized Basic mode to its exact readiness keys.
func appRequiredBasicSecretFields(required models.SDKRequiredAuth, name string) []appMissingCredentialField {
	mode, valid := authrouting.EffectiveBasicPasswordMode(required.BasicPasswordMode)
	// Invalid explicit modes remain contract errors instead of being mistaken for password omission.
	if !valid {
		return []appMissingCredentialField{{Name: "invalid_basic_password_mode", SecretKey: "<invalid-basic-password-mode>"}}
	}
	// Omitted mode uses the standard username-and-password Basic credential shape.
	switch mode {
	case authrouting.BasicPasswordRequired:
		return []appMissingCredentialField{{Name: "username", SecretKey: name + "_username"}, {Name: "password", SecretKey: name + "_password"}}
	case authrouting.BasicPasswordOptional, authrouting.BasicPasswordEmpty:
		return []appMissingCredentialField{{Name: "username", SecretKey: name + "_username"}}
	default:
		// The shared normalizer makes this unreachable, but a fail-closed return protects future mode additions.
		return []appMissingCredentialField{{Name: "invalid_basic_password_mode", SecretKey: "<invalid-basic-password-mode>"}}
	}
}

// appRequiredOAuthSecretFields uses the shared naming helper for SDK and MCP readiness.
func appRequiredOAuthSecretFields(name string) []appMissingCredentialField {
	clientIDKey, clientSecretKey, ok := credentialkeys.OAuthApplication(name)
	// Application readiness checks the same exact family resolved by consent and refresh.
	if !ok {
		return []appMissingCredentialField{{Name: "credential_name", SecretKey: "<credential-name>"}}
	}
	return []appMissingCredentialField{{Name: "client_id", SecretKey: clientIDKey}, {Name: "client_secret", SecretKey: clientSecretKey}}
}

// persistAppRuntimeParams carries the exact app version plus its family-level
// bucket and owner inputs into the atomic config apply transaction.
type persistAppRuntimeParams struct {
	agents         []models.AgentBinding
	bridges        []models.BridgeBinding
	unifiedApps    []models.UnifiedAppBinding
	accountID      uuid.UUID
	appID          uuid.UUID
	ownerSubjectID uuid.UUID
	ownerTeamID    uuid.UUID
	bucketID       uuid.UUID
	bucketName     string
	// serviceBuckets carries every already-verified per-service bucket
	// override (keyed by ServiceID) into the apply transaction, alongside the
	// family default bucketID/bucketName above.
	serviceBuckets     map[uuid.UUID]store.AppServiceBucketBinding
	selections         []models.SDKSelection
	scopeSchemaVersion int
	// Kind and name label the exact version for the app catalogue.
	kind                       store.AppKind
	name                       string
	version                    string
	configKey                  string
	description                string
	fusedIntelligentClassifier bool
	hostedMCP                  bool
	bundleDigest               string
	targetLanguage             string
	sourceHash                 string
	generatorVersion           string
	// Generation identity is mutable lifecycle state for SDK building recovery,
	// not part of the immutable runtime selection contract.
	generationJobID     string
	generationStatus    string
	executionBundle     *store.UnifiedAppBundle
	operationGrantCheck *store.OperationGrantApplyInput
	appSDKArtifacts     []store.AppSDKArtifact
}

// appRuntimeForApply copies admitted provider and Bridge scope into the immutable runtime record.
func appRuntimeForApply(p persistAppRuntimeParams) (store.AppRuntime, error) {
	// A missing default is valid only for service-free consumers with no override or partial binding.
	needsBucket := p.kind.RequiresBucket(len(p.selections)) || len(p.serviceBuckets) > 0
	// A named bucket and its authorized ID must be present together.
	if (p.bucketID == uuid.Nil) != (strings.TrimSpace(p.bucketName) == "") || (needsBucket && p.bucketID == uuid.Nil) {
		return store.AppRuntime{}, workspaceConfigHTTPError{status: http.StatusConflict, message: "app bucket identity unavailable"}
	}
	// A validated local-only scope persists an explicit empty provider set, never ambiguous JSON null.
	if p.selections == nil && (len(p.bridges) > 0 || len(p.agents) > 0) {
		p.selections = []models.SDKSelection{}
	}
	// Local attachments do not excuse malformed provider selections in mixed apps.
	if err := validateAgentAppRuntimeSelections(p); err != nil {
		return store.AppRuntime{}, err
	}
	selections, err := json.Marshal(p.selections)
	// Encoding must succeed before scope reaches the atomic publication transaction.
	if err != nil {
		return store.AppRuntime{}, workspaceConfigHTTPError{status: http.StatusConflict, message: "app selections are invalid"}
	}
	return store.AppRuntime{
		Agents:                     p.agents,
		UnifiedApps:                p.unifiedApps,
		Bridges:                    p.bridges,
		AccountID:                  p.accountID,
		AppID:                      p.appID,
		OwnerSubjectID:             p.ownerSubjectID,
		OwnerTeamID:                p.ownerTeamID,
		BucketID:                   p.bucketID,
		Selections:                 selections,
		ScopeSchemaVersion:         p.scopeSchemaVersion,
		Kind:                       p.kind,
		Name:                       p.name,
		Description:                p.description,
		FusedIntelligentClassifier: p.fusedIntelligentClassifier,
		HostedMCP:                  p.hostedMCP,
		BundleDigest:               p.bundleDigest,
		Version:                    p.version,
		ConfigKey:                  p.configKey,
	}, nil
}

// validateAppRuntimeSelections keeps an incomplete plan or Registry response
// from becoming durable app state that SDK and MCP detail readers cannot use.
func validateAppRuntimeSelections(scopeSchemaVersion int, selections []models.SDKSelection, _ string, bridges ...models.BridgeBinding) error {
	// Only admitted local bindings justify a scope without provider operations.
	if len(selections) == 0 && len(bridges) == 0 {
		return appSelectionSchemaMismatchError()
	}
	// Both ordinary and local-only apps must retain the canonical selection schema version.
	if err := models.ValidateAppSelections(scopeSchemaVersion, selections); err != nil {
		return appSelectionSchemaMismatchError()
	}
	return nil
}

// appGeneratorVersionForApply keeps compiler provenance separate from Registry SDK package versions.
func appGeneratorVersionForApply(doc sdkConfigDocument, result sdkGenerationResult) string {
	// Execution bundles have their own immutable digest and no SDK generator version.
	if doc.Kind == store.AppKindUnifiedApp.String() {
		return ""
	}
	return result.GeneratorVersion
}

// appGenerationStatusForApply keeps Unified App publication outside Registry package lifecycle.
func appGenerationStatusForApply(doc sdkConfigDocument, result sdkGenerationResult) string {
	// The skipped marker is an internal local resolution outcome, not a Unified App package state.
	if doc.Kind == store.AppKindUnifiedApp.String() {
		return ""
	}
	return result.Status
}

func appSelectionSchemaMismatchError() error {
	return workspaceConfigHTTPError{status: http.StatusConflict, message: "app_selection_schema_version_mismatch"}
}

// applyGeneratedAppRuntime persists immutable app identity atomically while preserving immutability checks.
func applyGeneratedAppRuntime(
	ctx context.Context,
	configStore store.ConfigRepository,
	s store.Store,
	call sdkApplyCall,
	plan *store.ConfigPlan,
	result sdkGenerationResult,
	stagedArtifacts ...store.AppSDKArtifact,
) (string, uuid.UUID, uuid.UUID, bool, error) {
	// DesiredState is an sdkConfigDocument, not the Registry generation payload.
	// sdkConfigDocument (stateDoc, built in resolveSDKSelections), not the
	// GenerateSDKRequest shape plan.ResolvedPayload.
	var doc sdkConfigDocument
	_ = json.Unmarshal(plan.DesiredState, &doc)
	payload, err := appPayloadFromJSON(plan.ResolvedPayload)
	if err != nil {
		return "", uuid.Nil, uuid.Nil, false, err
	}
	// Registry resolves concrete operation IDs, while Engine remains the owner
	// of schema identity and immutable service-version bindings.
	selections := finalizeAppSelections(result.Selections, payload.ContractBindings)
	// payload.ServiceBuckets was already re-verified against live bucket
	// identity by decodeAppApplyPlan earlier in this same apply request (see
	// resolveSDKGenerationApplyInput), so it is trusted here rather than
	// re-checked a second time for the same immutable JSON bytes.
	serviceBuckets := make(map[uuid.UUID]store.AppServiceBucketBinding, len(payload.ServiceBuckets))
	for serviceID, ref := range payload.ServiceBuckets {
		serviceBuckets[serviceID] = store.AppServiceBucketBinding{BucketID: ref.BucketID, BucketName: ref.BucketName}
	}
	executionBundle, err := executionPlanBundleForApply(doc, payload.ExecutionBundle, plan.SourceHash, result.AppID)
	// The plan-owned artifact is checked again before the app publication transaction.
	if err != nil {
		return "", uuid.Nil, uuid.Nil, false, err
	}
	operationGrantCheck, err := buildOperationGrantApplyInput(call, payload, executionBundle)
	// Reject invalid Manifest v2 grant inputs before opening the publication transaction.
	if err != nil {
		return "", uuid.Nil, uuid.Nil, false, err
	}
	return applyAppConfigPlan(ctx, configStore, s, call, plan, persistAppRuntimeParams{
		accountID:                  call.accountID,
		appID:                      result.AppID,
		ownerSubjectID:             planOwnerSubjectID(plan),
		ownerTeamID:                planOwnerTeamID(plan),
		bucketID:                   payload.BucketID,
		bucketName:                 doc.Bucket,
		serviceBuckets:             serviceBuckets,
		selections:                 selections,
		scopeSchemaVersion:         result.ScopeSchemaVersion,
		kind:                       appKindFromDocument(doc),
		name:                       doc.Name,
		version:                    doc.Version,
		configKey:                  plan.ConfigKey,
		description:                payload.Description,
		fusedIntelligentClassifier: payload.FusedIntelligentClassifier,
		hostedMCP:                  payload.HostedMCP,
		bundleDigest:               doc.BundleDigest,
		targetLanguage:             payload.TargetLanguage,
		sourceHash:                 plan.SourceHash,
		generatorVersion:           appGeneratorVersionForApply(doc, result),
		unifiedApps:                payload.UnifiedApps,
		agents:                     payload.Agents,
		bridges:                    payload.Bridges,
		generationJobID:            result.JobID,
		generationStatus:           appGenerationStatusForApply(doc, result),
		executionBundle:            executionBundle,
		operationGrantCheck:        operationGrantCheck,
		appSDKArtifacts:            stagedArtifacts,
	})
}

func applyAppConfigPlan(ctx context.Context, configStore store.ConfigRepository, s store.Store, call sdkApplyCall, plan *store.ConfigPlan, params persistAppRuntimeParams) (string, uuid.UUID, uuid.UUID, bool, error) {
	scope, err := appRuntimeForApply(params)
	// Runtime shape validation must finish before mutable generation state enters persistence.
	if err != nil {
		return "", uuid.Nil, uuid.Nil, false, err
	}
	return applyAppConfigRuntime(ctx, configStore, s, call, plan, scope, params.bucketName, params.serviceBuckets, params.targetLanguage, params.generatorVersion, sdkApplyGenerationState{
		jobID: params.generationJobID, status: params.generationStatus, executionBundle: params.executionBundle, operationGrantCheck: params.operationGrantCheck, appSDKArtifacts: params.appSDKArtifacts,
	})
}

type sdkApplyGenerationState struct {
	jobID               string
	status              string
	executionBundle     *store.UnifiedAppBundle
	operationGrantCheck *store.OperationGrantApplyInput
	appSDKArtifacts     []store.AppSDKArtifact
}

// buildOperationGrantApplyInput prepares transactional grant re-verification and approval sealing
// for Manifest v2 Unified App bundles without recompiling user source during apply.
func buildOperationGrantApplyInput(call sdkApplyCall, payload appResolvedPayload, bundle *store.UnifiedAppBundle) (*store.OperationGrantApplyInput, error) {
	// Non-bundle apps (SDK/MCP) and legacy v1 bundles skip per-operation grant checks.
	if bundle == nil || len(bundle.Manifest) == 0 {
		return nil, nil
	}
	manifest, reqs, isV2, err := extractManifestV2OperationGrantRequirements(bundle.Manifest)
	// Reject malformed v2 manifests before entering the apply transaction.
	if err != nil {
		return nil, workspaceConfigHTTPError{status: http.StatusConflict, message: "invalid manifest v2 operation requirements"}
	}
	// Skip per-entry grant verification for legacy v1 bundles that rely on coarse service.consume checks.
	if !isV2 {
		return nil, nil
	}
	manifestDigest, err := CanonicalManifestV2Digest(bundle.Manifest)
	// Digest computation must succeed so approval records and audit rows bind to canonical bytes.
	if err != nil {
		return nil, workspaceConfigHTTPError{status: http.StatusConflict, message: "failed to compute manifest v2 digest"}
	}
	bundleDigest := store.UnifiedAppBundleDigest([]byte(bundle.BundleJS))
	lockDigest := manifest.Delivery.PublicContractDigest
	// Fall back to the source hash only when publicContractDigest is absent.
	if strings.TrimSpace(lockDigest) == "" {
		lockDigest = bundle.SourceHash
	}
	return &store.OperationGrantApplyInput{
		ActorSubjectID:   call.actor.SubjectID,
		Requirements:     reqs,
		ManifestDigest:   manifestDigest,
		ApprovalRevision: payload.ApprovalRevision,
		SealApproval: func(checkResult *store.OperationGrantCheckResult, ownerTeamID, ownerSubjectID *uuid.UUID) (json.RawMessage, string, error) {
			ownerType := "subject"
			ownerID := ""
			// Match the immutable owner resolved from the locked plan row.
			if ownerTeamID != nil {
				ownerType = "team"
				ownerID = ownerTeamID.String()
			} else if ownerSubjectID != nil {
				ownerID = ownerSubjectID.String()
			}
			grants := make([]UnifiedAppApprovalGrant, 0, len(checkResult.AuditEntries))
			for _, entry := range checkResult.AuditEntries {
				var grantID string
				// Retain the exact operation_grant UUID when authorization relied on a narrow grant.
				if entry.GrantID != nil {
					grantID = entry.GrantID.String()
				}
				grants = append(grants, UnifiedAppApprovalGrant{
					EntryID:            entry.EntryID,
					OperationID:        entry.OperationID,
					ServiceID:          entry.ServiceID.String(),
					StableOperationKey: entry.StableOperationKey,
					GrantSource:        entry.GrantSource,
					GrantID:            grantID,
				})
			}
			return SealUnifiedAppApprovalRecord(UnifiedAppApprovalRecord{
				SchemaVersion:    UnifiedAppManifestV2SchemaVersion,
				ManifestDigest:   manifestDigest,
				BundleDigest:     bundleDigest,
				SourceSetDigest:  manifest.App.SourceSetDigest,
				LockDigest:       lockDigest,
				CompilerRevision: manifest.App.CompilerRevision,
				OwnerType:        ownerType,
				OwnerID:          ownerID,
				ApprovalRevision: int(checkResult.ApprovalRevision),
				Grants:           grants,
			})
		},
	}, nil
}

// applyAppConfigRuntime atomically publishes app scope, plan state, and the
// first family token, optionally leaving a generated SDK non-runnable while it builds.
func applyAppConfigRuntime(ctx context.Context, configStore store.ConfigRepository, s store.Store, call sdkApplyCall, plan *store.ConfigPlan, scope store.AppRuntime, authorizedBucketName string, serviceBuckets map[uuid.UUID]store.AppServiceBucketBinding, targetLanguage, generatorVersion string, generationStates ...sdkApplyGenerationState) (string, uuid.UUID, uuid.UUID, bool, error) {
	generation := sdkApplyGenerationState{}
	// MCP and legacy terminal callers omit generation state and remain immediately active.
	if len(generationStates) > 0 {
		generation = generationStates[0]
	}
	appStatus := store.AppStatusActive
	// A pending package is durable but cannot execute or consume family quota until confirmed complete.
	if generation.status == models.SDKGenerationStatusPending {
		appStatus = store.AppStatusBuilding
	}
	var rawToken, tokenHash string
	// Skip minting credential material entirely when the caller asked Engine
	// not to issue a token -- they intend to mint their own separately via
	// POST /workspace/app-tokens (fused-cli sdk|mcp token generate).
	if !call.skipToken {
		var err error
		rawToken, tokenHash, err = applifecycle.NewExecutionToken()
		// Token creation precedes the transaction so plaintext can be returned once without persistence.
		if err != nil {
			return "", uuid.Nil, uuid.Nil, false, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to issue sdk execution credential"}
		}
	}
	result, err := applifecycle.New(s).ApplyConfigPlan(ctx, configStore, store.ApplyAppConfigPlanParams{
		Plan: store.ApplyConfigPlanParams{
			State: store.UpsertConfigStateParams{
				ConfigKey: plan.ConfigKey, ConfigType: plan.ConfigType, SourceHash: plan.SourceHash,
				DesiredState: plan.DesiredState, ManagedResources: []byte("{}"), LatestResourceID: &scope.AppID, UpdatedBy: call.accountID,
			},
			PlanID: call.planID, BaseGeneration: plan.BaseGeneration, ExpectedRevision: call.planRevision,
			ApplyLeaseID: call.applyLeaseID,
		},
		Scope: scope, AuthorizedBucketName: authorizedBucketName, AuthorizedServiceBuckets: serviceBuckets,
		SkipTokenIssuance: call.skipToken,
		TokenHash:         tokenHash, TokenName: "default", TokenPolicy: applifecycle.FullAccessTokenPolicy(),
		TokenIssuedBySubjectID: optionalActorID(call.actor.SubjectID), TokenIssuedByCredentialID: optionalActorID(call.actor.CredentialID),
		TargetLanguage:      targetLanguage,
		GeneratorVersion:    generatorVersion,
		AppStatus:           appStatus,
		SDKGenerationJobID:  generation.jobID,
		SDKGenerationStatus: generation.status,
		ExecutionBundle:     generation.executionBundle,
		OperationGrantCheck: generation.operationGrantCheck,
		AppSDKArtifacts:     generation.appSDKArtifacts,
	})
	if err != nil {
		return "", uuid.Nil, uuid.Nil, false, appApplyPersistenceError(ctx, err, scope.AppID)
	}
	// Sync the process-local authenticator cache when apply committed with an authorization revision,
	// reusing the shared GraphQL revision-sink helper.
	invalidateAuthorizationRevision(ctx, result.ApprovalRevision, result.ApprovalRevision > 0, nil)
	notifyAppRuntimeChanged(ctx, s, scope.AppID)
	// Reconcile post-promotion hooks (schedule compatibility + managed useWebhook provisioning/draining)
	// immediately when applyAppConfigPlanTx auto-promoted a compiled Unified App version.
	if scope.Kind == store.AppKindUnifiedApp && generation.executionBundle != nil {
		warnings := runUnifiedAppPostPromotionHooks(ctx, s, call.accountID, result.AppFamilyID, result.AppID, call.masterKey)
		// Propagate disabled-schedule warnings back to the HTTP apply response when a sink is attached.
		if call.scheduleWarnings != nil && len(warnings) > 0 {
			*call.scheduleWarnings = warnings
		}
	}
	if !result.TokenCreated {
		return "", result.AppFamilyID, result.AppID, result.VersionCreated, nil
	}
	return rawToken, result.AppFamilyID, result.AppID, result.VersionCreated, nil
}

type appRuntimeChangeNotifier interface {
	NotifyAppRuntimeChanged(context.Context, uuid.UUID)
}

func notifyAppRuntimeChanged(ctx context.Context, s store.Store, appID uuid.UUID) {
	if notifier, ok := s.(appRuntimeChangeNotifier); ok {
		notifier.NotifyAppRuntimeChanged(ctx, appID)
	}
}

// appApplyPersistenceError maps bounded storage invariants into actionable apply errors without exposing database detail.
func appApplyPersistenceError(ctx context.Context, err error, appID uuid.UUID) error {
	slog.ErrorContext(ctx, "app config apply persistence failed", slog.Any("error", err), slog.String("app.id", appID.String()))
	// A concurrent activation may consume the final SDK quota unit after request-path preflight but before commit.
	if errors.Is(err, store.ErrSDKFamilyLimitExceeded) {
		return workspaceConfigHTTPError{
			status: http.StatusForbidden, code: "sdk_family_limit_exceeded", category: "entitlement",
			message:     "This workspace has reached its SDK limit.",
			remediation: "Deactivate all active or deprecated versions of an unused SDK, or upgrade the workspace plan, then retry.",
		}
	}
	// A shared App cannot activate its hosted endpoint after the MCP ceiling is reached.
	if errors.Is(err, store.ErrMCPFamilyLimitExceeded) {
		return workspaceConfigHTTPError{
			status: http.StatusForbidden, code: "mcp_family_limit_exceeded", category: "entitlement",
			message:     "This workspace has reached its MCP server limit.",
			remediation: "Deactivate an unused MCP delivery or upgrade the workspace plan, then retry.",
		}
	}
	// Direct API admission has its own quota and must never be mislabeled as generated-SDK capacity.
	if errors.Is(err, store.ErrAPIFamilyLimitExceeded) {
		return workspaceConfigHTTPError{
			status: http.StatusForbidden, code: "api_family_limit_exceeded", category: "entitlement",
			message:     "This workspace has reached its API limit.",
			remediation: "Deactivate all active or deprecated versions of an unused API, or upgrade the workspace plan, then retry.",
		}
	}
	// A concurrent Unified App activation must report its own plan ceiling.
	if errors.Is(err, store.ErrUnifiedAppFamilyLimitExceeded) {
		return workspaceConfigHTTPError{
			status: http.StatusForbidden, code: "unified_app_family_limit_exceeded", category: "entitlement",
			message:     "This workspace has reached its Unified App limit.",
			remediation: "Deactivate an unused Unified App or upgrade the workspace plan, then retry.",
		}
	}
	// Bucket reassignment is an immutable family conflict rather than an internal persistence failure.
	if errors.Is(err, store.ErrSDKBucketImmutable) {
		return workspaceConfigHTTPError{status: http.StatusConflict, message: "app bucket assignment is immutable"}
	}
	// One logical family cannot alternate between generated SDK packages and package-free REST API versions.
	if errors.Is(err, store.ErrAppDeliveryModeMismatch) {
		return workspaceConfigHTTPError{
			status: http.StatusConflict, code: "app_delivery_mode_immutable", category: "conflict",
			message:     "App delivery mode is immutable within an app family.",
			remediation: "Choose a different app name for the API or generated SDK, then retry.",
		}
	}
	// A live operation-grant denial inside the apply transaction must return exact per-entry attribution.
	var opDenied *store.OperationGrantDeniedError
	if errors.As(err, &opDenied) {
		return newOperationGrantDeniedError(opDenied.Missing)
	}
	// A stale authorization revision requires re-running plan so approval matches current grants.
	if errors.Is(err, store.ErrOperationGrantRevisionMismatch) {
		return workspaceConfigHTTPError{
			status: http.StatusConflict, code: "operation_grant_revision_changed", category: "conflict",
			message:     "Authorization state changed after this plan was created.",
			remediation: "Re-run plan to review and approve the current operation grants, then apply the new plan.",
		}
	}
	// Missing or superseded plans require creating a new reviewed plan before another apply.
	if errors.Is(err, store.ErrConfigPlanNotFound) {
		return workspaceConfigHTTPError{status: http.StatusConflict, message: "plan_stale_or_mismatched"}
	}
	// Promotion requires every declared SDK artifact language to be staged and ready for the exact contract digest.
	if errors.Is(err, store.ErrAppSDKArtifactsNotReady) {
		return workspaceConfigHTTPError{
			status:      http.StatusConflict,
			code:        "app_sdk_artifacts_not_ready",
			category:    "conflict",
			message:     "One or more declared SDK artifacts are not ready for promotion.",
			remediation: "Re-run apply to regenerate missing or mismatched SDK artifacts before promoting this version.",
		}
	}
	return workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to apply app config"}
}

func planOwnerTeamID(plan *store.ConfigPlan) uuid.UUID {
	if plan == nil || plan.OwnerTeamID == nil {
		return uuid.Nil
	}
	return *plan.OwnerTeamID
}

func planOwnerSubjectID(plan *store.ConfigPlan) uuid.UUID {
	if plan == nil || plan.OwnerSubjectID == nil {
		return uuid.Nil
	}
	return *plan.OwnerSubjectID
}

func planOwnerType(plan *store.ConfigPlan) string {
	if plan != nil && plan.OwnerTeamID != nil {
		return "team"
	}
	return "subject"
}

// validateSDKGenerationResult rejects malformed sdk generation results before app publication.
func validateSDKGenerationResult(payload json.RawMessage, call sdkApplyCall, result models.SDKGenerationResult) error {
	if err := validateSDKGenerationResultEnvelope(call, result); err != nil {
		return err
	}
	var request GenerateSDKRequest
	if err := json.Unmarshal(payload, &request); err != nil {
		return workspaceConfigHTTPError{status: http.StatusConflict, message: "invalid sdk generation payload"}
	}
	// A skipped result is only trustworthy when this Engine actually asked for
	// one, or for v2 Unified Apps whose multi-language artifacts stage separately via /app-sdk-artifacts/generate.
	if result.Status == models.SDKGenerationStatusSkipped && !request.SkipPackaging && applyConfigKind(call) != store.ConfigTypeUnifiedApp {
		return workspaceConfigHTTPError{status: http.StatusConflict, message: "sdk_generation_unexpectedly_skipped"}
	}
	if err := validateGeneratedScopeSelections(request.Selections, result.Selections); err != nil {
		return err
	}
	return nil
}

// validateSDKGenerationResultEnvelope rejects malformed sdk generation result envelope before it can cross the app publication boundary.
func validateSDKGenerationResultEnvelope(call sdkApplyCall, result models.SDKGenerationResult) error {
	if result.AppID == uuid.Nil {
		return workspaceConfigHTTPError{status: http.StatusConflict, message: "app_id_required"}
	}
	if err := validateSDKGenerationJobIdentity(result); err != nil {
		return err
	}
	if result.AccountID == uuid.Nil || result.AccountID != call.accountID {
		return workspaceConfigHTTPError{status: http.StatusConflict, message: "sdk_scope_account_mismatch"}
	}
	if result.Status == models.SDKGenerationStatusFailed {
		return workspaceConfigHTTPError{status: http.StatusConflict, message: "sdk_generation_failed"}
	}
	// Skipped is terminal and legitimate only for Engine-local direct API publication; the scope assertions below still apply to it.
	if result.Status != models.SDKGenerationStatusPending && result.Status != models.SDKGenerationStatusComplete &&
		result.Status != models.SDKGenerationStatusSkipped {
		return workspaceConfigHTTPError{status: http.StatusConflict, message: "sdk_generation_status_invalid"}
	}
	if result.ScopeSchemaVersion != models.AppScopeSchemaVersion {
		return workspaceConfigHTTPError{status: http.StatusConflict, message: "sdk_scope_schema_version_mismatch"}
	}
	return nil
}

// validateSDKGenerationJobIdentity requires durable job authority only for actual Registry package work.
func validateSDKGenerationJobIdentity(result models.SDKGenerationResult) error {
	// Direct API publication has no Registry generation job, so a terminal skip is intentionally jobless.
	if result.Status == models.SDKGenerationStatusSkipped {
		return nil
	}
	// Every generated package state must remain correlated to its Registry job for recovery and compensation.
	if strings.TrimSpace(result.JobID) == "" {
		return workspaceConfigHTTPError{status: http.StatusConflict, message: "sdk_job_id_required"}
	}
	return nil
}

// validateGeneratedScopeSelections ensures Registry returned the exact selected physical scope.
func validateGeneratedScopeSelections(planned []models.SDKSelection, returned []models.SDKSelection) error {
	if len(planned) != len(returned) {
		return workspaceConfigHTTPError{status: http.StatusConflict, message: "sdk_scope_selection_mismatch"}
	}
	plannedByService, err := sdkSelectionMap(planned)
	if err != nil {
		return err
	}
	seenReturned := map[uuid.UUID]bool{}
	for _, selection := range returned {
		if seenReturned[selection.ServiceID] {
			return workspaceConfigHTTPError{status: http.StatusConflict, message: "sdk_scope_selection_mismatch"}
		}
		seenReturned[selection.ServiceID] = true
		plannedSelection, ok := plannedByService[selection.ServiceID]
		if !ok || !sameSDKServiceVersion(plannedSelection, selection) {
			return workspaceConfigHTTPError{status: http.StatusConflict, message: "sdk_scope_selection_mismatch"}
		}
		if err := validateConcreteReturnedSelection(plannedSelection, selection); err != nil {
			return err
		}
	}
	return nil
}

func validateConcreteReturnedSelection(planned, returned models.SDKSelection) error {
	if invalidConcreteReturnedShape(returned) {
		return workspaceConfigHTTPError{status: http.StatusConflict, message: "sdk_scope_selection_mismatch"}
	}
	if explicitEndpointSelectionChanged(planned, returned) {
		return endpointSelectionMismatch(planned, returned)
	}
	if explicitWebhookSelectionChanged(planned, returned) {
		return workspaceConfigHTTPError{status: http.StatusConflict, message: "sdk_scope_selection_mismatch"}
	}
	if !sameReturnedSelectionPolicy(planned, returned) {
		return workspaceConfigHTTPError{status: http.StatusConflict, message: "sdk_scope_selection_mismatch"}
	}
	return nil
}

func invalidConcreteReturnedShape(selection models.SDKSelection) bool {
	if selection.SelectAll || selection.WebhookSelectAll {
		return true
	}
	if len(selection.EndpointIDs)+len(selection.WebhookIDs) == 0 {
		return true
	}
	return hasDuplicateUUID(selection.EndpointIDs) || hasDuplicateUUID(selection.WebhookIDs)
}

func explicitEndpointSelectionChanged(planned, returned models.SDKSelection) bool {
	return len(planned.EndpointIDs) > 0 && !sameUUIDSet(planned.EndpointIDs, returned.EndpointIDs)
}

func explicitWebhookSelectionChanged(planned, returned models.SDKSelection) bool {
	return len(planned.WebhookIDs) > 0 && !sameUUIDSet(planned.WebhookIDs, returned.WebhookIDs)
}

// sameReturnedSelectionPolicy ensures Registry resolution cannot widen or reroute the authored app selection.
func sameReturnedSelectionPolicy(planned, returned models.SDKSelection) bool {
	// Authored operation names remain authoritative when they were explicitly selected.
	if len(planned.OperationNames) > 0 && !sameSortedStrings(planned.OperationNames, returned.OperationNames) {
		return false
	}
	// Authored webhook names remain authoritative when they were explicitly selected.
	if len(planned.WebhookNames) > 0 && !sameSortedStrings(planned.WebhookNames, returned.WebhookNames) {
		return false
	}
	return sameReturnedAuthPolicy(planned, returned) &&
		sameJSONValue(planned.RequiredAuth, returned.RequiredAuth) &&
		sameSortedStrings(planned.ConnectScopes, returned.ConnectScopes) && sameJSONValue(planned.Injections, returned.Injections)
}

// sameReturnedAuthPolicy compares the immutable target and credential-source routing fields as one policy unit.
func sameReturnedAuthPolicy(planned, returned models.SDKSelection) bool {
	return planned.AuthType == returned.AuthType && planned.AuthName == returned.AuthName &&
		planned.AuthRef == returned.AuthRef &&
		planned.CredentialSourceServiceID == returned.CredentialSourceServiceID &&
		planned.CredentialSourceAuthType == returned.CredentialSourceAuthType &&
		planned.CredentialSourceAuthName == returned.CredentialSourceAuthName
}

// sameJSONValue compares two structured slices via JSON serialization to verify plan-vs-response equality.
func sameJSONValue[T any](expected, actual T) bool {
	want, _ := json.Marshal(expected)
	got, _ := json.Marshal(actual)
	return bytes.Equal(want, got)
}

func endpointSelectionMismatch(planned, returned models.SDKSelection) error {
	returnedIDs := make(map[uuid.UUID]bool, len(returned.EndpointIDs))
	for _, id := range returned.EndpointIDs {
		returnedIDs[id] = true
	}
	missing := make([]string, 0)
	required := make([]string, 0, len(planned.EndpointIDs))
	for _, id := range planned.EndpointIDs {
		required = append(required, id.String())
		if !returnedIDs[id] {
			missing = append(missing, id.String())
		}
	}
	return sdkScopeSelectionMismatchError{Detail: struct {
		Reason         string
		ServiceID      uuid.UUID
		MissingScopes  []string
		RequiredScopes []string
	}{Reason: "endpoint_id_drift", ServiceID: planned.ServiceID, MissingScopes: missing, RequiredScopes: required}}
}

type sdkScopeSelectionMismatchError struct {
	Detail struct {
		Reason         string
		ServiceID      uuid.UUID
		MissingScopes  []string
		RequiredScopes []string
	}
}

func (e sdkScopeSelectionMismatchError) Error() string {
	return "sdk_scope_selection_mismatch"
}

func (e sdkScopeSelectionMismatchError) Unwrap() error {
	return workspaceConfigHTTPError{status: http.StatusConflict, message: "sdk_scope_selection_mismatch"}
}

func hasDuplicateUUID(ids []uuid.UUID) bool {
	seen := map[uuid.UUID]bool{}
	for _, id := range ids {
		if id == uuid.Nil || seen[id] {
			return true
		}
		seen[id] = true
	}
	return false
}

func sameUUIDSet(expected, actual []uuid.UUID) bool {
	if len(expected) != len(actual) {
		return false
	}
	expectedSet := make(map[uuid.UUID]bool, len(expected))
	for _, id := range expected {
		if id == uuid.Nil || expectedSet[id] {
			return false
		}
		expectedSet[id] = true
	}
	for _, id := range actual {
		if !expectedSet[id] {
			return false
		}
	}
	return true
}

func sdkSelectionMap(selections []models.SDKSelection) (map[uuid.UUID]models.SDKSelection, error) {
	out := make(map[uuid.UUID]models.SDKSelection, len(selections))
	for _, selection := range selections {
		if selection.ServiceID == uuid.Nil {
			return nil, workspaceConfigHTTPError{status: http.StatusConflict, message: "sdk_scope_selection_mismatch"}
		}
		if _, exists := out[selection.ServiceID]; exists {
			return nil, workspaceConfigHTTPError{status: http.StatusConflict, message: "sdk_scope_selection_mismatch"}
		}
		out[selection.ServiceID] = selection
	}
	return out, nil
}

func sameSDKServiceVersion(a, b models.SDKSelection) bool {
	if a.ServiceVersionID == uuid.Nil || b.ServiceVersionID == uuid.Nil {
		return false
	}
	return a.ServiceVersionID == b.ServiceVersionID
}

// applyWorkspaceConfigErrorMetadata copies caller-supplied mutation phase and correlation
// metadata from a wrapping workspaceConfigHTTPError onto a converted response envelope.
func applyWorkspaceConfigErrorMetadata(target *workspaceConfigHTTPError, err error) {
	var metadata workspaceConfigHTTPError
	// Preserve phase/commit proof only when err wraps a workspaceConfigHTTPError.
	if errors.As(err, &metadata) {
		target.phase = metadata.phase
		target.operationID = metadata.operationID
		target.requestID = metadata.requestID
		target.commitState = metadata.commitState
		target.recovery = metadata.recovery
		target.traceID = metadata.traceID
	}
}

// writeSDKConfigError preserves safe Registry classification while converging
// SDK failures on the shared control-plane response envelope.
func writeSDKConfigError(w http.ResponseWriter, err error, contexts ...context.Context) {
	// Per-entry operation-grant denials retain full entry/operation/service/span attribution.
	var opDenied *OperationGrantDenialHTTPError
	if errors.As(err, &opDenied) {
		recordControlMutationFailure(err, contexts)
		converted := workspaceConfigHTTPError{
			status:      http.StatusForbidden,
			code:        "operation_grant_denied",
			message:     opDenied.Error(),
			category:    "authorization",
			retryable:   false,
			details:     map[string]any{"missing": opDenied.Missing},
			remediation: "Grant the missing operation access (or service.consume) to both actor and app owner, then re-run plan.",
		}
		applyWorkspaceConfigErrorMetadata(&converted, err)
		writeWorkspaceConfigError(w, converted, contexts...)
		return
	}
	// Authorization errors retain their reviewed permission details and correlation.
	if isConfigAuthorizationError(err) {
		recordControlMutationFailure(err, contexts)
		var metadata workspaceConfigHTTPError
		// Mutation wrappers retain their proven phase and commit state without
		// discarding the authorization boundary's actionable missing permissions.
		if errors.As(err, &metadata) && metadata.phase != "" {
			accesscontrol.WriteAuthorizationMutationError(w, err, metadata.phase, metadata.operationID, metadata.commitState, contexts...)
			return
		}
		accesscontrol.WriteAuthorizationError(w, err, contexts...)
		return
	}
	var proxyErr sdkProxyError
	if errors.As(err, &proxyErr) {
		converted := workspaceConfigHTTPError{
			status:    proxyErr.status,
			code:      "registry_request_failed",
			message:   "The Registry could not complete SDK generation.",
			category:  "dependency",
			retryable: proxyErr.status >= http.StatusInternalServerError,
			details:   map[string]any{"stage": "registry_generation", "http_status": proxyErr.status},
		}
		applyWorkspaceConfigErrorMetadata(&converted, err)
		writeWorkspaceConfigError(w, converted, contexts...)
		return
	}
	writeWorkspaceConfigError(w, err, contexts...)
}
