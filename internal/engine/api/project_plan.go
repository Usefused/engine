package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/canonicaljson"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/Usefused/engine/internal/shared/schemacontract"
	"github.com/Usefused/engine/internal/shared/strictjson"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

const (
	// ProjectEnvelopeVersion identifies the v2 multi-file non-executing project payload.
	ProjectEnvelopeVersion = 2
	// MaxProjectFiles matches CLI and compiler limits on reachable source modules.
	MaxProjectFiles = 64
	// MaxProjectPathBytes bounds each normalized POSIX project-relative file path.
	MaxProjectPathBytes = 256
	// MaxProjectGraphDepth bounds relative import nesting depth to prevent pathological graphs.
	MaxProjectGraphDepth = 16
	// MaxProjectTotalBytes matches Engine's 256 KiB aggregate source cap.
	MaxProjectTotalBytes = 256 * 1024
	// MaxUnifiedAppPlanRequestBytes bounds the incoming JSON envelope around a 256 KiB project.
	MaxUnifiedAppPlanRequestBytes = 512 * 1024
	// MigrationHintMessage guides callers off removed v1 inline buildUnifiedApp authoring.
	v1MigrationHintMessage = "v1 inline buildUnifiedApp({ config }) authoring has been removed; migrate your app to fused/apps/*.ts using `export default app(...)` and submit a v2 project envelope"
)

// ProjectSourceFile carries one UTF-8 project-relative source file inside a v2 envelope.
type ProjectSourceFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// ProjectSourceEnvelope mirrors cli/internal/configfile.ProjectSourceEnvelope field-for-field.
type ProjectSourceEnvelope struct {
	Version    int                 `json:"version"`
	EntryPath  string              `json:"entry_path"`
	Files      []ProjectSourceFile `json:"files"`
	LockDigest string              `json:"lock_digest,omitempty"`
	SourceHash string              `json:"source_hash"`
}

// UnifiedAppPlanRequest accepts either a v2 project envelope or legacy inline config (which is rejected cleanly).
type UnifiedAppPlanRequest struct {
	ConfigKey        string                 `json:"config_key,omitempty"`
	SourceHash       string                 `json:"source_hash,omitempty"`
	OwnerTeamSlug    string                 `json:"owner_team,omitempty"`
	Bucket           string                 `json:"bucket,omitempty"`
	DisabledFeatures []string               `json:"disabled_features,omitempty"`
	Project          *ProjectSourceEnvelope `json:"project,omitempty"`
	Config           json.RawMessage        `json:"config,omitempty"`
}

// compilerDiagnostic mirrors runtime/execution/src/virtual_fs.ts CompilerDiagnostic.
type compilerDiagnostic struct {
	Code     string               `json:"code"`
	Severity string               `json:"severity"`
	Message  string               `json:"message"`
	Span     ManifestV2SourceSpan `json:"span"`
}

type compilerDiscoverIdentity struct {
	Name        string               `json:"name"`
	Version     string               `json:"version"`
	Team        string               `json:"team,omitempty"`
	Idempotency string               `json:"idempotency,omitempty"`
	Description string               `json:"description,omitempty"`
	Span        ManifestV2SourceSpan `json:"span"`
}

type compilerPolicyDecl struct {
	Category         string               `json:"category"`
	TTLMs            *int                 `json:"ttlMs,omitempty"`
	StaleMs          *int                 `json:"staleMs,omitempty"`
	Attempts         *int                 `json:"attempts,omitempty"`
	DurationMs       *int                 `json:"durationMs,omitempty"`
	Scope            string               `json:"scope,omitempty"`
	Key              []string             `json:"key,omitempty"`
	InvalidationDeps []string             `json:"invalidationDeps,omitempty"`
	Span             ManifestV2SourceSpan `json:"span"`
}

type compilerServiceRef struct {
	LocalName         string                          `json:"localName,omitempty"`
	Ref               string                          `json:"ref"`
	ParentRef         string                          `json:"parentRef,omitempty"`
	Version           string                          `json:"version,omitempty"`
	Bucket            string                          `json:"bucket,omitempty"`
	AuthPolicy        map[string]any                  `json:"authPolicy,omitempty"`
	DefaultHeaders    map[string]string               `json:"defaultHeaders,omitempty"`
	DynamicHeaders    map[string]string               `json:"dynamicHeaders,omitempty"`
	Policies          []compilerPolicyDecl            `json:"policies"`
	OperationPolicies map[string][]compilerPolicyDecl `json:"operationPolicies,omitempty"`
	Span              ManifestV2SourceSpan            `json:"span"`
}

type compilerLifecycleDecl struct {
	Phase      string               `json:"phase"`
	ServiceRef string               `json:"serviceRef"`
	Span       ManifestV2SourceSpan `json:"span"`
}

type compilerAppRef struct {
	LocalID string               `json:"localId"`
	Name    string               `json:"name"`
	Version string               `json:"version,omitempty"`
	Team    string               `json:"team,omitempty"`
	Span    ManifestV2SourceSpan `json:"span"`
}

// compilerBucketRef mirrors Pass 1 useBucket(...) declarations emitted by runtime/execution/src/project.ts.
type compilerBucketRef struct {
	LocalName string                `json:"localName,omitempty"`
	Name      string                `json:"name"`
	Span      *ManifestV2SourceSpan `json:"span,omitempty"`
}

type compilerDiscoverResult struct {
	EntryFile       string                    `json:"entryFile"`
	Kind            string                    `json:"kind"`
	Identity        *compilerDiscoverIdentity `json:"identity,omitempty"`
	SourceSetDigest string                    `json:"sourceSetDigest"`
	Imports         map[string][]string       `json:"imports"`
	Services        []compilerServiceRef      `json:"services"`
	Apps            []compilerAppRef          `json:"apps"`
	Buckets         []compilerBucketRef       `json:"buckets,omitempty"`
	Lifecycle       []compilerLifecycleDecl   `json:"lifecycle,omitempty"`
	Policies        []compilerPolicyDecl      `json:"policies"`
	Diagnostics     []compilerDiagnostic      `json:"diagnostics"`
}

type resolvedOperationContract struct {
	ID             string         `json:"id"`
	Operation      string         `json:"operation"`
	StableKey      string         `json:"stableKey"`
	EndpointID     string         `json:"endpointId"`
	Protocol       string         `json:"protocol"`
	ContractDigest string         `json:"contractDigest"`
	Description    string         `json:"description,omitempty"`
	ProtocolMeta   map[string]any `json:"protocolMeta,omitempty"`
	Selectors      map[string]any `json:"selectors,omitempty"`
	Policy         map[string]any `json:"policy,omitempty"`
	InputSchema    map[string]any `json:"inputSchema,omitempty"`
	OutputSchema   map[string]any `json:"outputSchema,omitempty"`
}

type resolvedServiceContract struct {
	LocalID             string                            `json:"localId"`
	ServiceKey          string                            `json:"serviceKey"`
	ServiceID           string                            `json:"serviceId"`
	ServiceVersionID    string                            `json:"serviceVersionId"`
	ContractDigest      string                            `json:"contractDigest"`
	ParentServiceRef    string                            `json:"parentServiceRef,omitempty"`
	ParentLineage       []string                          `json:"parentLineage,omitempty"`
	AuthPolicy          map[string]any                    `json:"authPolicy,omitempty"`
	DefaultHeaders      map[string]string                 `json:"defaultHeaders,omitempty"`
	DynamicHeaders      map[string]string                 `json:"dynamicHeaders,omitempty"`
	BucketRef           string                            `json:"bucketRef,omitempty"`
	CompiledPolicy      map[string]any                    `json:"compiledPolicy,omitempty"`
	Operations          []resolvedOperationContract       `json:"operations"`
	inheritedHookBundle *store.PublishedServiceHookBundle `json:"-"`
}

type resolvedAppExportContract struct {
	InputSchema  map[string]any `json:"inputSchema,omitempty"`
	OutputSchema map[string]any `json:"outputSchema,omitempty"`
}

type resolvedAppContract struct {
	LocalID           string                               `json:"localId"`
	Name              string                               `json:"name"`
	TargetFamilyID    string                               `json:"targetFamilyId"`
	VersionConstraint string                               `json:"versionConstraint"`
	ContractDigest    string                               `json:"contractDigest"`
	Exports           map[string]resolvedAppExportContract `json:"exports"`
}

type compilerAnalyzeResult struct {
	Discovery          compilerDiscoverResult    `json:"discovery"`
	Manifest           json.RawMessage           `json:"manifest"`
	ManifestDigest     string                    `json:"manifestDigest"`
	Diagnostics        []compilerDiagnostic      `json:"diagnostics"`
	EntryTraces        map[string]any            `json:"entryTraces"`
	AdmittedOperations []compilerBundleSelection `json:"admittedOperations"`
	AdmittedAppExports []compilerAdmittedExport  `json:"admittedAppExports"`
}

type compilerBundleSelection struct {
	executionCompilerSelection
	InputSchema  map[string]any `json:"inputSchema,omitempty"`
	OutputSchema map[string]any `json:"outputSchema,omitempty"`
}

type compilerAdmittedExport struct {
	LocalID    string `json:"localId"`
	ExportPath string `json:"exportPath"`
}

type compilerBundleResult struct {
	Code         string `json:"code"`
	BundleDigest string `json:"bundleDigest"`
}

// unifiedAppPlanDiff describes all review-time differences between the candidate
// Manifest v2 and the family's currently promoted version.
type unifiedAppPlanDiff struct {
	BaseAppID               string                      `json:"base_app_id,omitempty"`
	BaseVersion             string                      `json:"base_version,omitempty"`
	CandidateVersion        string                      `json:"candidate_version"`
	PublicOperations        planListDiff                `json:"public_operations"`
	InternalAccess          []planEntryAccess           `json:"internal_access"`
	BackgroundAccess        planBackgroundDiff          `json:"background_access"`
	TriggerIdentityChanges  []planTriggerIdentityChange `json:"trigger_identity_changes"`
	Policy                  []planPolicyEntry           `json:"policy"`
	HiddenFromDirectCallers []string                    `json:"hidden_from_direct_callers"`
	Removals                []string                    `json:"removals"`
	SchemaBreaks            []planSchemaBreak           `json:"schema_breaks"`
	VersionPins             []planVersionPinRow         `json:"version_pins"`
}

type planListDiff struct {
	Added   []string `json:"added"`
	Removed []string `json:"removed"`
	Changed []string `json:"changed"`
}

type planEntryAccess struct {
	EntryID     string   `json:"entry_id"`
	Change      string   `json:"change"`
	AddedOps    []string `json:"added_ops,omitempty"`
	RemovedOps  []string `json:"removed_ops,omitempty"`
	AddedApps   []string `json:"added_apps,omitempty"`
	RemovedApps []string `json:"removed_apps,omitempty"`
}

type planBackgroundDiff struct {
	AddedTriggers    []string `json:"added_triggers"`
	RemovedTriggers  []string `json:"removed_triggers"`
	AddedLifecycle   []string `json:"added_lifecycle"`
	RemovedLifecycle []string `json:"removed_lifecycle"`
}

// planTriggerIdentityChange reports added, removed, or remapped trigger IDs across promoted versions.
type planTriggerIdentityChange struct {
	ID                     string `json:"id"`
	Change                 string `json:"change"`
	PreviousSourceRef      string `json:"previous_source_ref,omitempty"`
	NewSourceRef           string `json:"new_source_ref,omitempty"`
	PreviousEventName      string `json:"previous_event_name,omitempty"`
	NewEventName           string `json:"new_event_name,omitempty"`
	PreviousHandlerEntryID string `json:"previous_handler_entry_id,omitempty"`
	NewHandlerEntryID      string `json:"new_handler_entry_id,omitempty"`
}

type planPolicyEntry struct {
	Service string `json:"service"`
	Field   string `json:"field"`
	Value   any    `json:"value"`
	Source  string `json:"source"`
}

type planSchemaBreak struct {
	ExportPath string `json:"export_path"`
	Field      string `json:"field"`
}

type planVersionPinRow struct {
	Kind        string `json:"kind"`
	Ref         string `json:"ref"`
	PreviousPin string `json:"previous_pin,omitempty"`
	NewPin      string `json:"new_pin,omitempty"`
	Change      string `json:"change"`
}

// runProjectCompilerFunc invokes one pass (discover|analyze|bundle) of the vendored TS compiler.
type runProjectCompilerFunc func(ctx context.Context, mode string, payload []byte) ([]byte, error)

// runCompilerPass defaults to the vendored Node compiler and may be swapped only in package tests.
var runCompilerPass runProjectCompilerFunc = execVendoredProjectCompiler

var relativeImportPattern = regexp.MustCompile(`(?:import|export)\s+(?:[^"']*?\s+from\s+)?["'](\.[^"']+)["']`)

// ComputeCanonicalProjectSourceHash mirrors runtime/execution/src/virtual_fs.ts
// computeSourceSetDigest byte-for-byte using UTF-8 byte-length prefixes.
func ComputeCanonicalProjectSourceHash(files []ProjectSourceFile) string {
	sorted := make([]ProjectSourceFile, len(files))
	copy(sorted, files)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	h := sha256.New()
	for _, f := range sorted {
		// Length-prefix UTF-8 bytes so multi-byte boundaries never collide across Go and Node.
		fmt.Fprintf(h, "%d:%s\n%d:%s\n", len(f.Path), f.Path, len(f.Content), f.Content)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// validateProjectEnvelope enforces canonical path safety, size/count/depth bounds,
// hash integrity, and reachability with zero unused or unsafe files.
func validateProjectEnvelope(env *ProjectSourceEnvelope) (map[string]string, error) {
	// Only v2 multi-file envelopes are accepted by the 3-pass planner.
	if env == nil || env.Version != ProjectEnvelopeVersion {
		return nil, errors.New("project envelope requires version 2")
	}
	// Reject empty or oversized file counts before allocating maps.
	if len(env.Files) == 0 || len(env.Files) > MaxProjectFiles {
		return nil, fmt.Errorf("project envelope must contain between 1 and %d files", MaxProjectFiles)
	}
	fileMap := make(map[string]string, len(env.Files))
	totalBytes := 0
	prevPath := ""
	for i, f := range env.Files {
		// Enforce normalized, safe POSIX paths and valid UTF-8 content.
		if err := validateProjectFilePath(f.Path); err != nil {
			return nil, err
		}
		// Reject unsorted or duplicate paths so source hashing stays canonical.
		if i > 0 && f.Path <= prevPath {
			return nil, fmt.Errorf("project files must be strictly sorted and unique: %q", f.Path)
		}
		// Require valid UTF-8 content to match Node's byte-length digest calculation.
		if !utf8.ValidString(f.Content) {
			return nil, fmt.Errorf("project file %q must be valid UTF-8", f.Path)
		}
		totalBytes += len(f.Content)
		// Enforce the 256 KiB aggregate source cap before invoking the compiler child process.
		if totalBytes > MaxProjectTotalBytes {
			return nil, fmt.Errorf("project aggregate source exceeds %d bytes", MaxProjectTotalBytes)
		}
		fileMap[f.Path] = f.Content
		prevPath = f.Path
	}
	// Entry path must be explicitly present inside the validated file map.
	if _, ok := fileMap[env.EntryPath]; !ok {
		return nil, fmt.Errorf("entry_path %q is missing from project files", env.EntryPath)
	}
	// Require caller-supplied source_hash and verify it matches the canonical length-delimited SHA-256 digest.
	computed := ComputeCanonicalProjectSourceHash(env.Files)
	if strings.TrimSpace(env.SourceHash) == "" {
		return nil, errors.New("project source_hash is required")
	}
	if env.SourceHash != computed {
		return nil, errors.New("project source_hash does not match canonical file digest")
	}
	env.SourceHash = computed
	// Enforce pre-compiler relative import reachability and maximum nesting depth.
	if err := validateProjectImportGraph(env.EntryPath, fileMap); err != nil {
		return nil, err
	}
	return fileMap, nil
}

// validateProjectFilePath rejects unsafe, absolute, traversal, Windows, or overlong paths.
func validateProjectFilePath(raw string) error {
	// Bound path length and reject empty, NUL, or backslash-bearing paths.
	if raw == "" || len(raw) > MaxProjectPathBytes || strings.ContainsAny(raw, "\\\x00") || strings.HasPrefix(raw, "/") {
		return fmt.Errorf("unsafe project file path %q", raw)
	}
	// Reject non-canonical spellings that could collide across filesystems or virtual roots.
	if cleaned := path.Clean(raw); cleaned != raw {
		return fmt.Errorf("project file path must be normalized: %q", raw)
	}
	// Disallow any parent traversal or empty segment.
	for _, seg := range strings.Split(raw, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("project file path contains invalid segment: %q", raw)
		}
	}
	return nil
}

// validateProjectImportGraph checks graph depth <= 16 and rejects unreachable unused files
// before spawning the Node compiler child process.
func validateProjectImportGraph(entry string, files map[string]string) error {
	return checkImportGraphReachability(entry, files, func(current string) []string {
		matches := relativeImportPattern.FindAllStringSubmatch(files[current], -1)
		edges := make([]string, 0, len(matches))
		for _, match := range matches {
			edges = append(edges, match[1])
		}
		return edges
	})
}

// validateDiscoveredImportGraph cross-checks reachability and depth using Pass 1 AST imports
// so commented-out or string-literal relative imports cannot smuggle unreachable files.
func validateDiscoveredImportGraph(entry string, files map[string]string, imports map[string][]string) error {
	// Single-file projects have no relative import graph to cross-check.
	if len(files) <= 1 {
		return nil
	}
	// Multi-file projects must supply Pass 1 AST imports so reachability cannot fail open.
	if imports == nil {
		return errors.New("compiler discover pass omitted AST import graph for multi-file project")
	}
	return checkImportGraphReachability(entry, files, func(current string) []string {
		return imports[current]
	})
}

// checkImportGraphReachability performs a bounded BFS over resolved project-relative import edges.
func checkImportGraphReachability(entry string, files map[string]string, edges func(current string) []string) error {
	depths := map[string]int{entry: 0}
	queue := []string{entry}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		currentDepth := depths[current]
		// Reject excessively deep relative import chains before handing source to tsc.
		if currentDepth > MaxProjectGraphDepth {
			return fmt.Errorf("project import graph depth exceeds %d at %q", MaxProjectGraphDepth, current)
		}
		for _, spec := range edges(current) {
			resolved := spec
			// Resolve raw relative specifiers when edges come from source regex rather than normalized AST paths.
			if _, direct := files[resolved]; !direct {
				resolved = resolveVirtualRelativeFile(current, spec, files)
			}
			// Leave unresolved specifiers for the TS compiler pass to report exact source spans.
			if resolved == "" {
				continue
			}
			if _, seen := depths[resolved]; !seen {
				depths[resolved] = currentDepth + 1
				// Enforce depth cap immediately on newly discovered hops.
				if depths[resolved] > MaxProjectGraphDepth {
					return fmt.Errorf("project import graph depth exceeds %d at %q", MaxProjectGraphDepth, resolved)
				}
				queue = append(queue, resolved)
			}
		}
	}
	// Reject unreferenced files so envelopes carry only code reachable from the declared entry.
	for p := range files {
		if _, reached := depths[p]; !reached {
			return fmt.Errorf("unused file %q is not reachable from entry_path %q", p, entry)
		}
	}
	return nil
}

// resolveVirtualRelativeFile mirrors runtime/execution/src/virtual_fs.ts candidate lookup.
func resolveVirtualRelativeFile(fromPath, specifier string, files map[string]string) string {
	dir := path.Dir(fromPath)
	base := path.Clean(specifier)
	// Join against the containing directory unless the entry lives at root.
	if dir != "." {
		base = path.Clean(dir + "/" + specifier)
	}
	// Reject traversal outside the virtual project root.
	if strings.HasPrefix(base, "..") || strings.HasPrefix(base, "/") {
		return ""
	}
	for _, cand := range []string{base, base + ".ts", base + ".mts", base + ".tsx", base + "/index.ts"} {
		if _, ok := files[cand]; ok {
			return cand
		}
	}
	return ""
}

// handleUnifiedAppProjectPlan executes the v2 3-pass compiler flow and persists an immutable review plan.
func handleUnifiedAppProjectPlan(
	w http.ResponseWriter,
	r *http.Request,
	configStore store.ConfigRepository,
	s store.Store,
	registryClient sandbox.RegistryClient,
	defaultEngineURL string,
) {
	ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.unified_app_project.plan")
	defer span.End()

	actor, ok := requireConfigActor(w, ctx, span, "plan_admission")
	// Reject unauthenticated plan requests before decoding project source.
	if !ok {
		return
	}
	req, err := decodeUnifiedAppPlanRequest(w, r)
	// Reject malformed, oversized, mutually ambiguous, or v1 inline requests loudly.
	if err != nil {
		writeSDKConfigError(w, withWorkspaceConfigErrorMetadata(err, "plan_admission", "", "not_committed"), ctx)
		return
	}
	resp, err := planUnifiedAppProject(ctx, configStore, s, actor, req, registryClient, r.Header.Get("X-API-Key"), defaultEngineURL)
	// Return structured errors (including 403 operation_grant_denied with zero plan persisted).
	if err != nil {
		span.SetStatus(codes.Error, "project_plan_failed")
		writeSDKConfigError(w, withWorkspaceConfigErrorMetadata(err, "plan_admission", "", "not_committed"), ctx)
		return
	}
	span.SetAttributes(attribute.String("outcome", "success"))
	writeJSON(w, resp)
}

// decodeUnifiedAppPlanRequest enforces mutual exclusivity and emits explicit migration guidance for v1 configs.
func decodeUnifiedAppPlanRequest(w http.ResponseWriter, r *http.Request) (UnifiedAppPlanRequest, error) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxUnifiedAppPlanRequestBytes))
	// Reject empty or oversized envelopes before allocating JSON state.
	if err != nil || len(raw) == 0 {
		return UnifiedAppPlanRequest{}, workspaceConfigHTTPError{status: http.StatusBadRequest, message: "invalid request body"}
	}
	var req UnifiedAppPlanRequest
	// Enforce strict JSON decoding so unknown control fields cannot slip through silently.
	if err := strictjson.Decode(raw, &req, "unified app plan request"); err != nil {
		return UnifiedAppPlanRequest{}, workspaceConfigHTTPError{status: http.StatusBadRequest, message: "invalid request body"}
	}
	hasProject := req.Project != nil
	hasConfig := len(bytes.TrimSpace(req.Config)) > 0 && string(bytes.TrimSpace(req.Config)) != "null"
	// Reject ambiguous requests providing both v2 project and inline config simultaneously.
	if hasProject && hasConfig {
		return UnifiedAppPlanRequest{}, workspaceConfigHTTPError{status: http.StatusBadRequest, message: "project and config are mutually exclusive"}
	}
	// Reject legacy inline config authoring with a clear migration error pointing to fused/apps/*.ts.
	if hasConfig {
		return UnifiedAppPlanRequest{}, workspaceConfigHTTPError{status: http.StatusBadRequest, message: v1MigrationHintMessage}
	}
	// Require a v2 project envelope when no inline config was supplied.
	if !hasProject {
		return UnifiedAppPlanRequest{}, workspaceConfigHTTPError{status: http.StatusBadRequest, message: "project envelope is required; " + v1MigrationHintMessage}
	}
	return req, nil
}

// planUnifiedAppProject orchestrates Pass 1 (discover), Engine contract/default resolution,
// Pass 2 (analyze), grant checks, promoted-version diff, Pass 3 (bundle), and QuickJS WASM inspection.
func planUnifiedAppProject(
	ctx context.Context,
	configStore store.ConfigRepository,
	s store.Store,
	actor accesscontrol.Actor,
	req UnifiedAppPlanRequest,
	registryOpts ...any,
) (map[string]any, error) {
	var registryClient sandbox.RegistryClient
	var apiKey, defaultEngineURL string
	// Preserve variadic compatibility for internal unit tests while wiring Registry/URL in production handlers.
	if len(registryOpts) > 0 {
		registryClient, _ = registryOpts[0].(sandbox.RegistryClient)
	}
	if len(registryOpts) > 1 {
		apiKey, _ = registryOpts[1].(string)
	}
	if len(registryOpts) > 2 {
		defaultEngineURL, _ = registryOpts[2].(string)
	}
	fileMap, err := validateProjectEnvelope(req.Project)
	if err != nil {
		return nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()}
	}
	// Reject caller-supplied source_hash hints that disagree with Engine's recomputed digest.
	if trimmedHash := strings.TrimSpace(req.SourceHash); trimmedHash != "" && trimmedHash != req.Project.SourceHash {
		return nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: "source_hash disagrees with recomputed project source digest"}
	}

	// Pass 1: Discover identity, service/app dependencies, and lowered policies without executing author code.
	discovery, err := runDiscoverPass(ctx, fileMap, req.Project.EntryPath, req.DisabledFeatures)
	if err != nil {
		return nil, err
	}
	// Cross-check import reachability against Pass 1 AST edges rather than trusting regex preflight alone.
	if err := validateDiscoveredImportGraph(req.Project.EntryPath, fileMap, discovery.Imports); err != nil {
		return nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()}
	}
	if err := validateDiscoverHints(req, discovery); err != nil {
		return nil, err
	}
	effectiveBucket, err := resolveProjectPlanBucketName(req.Bucket, discovery.Buckets)
	// Reject ambiguous or conflicting useBucket(...) declarations before ownership, RBAC, or plan persistence runs.
	if err != nil {
		return nil, err
	}
	req.Bucket = effectiveBucket

	configKey := resolveProjectConfigKey(req, discovery)
	teamSlug := strings.TrimSpace(req.OwnerTeamSlug)
	// Default owner team to the authored team literal when --owner-team was omitted.
	if teamSlug == "" && discovery.Identity != nil {
		teamSlug = strings.TrimSpace(discovery.Identity.Team)
	}
	currentState, err := loadOptionalConfigState(ctx, configStore, configKey)
	if err != nil {
		return nil, err
	}
	owner, err := resolveConfigPlanOwner(ctx, s, currentState, actor, teamSlug)
	if err != nil {
		return nil, err
	}

	// Resolve activated services, published service(...) defaults, and promoted useApp(...) public exports.
	resolvedServices, policyEntries, svcSelections, contractBindings, err := resolveProjectServices(ctx, s, discovery)
	if err != nil {
		return nil, err
	}
	resolvedApps, appBindings, err := resolveProjectApps(ctx, s, actor.AccountID, discovery)
	if err != nil {
		return nil, err
	}

	// Pass 2: Full AST call-graph analysis emitting Manifest v2 and source-span chains.
	analysis, manifest, err := runAnalyzePass(ctx, fileMap, req.Project.EntryPath, req.DisabledFeatures, resolvedServices, resolvedApps)
	if err != nil {
		return nil, err
	}
	// Populate provider descriptions onto exported native entries when omitted by the author.
	if err := enrichNativeManifestEntries(analysis, manifest, resolvedServices); err != nil {
		// Propagate manifest re-serialization errors rather than planning against stale bytes.
		return nil, err
	}
	// Merge non-overridden useConnect/useWebhook lifecycle hooks inherited from published service(...) extensions.
	inheritedHookScripts, err := mergeInheritedPublishedServiceHooks(ctx, analysis, manifest, resolvedServices, req.DisabledFeatures)
	// Abort before grant checks if any inherited published hook bundle fails compilation.
	if err != nil {
		return nil, err
	}
	// Validate strict Manifest v2 rules on Engine before evaluating grants or bundling.
	parsedManifest, err := ParseUnifiedAppManifestV2(analysis.Manifest)
	// Surface Manifest v2 structural or schema violations as 400 Bad Request.
	if err != nil {
		return nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()}
	}
	// Reject stepRecovery: true (or snapshot: true) on unsupported SOAP, SSE, or paginated calls,
	// and surface explicit warnings when stepRecovery is disabled.
	planWarnings, err := checkStepRecoveryEligibility(parsedManifest, resolvedServices)
	if err != nil {
		return nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()}
	}
	// Reject malformed or ineligible cache policies at plan time before grant checks or bundling.
	if err := checkCachePolicyEligibility(parsedManifest, resolvedServices); err != nil {
		return nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()}
	}

	// Enforce live two-tier per-entry operation grants; denials return 403 with zero plan/receipt persisted.
	_, opGrantReqs, _, err := extractManifestV2OperationGrantRequirements(analysis.Manifest)
	if err != nil {
		return nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()}
	}
	approvalRev, err := preflightOperationGrants(ctx, s, actor, owner, opGrantReqs)
	if err != nil {
		return nil, err
	}

	// Pass 3: Bundle v2 project without invoking author code, attach any inherited published-service hooks,
	// and inspect in QuickJS WASM BEFORE computing promoted-version schema diffs or persisting the plan.
	bundle, err := runBundlePass(ctx, fileMap, req.Project.EntryPath, analysis, resolvedApps)
	// Surface TypeScript or esbuild bundling diagnostics immediately before QuickJS inspection.
	if err != nil {
		return nil, err
	}
	// Splice non-overridden published-service lifecycle hook handlers into the bundle prior to QuickJS inspection.
	if len(inheritedHookScripts) > 0 {
		attachInheritedHooksToBundle(bundle, inheritedHookScripts)
	}
	inspectedRaw, err := sandbox.InspectCapabilityBundle(ctx, []byte(bundle.Code))
	// Translate QuickJS runtime evaluation failures into structured bundle-inspection errors.
	if err != nil {
		return nil, unifiedAppBundleInspectionError(err)
	}
	// Verify every entry edge AND the union of all operations against Engine-resolved pins.
	if err := validateCompiledExecutionPinsV2(inspectedRaw, analysis.AdmittedOperations, manifest); err != nil {
		return nil, err
	}
	// Hydrate real QuickJS-extracted Zod schemas and canonical publicContractDigest onto manifest and analysis
	// so diffing, plan response, desired state, and the sealed bundle share one identical public contract.
	hydratedManifest, canonicalInspected, hydratedDigest, err := hydrateManifestFromInspectedBundle(inspectedRaw)
	// Fail closed if the QuickJS-inspected manifest fails strict Manifest v2 canonicalization.
	if err != nil {
		return nil, err
	}
	manifest = hydratedManifest
	analysis.Manifest = canonicalInspected
	analysis.ManifestDigest = hydratedDigest

	// Check same-version immutability and compute promoted-version comparison diff against real Zod & native schemas.
	diff, err := computeProjectPlanDiff(ctx, s, actor.AccountID, manifest, policyEntries, req.Project.SourceHash)
	// Surface immutable same-version conflicts or promoted baseline lookup errors before persisting the plan.
	if err != nil {
		return nil, err
	}

	// Extract and canonicalize optional multi-language SDK delivery targets.
	var sdkLanguages []string
	if manifest.Delivery.SDK != nil && len(manifest.Delivery.SDK.Languages) > 0 {
		sdkLanguages, err = normalizeSDKLanguages(manifest.Delivery.SDK.Languages)
		if err != nil {
			return nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()}
		}
		// Ensure Registry generation contract pins ONLY for exported native operations, never private calls.
		nativeBindings := exportedNativeOperationBindings(manifest, contractBindings)
		if len(nativeBindings) > 0 && registryClient != nil {
			planningClient, planErr := localSnapshotPlanningClient(s, registryClient, true)
			// Fail closed if the local snapshot planning client cannot be constructed for exported native bindings.
			if planErr != nil {
				return nil, fmt.Errorf("initialize local snapshot planning client for exported native bindings: %w", planErr)
			}
			// Enforce generation pin acquisition only when the planning client manages local contract snapshots.
			if local, ok := planningClient.(*generationPlanningClient); ok {
				local.setGenerationTargetBindings(nativeBindings)
				if err := local.ensureGenerationPins(ctx, sdkBindingVersionRefs(nativeBindings), apiKey); err != nil {
					return nil, generationPinPlanError(err, workspaceConfigHTTPError{status: http.StatusConflict, message: err.Error()})
				}
				// Refresh contractBindings after pin acquisition so newly attached GenerationContractHash values
				// are persisted into the plan instead of the pre-pin empty hashes loaded by resolveProjectServices.
				refreshed, refreshErr := local.contracts.ListGenerationContractBindings(ctx, sdkBindingVersionRefs(contractBindings), false)
				// Surface binding refresh failures as 503 rather than silently persisting stale empty pins.
				if refreshErr != nil {
					return nil, workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: "failed to refresh service contract bindings"}
				}
				contractBindings = refreshed
			}
		}
	}

	// Persist reviewed plan payload with project envelope and sealed compiler artifact.
	plan, err := persistProjectPlan(ctx, configStore, s, actor, owner, configKey, currentState, req, manifest, analysis, bundle, canonicalInspected, svcSelections, contractBindings, appBindings, approvalRev, sdkLanguages, defaultEngineURL, planWarnings)
	if err != nil {
		return nil, err
	}

	return map[string]any{
		"plan_id":              plan.ID.String(),
		"owner_type":           planOwnerType(plan),
		"config_key":           plan.ConfigKey,
		"source_hash":          plan.SourceHash,
		"base_generation":      plan.BaseGeneration,
		"required_permissions": plan.RequiredPermissions,
		"manifest":             manifest,
		"manifest_digest":      analysis.ManifestDigest,
		"bundle_digest":        bundle.BundleDigest,
		"diff":                 diff,
		"diagnostics":          analysis.Diagnostics,
		"warnings":             planWarnings,
		"summary": map[string]any{
			"name":          manifest.App.Name,
			"version":       manifest.App.Version,
			"export_count":  len(manifest.Exports),
			"entry_count":   len(manifest.Entries),
			"service_count": len(manifest.Services),
		},
	}, nil
}

// runDiscoverPass executes compiler Pass 1 (--mode discover) and enforces an app() root declaration.
func runDiscoverPass(ctx context.Context, files map[string]string, entryFile string, disabled []string) (*compilerDiscoverResult, error) {
	result, err := runProjectDiscoverPassRaw(ctx, files, entryFile, disabled)
	// Propagate compiler infrastructure failures and source diagnostics unchanged.
	if err != nil {
		return nil, err
	}
	// Reject non-app top-level declarations (including legacy v1 bundles) with migration guidance.
	if result.Kind != "app" || result.Identity == nil {
		return nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: v1MigrationHintMessage}
	}
	return result, nil
}

// runProjectDiscoverPassRaw executes compiler Pass 1 (--mode discover) for either app() or service() project roots.
func runProjectDiscoverPassRaw(ctx context.Context, files map[string]string, entryFile string, disabled []string) (*compilerDiscoverResult, error) {
	payload, err := json.Marshal(map[string]any{
		"files":            files,
		"entryFile":        entryFile,
		"disabledFeatures": disabled,
	})
	if err != nil {
		return nil, err
	}
	out, passErr := runCompilerPass(ctx, "discover", payload)
	var result compilerDiscoverResult
	// Even when the compiler exits nonzero it writes structured JSON diagnostics to stdout;
	// if stdout is empty or non-JSON, preserve the underlying pass error (503/504/context).
	if len(out) == 0 || json.Unmarshal(out, &result) != nil {
		if passErr != nil {
			return nil, passErr
		}
		return nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: "unified app discover pass failed"}
	}
	// Reject any error-level diagnostic before resolving workspace contracts.
	if hasErrorDiagnostics(result.Diagnostics) {
		return nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: formatCompilerDiagnostics(result.Diagnostics)}
	}
	// Preserve nonzero compiler infrastructure/exit errors when stdout parsed as JSON without error diagnostics.
	if passErr != nil {
		return nil, passErr
	}
	return &result, nil
}

// runAnalyzePass executes compiler Pass 2 (--mode analyze) returning Manifest v2 and span traces.
func runAnalyzePass(
	ctx context.Context,
	files map[string]string,
	entryFile string,
	disabled []string,
	resolvedServices []resolvedServiceContract,
	resolvedApps []resolvedAppContract,
) (*compilerAnalyzeResult, *UnifiedAppManifestV2, error) {
	payload, err := json.Marshal(map[string]any{
		"files":            files,
		"entryFile":        entryFile,
		"disabledFeatures": disabled,
		"resolvedServices": resolvedServices,
		"resolvedApps":     resolvedApps,
	})
	if err != nil {
		return nil, nil, err
	}
	out, passErr := runCompilerPass(ctx, "analyze", payload)
	var result compilerAnalyzeResult
	// Parse structured diagnostics even on nonzero compiler exits; preserve infrastructure/timeout errors
	// when the compiler produced no parseable diagnostics on stdout.
	if len(out) == 0 || json.Unmarshal(out, &result) != nil {
		if passErr != nil {
			return nil, nil, passErr
		}
		return nil, nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: "unified app analyze pass failed"}
	}
	// Reject any error-level diagnostic before parsing the analyzed manifest.
	if hasErrorDiagnostics(result.Diagnostics) {
		return nil, nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: formatCompilerDiagnostics(result.Diagnostics)}
	}
	// Preserve nonzero compiler infrastructure/exit errors when stdout parsed as JSON without error diagnostics.
	if passErr != nil {
		return nil, nil, passErr
	}
	manifest, err := ParseUnifiedAppManifestV2(result.Manifest)
	if err != nil {
		return nil, nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()}
	}
	return &result, manifest, nil
}

// runBundlePass executes compiler Pass 3 (--mode bundle) without invoking authored code.
func runBundlePass(
	ctx context.Context,
	files map[string]string,
	entryFile string,
	analysis *compilerAnalyzeResult,
	resolvedApps []resolvedAppContract,
) (*compilerBundleResult, error) {
	appByLocal := make(map[string]resolvedAppContract, len(resolvedApps))
	for _, appDep := range resolvedApps {
		appByLocal[appDep.LocalID] = appDep
	}
	selectedExports := make([]map[string]any, 0, len(analysis.AdmittedAppExports))
	for _, exp := range analysis.AdmittedAppExports {
		entry := map[string]any{"localId": exp.LocalID, "exportPath": exp.ExportPath}
		// Attach target public schemas when resolved so the bundler emits strict TS types.
		if dep, ok := appByLocal[exp.LocalID]; ok {
			if schemas, found := dep.Exports[exp.ExportPath]; found {
				if schemas.InputSchema != nil {
					entry["inputSchema"] = schemas.InputSchema
				}
				if schemas.OutputSchema != nil {
					entry["outputSchema"] = schemas.OutputSchema
				}
			}
		}
		selectedExports = append(selectedExports, entry)
	}
	var manifestObj any
	_ = json.Unmarshal(analysis.Manifest, &manifestObj)
	payload, err := json.Marshal(map[string]any{
		"files":              files,
		"entryFile":          entryFile,
		"selectedOperations": analysis.AdmittedOperations,
		"selectedAppExports": selectedExports,
		"manifest":           manifestObj,
		"sourceSetDigest":    analysis.Discovery.SourceSetDigest,
	})
	if err != nil {
		return nil, err
	}
	out, passErr := runCompilerPass(ctx, "bundle", payload)
	if passErr != nil {
		return nil, passErr
	}
	var result compilerBundleResult
	if err := json.Unmarshal(out, &result); err != nil || result.Code == "" || result.BundleDigest == "" {
		return nil, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "unified app bundle pass returned invalid output"}
	}
	// Independently verify bundle digest matches emitted JavaScript bytes.
	if result.BundleDigest != store.UnifiedAppBundleDigest([]byte(result.Code)) {
		return nil, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "unified app bundle digest mismatch"}
	}
	return &result, nil
}

// execVendoredProjectCompiler executes runtime/execution/dist/src/cli.js in a bounded child process.
func execVendoredProjectCompiler(ctx context.Context, mode string, payload []byte) ([]byte, error) {
	release, err := admitExecutionCompile(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	compiler := resolveCompilerBinaryPath()
	compileCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	cmd := exec.CommandContext(compileCtx, "node", "--max-old-space-size=256", compiler, "--mode", mode, "--input", "-")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	cmd.Stdin = bytes.NewReader(payload)
	var stdout bytes.Buffer
	stderr := &executionCompilerOutput{}
	cmd.Stdout = &stdout
	cmd.Stderr = stderr
	runErr := cmd.Run()
	// Always return stdout when non-empty so callers can inspect structured compiler diagnostics.
	if runErr != nil {
		if stdout.Len() > 0 && json.Valid(stdout.Bytes()) {
			return stdout.Bytes(), runErr
		}
		return nil, executionCompilerFailure(compileCtx, runErr, stderr.bytes)
	}
	return stdout.Bytes(), nil
}

// resolveCompilerBinaryPath finds the pinned compiler entrypoint for packaged and local development runs.
func resolveCompilerBinaryPath() string {
	if configured := strings.TrimSpace(os.Getenv("FUSED_EXECUTION_COMPILER")); configured != "" {
		return configured
	}
	const packaged = "/app/runtime/execution/dist/src/cli.js"
	if _, err := os.Stat(packaged); err == nil {
		return packaged
	}
	return "runtime/execution/dist/src/cli.js"
}

// validateDiscoverHints rejects disagreements between CLI flags/hints and authored source identity.
func validateDiscoverHints(req UnifiedAppPlanRequest, discovery *compilerDiscoverResult) error {
	// Reject explicit --owner-team flags that disagree with authored app({ team }).
	if reqTeam := strings.TrimSpace(req.OwnerTeamSlug); reqTeam != "" && discovery.Identity.Team != "" && reqTeam != discovery.Identity.Team {
		return workspaceConfigHTTPError{status: http.StatusBadRequest, message: fmt.Sprintf("owner_team %q disagrees with authored team %q", reqTeam, discovery.Identity.Team)}
	}
	// Require config_key to match the authored app name (optionally version-qualified) when callers supply an explicit key hint.
	versionedKey := "unified_app:" + discovery.Identity.Name + ":" + discovery.Identity.Version
	if reqKey := strings.TrimSpace(req.ConfigKey); reqKey != "" && reqKey != versionedKey && reqKey != "unified_app:"+discovery.Identity.Name && reqKey != discovery.Identity.Name {
		return workspaceConfigHTTPError{status: http.StatusBadRequest, message: fmt.Sprintf("config_key %q disagrees with authored app name %q", reqKey, discovery.Identity.Name)}
	}
	// Require valid SemVer app version tags matching immutable family versioning rules.
	if !validAppVersion(discovery.Identity.Version) {
		return workspaceConfigHTTPError{status: http.StatusBadRequest, message: "app version must be valid SemVer"}
	}
	return nil
}

// resolveProjectConfigKey derives the canonical versioned Engine config key for a v2 app project
// so applying multiple immutable versions of the same app does not collide on fused_apps UNIQUE (account_id, config_key).
func resolveProjectConfigKey(req UnifiedAppPlanRequest, discovery *compilerDiscoverResult) string {
	if key := strings.TrimSpace(req.ConfigKey); key != "" {
		return key
	}
	return "unified_app:" + discovery.Identity.Name + ":" + discovery.Identity.Version
}

// resolveProjectPlanBucketName reconciles an optional HTTP/CLI bucket hint with Pass 1 useBucket(...)
// declarations so a single authored bucket drives bucket.use RBAC and persistence while conflicts fail closed.
func resolveProjectPlanBucketName(requestBucket string, discovered []compilerBucketRef) (string, error) {
	reqBucket := strings.TrimSpace(requestBucket)
	seen := make(map[string]struct{}, len(discovered))
	distinct := make([]string, 0, len(discovered))
	for _, ref := range discovered {
		name := strings.TrimSpace(ref.Name)
		// Skip empty or duplicate useBucket(...) entries so repeated references to one bucket stay unambiguous.
		if name == "" {
			continue
		}
		if _, exists := seen[name]; exists {
			continue
		}
		seen[name] = struct{}{}
		distinct = append(distinct, name)
	}
	sort.Strings(distinct)

	// Reject multiple distinct useBucket(...) references when no explicit default bucket disambiguates routing.
	if len(distinct) > 1 && reqBucket == "" {
		return "", workspaceConfigHTTPError{
			status:  http.StatusBadRequest,
			message: "multiple useBucket(...) declarations require an explicit default bucket",
		}
	}
	// Fail closed whenever an explicit CLI/request bucket does not match any authored useBucket(...) declaration.
	if reqBucket != "" && len(distinct) > 0 && !slices.Contains(distinct, reqBucket) {
		// Emit a targeted single-bucket message when only one useBucket(...) was authored.
		if len(distinct) == 1 {
			return "", workspaceConfigHTTPError{
				status:  http.StatusBadRequest,
				message: fmt.Sprintf("bucket %q disagrees with authored useBucket(%q)", reqBucket, distinct[0]),
			}
		}
		return "", workspaceConfigHTTPError{
			status:  http.StatusBadRequest,
			message: fmt.Sprintf("bucket %q disagrees with authored useBucket(...) declarations (%s)", reqBucket, strings.Join(distinct, ", ")),
		}
	}
	// Honor an explicit request bucket when supplied (including disambiguating multiple named buckets).
	if reqBucket != "" {
		return reqBucket, nil
	}
	// Promote a sole authored useBucket(...) declaration as the default bucket for RBAC and persistence.
	if len(distinct) == 1 {
		return distinct[0], nil
	}
	return "", nil
}

// loadOptionalConfigState loads an existing config state; GetConfigState returns (nil, nil) on miss,
// so any non-nil error represents a real storage failure.
func loadOptionalConfigState(ctx context.Context, configStore store.ConfigRepository, configKey string) (*store.ConfigState, error) {
	state, err := configStore.GetConfigState(ctx, configKey)
	if err != nil {
		return nil, err
	}
	return state, nil
}

// resolveProjectServices resolves visible activated services, published service(...) defaults,
// merged execution policies with source-layer attribution, SDK selections, and apply-time contract bindings.
func resolveProjectServices(
	ctx context.Context,
	s store.Store,
	discovery *compilerDiscoverResult,
) ([]resolvedServiceContract, []planPolicyEntry, []models.SDKSelection, []sdkContractBinding, error) {
	if len(discovery.Services) == 0 {
		return []resolvedServiceContract{}, nil, []models.SDKSelection{}, nil, nil
	}
	extRepo, _ := s.(store.ServiceExtensionStore)
	endpointRepo, ok := s.(store.ServiceContractEndpointSelectionBatchStore)
	// Refuse to plan service-referencing apps when immutable contract storage is unavailable.
	if !ok {
		return nil, nil, nil, nil, workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: "service contract lookup is unavailable"}
	}
	metaRepo, _ := s.(store.ServiceContractMetadataBatchStore)
	contractRepo, _ := s.(store.GenerationContractStore)

	out := make([]resolvedServiceContract, 0, len(discovery.Services))
	policyEntries := make([]planPolicyEntry, 0)
	selections := make([]models.SDKSelection, 0, len(discovery.Services))
	contractRefs := make([]sandbox.ServiceVersionRef, 0, len(discovery.Services))
	fallbackBindings := make([]sdkContractBinding, 0, len(discovery.Services))

	for idx, svcRef := range discovery.Services {
		localID := svcRef.LocalName
		if localID == "" {
			localID = fmt.Sprintf("svc_%d", idx)
		}
		var published *store.PublishedService
		// Check fused_published_services first when an extension store is available;
		// only ErrPublishedServiceNotFound falls through to activated workspace service lookup.
		if extRepo != nil {
			found, err := extRepo.ResolveLatestCompatiblePublishedService(ctx, svcRef.Ref, svcRef.Version)
			if err != nil && !errors.Is(err, store.ErrPublishedServiceNotFound) {
				// Surface malformed published service metadata as a client error; treat other store failures as transient outages.
				if errors.Is(err, store.ErrInvalidPublishedService) {
					return nil, nil, nil, nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()}
				}
				return nil, nil, nil, nil, workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: fmt.Sprintf("failed to resolve published service %q", svcRef.Ref)}
			}
			published = found
		}
		var serviceID, serviceVersionID uuid.UUID
		var serviceKey, serviceVersion string
		// Anchor published extensions to their immutable parent service and version IDs.
		if published != nil {
			serviceID = published.ParentServiceID
			serviceVersionID = published.ParentServiceVersionID
			serviceKey = svcRef.Ref
			// Resolve the human-readable version label for apply-time contract binding lookup.
			ver, err := workspaceServiceVersionLabel(ctx, s, serviceID, serviceVersionID)
			if err != nil {
				// Map missing/inactive parent versions to 400 and storage outages to 503.
				if errors.Is(err, errWorkspaceServiceVersionNotActive) {
					return nil, nil, nil, nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: fmt.Sprintf("parent version for published service %q is not active in this workspace", svcRef.Ref)}
				}
				return nil, nil, nil, nil, workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: fmt.Sprintf("failed to resolve parent version for published service %q", svcRef.Ref)}
			}
			serviceVersion = ver
		} else {
			lookupKey := svcRef.Ref
			// Resolve derived services through their declared parent service key in the workspace catalog.
			if svcRef.ParentRef != "" {
				lookupKey = svcRef.ParentRef
			}
			ids, err := s.ResolveWorkspaceServiceIDsByKeys(ctx, []string{lookupKey})
			// Surface store errors as 503 instead of misreporting them as unavailable services.
			if err != nil {
				return nil, nil, nil, nil, workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: fmt.Sprintf("failed to resolve service %q in this workspace", svcRef.Ref)}
			}
			// Fail loudly when a referenced service is absent or not activated in the workspace.
			if ids[lookupKey] == uuid.Nil {
				return nil, nil, nil, nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: fmt.Sprintf("service %q is not available in this workspace", svcRef.Ref)}
			}
			serviceID = ids[lookupKey]
			versionID, versionLabel, err := latestActivatedServiceVersion(ctx, s, serviceID)
			if err != nil {
				// Reserve 400 for services lacking an active version; propagate storage failures as 503.
				if errors.Is(err, errNoActiveServiceVersion) {
					return nil, nil, nil, nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: fmt.Sprintf("service %q has no active version", svcRef.Ref)}
				}
				return nil, nil, nil, nil, workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: fmt.Sprintf("failed to load active version for service %q", svcRef.Ref)}
			}
			serviceVersionID = versionID
			serviceVersion = versionLabel
			serviceKey = lookupKey
		}

		ops, opNames, endpointIDs, contractDigest, err := loadServiceSnapshotOperations(
			ctx, endpointRepo, metaRepo, fmt.Sprintf("service %q", svcRef.Ref), localID, serviceID, serviceVersionID, published,
		)
		// Abort planning when immutable endpoint or metadata snapshots cannot be loaded.
		if err != nil {
			return nil, nil, nil, nil, err
		}

		// Merge policy layers in precedence order: parent/published defaults -> global app -> service ref.
		resolvedPol, layerEntries, err := mergeServicePolicyLayers(svcRef.Ref, published, discovery.Policies, svcRef)
		// Reject invalid header, retry, or timeout overrides as 400 Bad Request.
		if err != nil {
			return nil, nil, nil, nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()}
		}
		effectiveDefaultHeaders, effectiveDynamicHeaders, effectiveAuthPolicy, extraPolicyEntries := mergePublishedServiceExtensions(
			svcRef.Ref, published, discovery.Policies, svcRef, resolvedPol.DefaultHeaders,
		)
		policyEntries = append(policyEntries, layerEntries...)
		policyEntries = append(policyEntries, extraPolicyEntries...)
		sortPlanPolicyEntries(policyEntries)

		var publishedCache map[string]any
		// Seed published cache defaults when present so analyze.ts preserves them unless overridden locally.
		if published != nil && len(published.CachePolicy) > 0 {
			publishedCache = published.CachePolicy
		}
		binding := resolvedServiceContract{
			LocalID:          localID,
			ServiceKey:       serviceKey,
			ServiceID:        serviceID.String(),
			ServiceVersionID: serviceVersionID.String(),
			ContractDigest:   contractDigest,
			ParentServiceRef: svcRef.ParentRef,
			AuthPolicy:       effectiveAuthPolicy,
			DefaultHeaders:   effectiveDefaultHeaders,
			DynamicHeaders:   effectiveDynamicHeaders,
			CompiledPolicy:   buildServiceCompiledPolicy(resolvedPol, publishedCache),
			BucketRef:        svcRef.Bucket,
			Operations:       ops,
		}
		// Record the published extension lineage and attach any published lifecycle hook bundle for inheritance.
		if published != nil {
			binding.ParentLineage = []string{published.ServiceRef + "@" + published.Version}
			// Carry forward the published HookBundle only when it declares at least one lifecycle hook.
			if published.HookBundle != nil && len(published.HookBundle.Declarations) > 0 {
				binding.inheritedHookBundle = published.HookBundle
			}
		}
		out = append(out, binding)
		selections = append(selections, models.SDKSelection{
			SchemaVersion:    models.AppSelectionSchemaVersion,
			ServiceID:        serviceID,
			ServiceVersionID: serviceVersionID,
			OperationNames:   opNames,
			EndpointIDs:      endpointIDs,
		})
		contractRefs = append(contractRefs, sandbox.ServiceVersionRef{ServiceID: serviceID, Version: serviceVersion})
		fallbackBindings = append(fallbackBindings, sdkContractBinding{
			ServiceID:        serviceID,
			ServiceVersionID: serviceVersionID,
			Version:          serviceVersion,
		})
	}
	contractBindings := fallbackBindings
	// Populate exact revision/hash contract bindings so apply rechecks optimistic concurrency
	// and workspace admission through the same path as SDK/MCP plans.
	if contractRepo != nil && len(contractRefs) > 0 {
		loaded, err := contractRepo.ListGenerationContractBindings(ctx, contractRefs, false)
		if err != nil {
			return nil, nil, nil, nil, workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: "failed to load service contract bindings"}
		}
		contractBindings = loaded
	}
	return out, policyEntries, selections, contractBindings, nil
}

var (
	// Returned when a pinned parent service version ID is missing from activated workspace versions.
	errWorkspaceServiceVersionNotActive = errors.New("service version not active in workspace")
	// Returned when a service has no activated workspace version available for latest-version resolution.
	errNoActiveServiceVersion = errors.New("no active service version found")
)

// workspaceServiceVersionLabel returns the version string corresponding to an activated serviceVersionID.
func workspaceServiceVersionLabel(ctx context.Context, s store.Store, serviceID, serviceVersionID uuid.UUID) (string, error) {
	versionsBySvc, err := s.ListWorkspaceServiceVersionsForServices(ctx, []uuid.UUID{serviceID})
	// Propagate store read failures so callers distinguish outages from inactive versions.
	if err != nil {
		return "", err
	}
	for _, v := range versionsBySvc[serviceID] {
		// Match by immutable version ID rather than mutable label strings.
		if v.ServiceVersionID == serviceVersionID {
			return v.Version, nil
		}
	}
	return "", errWorkspaceServiceVersionNotActive
}

// latestActivatedServiceVersion selects the newest enabled service version ID and label in the workspace.
func latestActivatedServiceVersion(ctx context.Context, s store.Store, serviceID uuid.UUID) (uuid.UUID, string, error) {
	services, err := s.ListWorkspaceServices(ctx, nil)
	// Propagate store read failures so callers distinguish outages from missing activations.
	if err != nil {
		return uuid.Nil, "", err
	}
	for _, svc := range services {
		// Require a concrete version ID so downstream contract pinning never receives uuid.Nil.
		if svc.ServiceID == serviceID && svc.ServiceVersionID != uuid.Nil {
			return svc.ServiceVersionID, svc.Version, nil
		}
	}
	return uuid.Nil, "", errNoActiveServiceVersion
}

// mergeServicePolicyLayers merges published service defaults, global app policies, and
// per-service overrides via CompileOperationPolicy while recording provenance for plan diffs.
func mergeServicePolicyLayers(
	serviceRef string,
	published *store.PublishedService,
	globalPolicies []compilerPolicyDecl,
	svcRef compilerServiceRef,
) (*ResolvedOperationPolicy, []planPolicyEntry, error) {
	layers := make([]PolicyLayerInput, 0, 3)
	// Layer 1: published cross-repo service defaults including retry_config.
	if published != nil {
		layers = append(layers, PolicyLayerInput{
			Source:         "published_service:" + published.ServiceRef + "@" + published.Version,
			DefaultHeaders: published.DefaultHeaders,
			RetryConfig:    published.RetryConfig,
			TimeoutMs:      published.TimeoutMs,
		})
	}
	// Layer 2: app-level global policy declarations.
	if globalLayer, ok := policyLayerFromDecls("app_global", nil, globalPolicies); ok {
		layers = append(layers, globalLayer)
	}
	// Layer 3: explicit useService(...) headers and inline policies.
	if svcLayer, ok := policyLayerFromDecls("use_service:"+serviceRef, svcRef.DefaultHeaders, svcRef.Policies); ok {
		layers = append(layers, svcLayer)
	}
	// Use a safe GET method when compiling header/timeout/retry layer provenance.
	resolved, err := CompileOperationPolicy("GET", "read", layers...)
	if err != nil {
		return nil, nil, err
	}
	entries := make([]planPolicyEntry, 0, len(resolved.Sources))
	for field, src := range resolved.Sources {
		var val any
		switch {
		case strings.HasPrefix(field, "headers."):
			target := strings.TrimPrefix(field, "headers.")
			for k, v := range resolved.DefaultHeaders {
				if strings.ToLower(k) == target {
					val = v
					break
				}
			}
		case field == "timeout" && resolved.TimeoutMs != nil:
			val = *resolved.TimeoutMs
		case field == "retry" && resolved.RetryConfig != nil:
			val = resolved.RetryConfig
		}
		entries = append(entries, planPolicyEntry{Service: serviceRef, Field: field, Value: val, Source: src})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Service != entries[j].Service {
			return entries[i].Service < entries[j].Service
		}
		return entries[i].Field < entries[j].Field
	})
	return resolved, entries, nil
}

// policyLayerFromDecls translates compiler policy declarations into a PolicyLayerInput.
func policyLayerFromDecls(source string, headers map[string]string, decls []compilerPolicyDecl) (PolicyLayerInput, bool) {
	if len(headers) == 0 && len(decls) == 0 {
		return PolicyLayerInput{}, false
	}
	layer := PolicyLayerInput{Source: source, DefaultHeaders: headers}
	for _, d := range decls {
		switch d.Category {
		case "retry":
			if d.Attempts != nil {
				v := *d.Attempts
				layer.Retry = &v
			}
		case "timeout":
			if d.DurationMs != nil {
				v := *d.DurationMs
				layer.TimeoutMs = &v
			}
		}
	}
	return layer, true
}

// resolveProjectApps resolves promoted useApp(...) dependencies exposing ONLY public exports,
// preserving depth-8 cycle detection and target-app bucket isolation.
func resolveProjectApps(
	ctx context.Context,
	s store.Store,
	accountID uuid.UUID,
	discovery *compilerDiscoverResult,
) ([]resolvedAppContract, []models.UnifiedAppBinding, error) {
	// Skip dependency store lookups when the app declares no useApp(...) dependencies.
	if len(discovery.Apps) == 0 {
		return []resolvedAppContract{}, nil, nil
	}
	promoRepo, okPromo := s.(store.UnifiedAppPromotionStore)
	bundleRepo, okBundle := s.(store.UnifiedAppBundleStore)
	// Fail closed when target promotion or bundle stores are unavailable.
	if !okPromo || !okBundle {
		return nil, nil, workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: "unified app dependency resolution is unavailable"}
	}
	families, _, err := s.ListAppFamilies(ctx, accountID, store.AppKindUnifiedApp.String(), 200, 0)
	// Propagate storage failures when enumerating candidate dependency app families.
	if err != nil {
		return nil, nil, err
	}
	familyByName := make(map[string]store.AppFamily, len(families))
	for _, f := range families {
		familyByName[f.CanonicalName] = f
		familyByName[f.DisplayName] = f
	}
	rootName := discovery.Identity.Name
	out := make([]resolvedAppContract, 0, len(discovery.Apps))
	bindings := make([]models.UnifiedAppBinding, 0, len(discovery.Apps))
	for _, appRef := range discovery.Apps {
		// Prevent direct self-recursion at plan time.
		if appRef.Name == rootName {
			return nil, nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: fmt.Sprintf("useApp %q creates a recursive self-dependency", appRef.Name)}
		}
		targetFamily, found := familyByName[appRef.Name]
		// Reject references to apps absent from this workspace's unified app families.
		if !found {
			return nil, nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: fmt.Sprintf("referenced app %q not found", appRef.Name)}
		}
		activeAppID, err := promoRepo.UnifiedAppTrafficTarget(ctx, targetFamily.AppFamilyID)
		// Distinguish missing promotion pointers (400) from real storage failures (503).
		if err != nil {
			if errors.Is(err, store.ErrAppFamilyNotFound) {
				return nil, nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: fmt.Sprintf("referenced app %q has no promoted active version", appRef.Name)}
			}
			return nil, nil, workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: fmt.Sprintf("failed to load promoted target for referenced app %q", appRef.Name)}
		}
		// Only promoted active versions expose cross-app public contracts.
		if activeAppID == uuid.Nil {
			return nil, nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: fmt.Sprintf("referenced app %q has no promoted active version", appRef.Name)}
		}
		targetBundle, err := bundleRepo.GetUnifiedAppBundle(ctx, activeAppID)
		// Distinguish missing bundle rows (400) from real storage failures (503).
		if err != nil {
			if errors.Is(err, store.ErrUnifiedAppBundleNotFound) {
				return nil, nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: fmt.Sprintf("referenced app %q bundle is unavailable", appRef.Name)}
			}
			return nil, nil, workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: fmt.Sprintf("failed to load bundle for referenced app %q", appRef.Name)}
		}
		// Fail with 400 when the promoted version carries no stored bundle payload.
		if targetBundle == nil {
			return nil, nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: fmt.Sprintf("referenced app %q bundle is unavailable", appRef.Name)}
		}
		targetManifest, err := ParseUnifiedAppManifestV2(targetBundle.Manifest)
		// Only Manifest v2 bundles expose typed public-export contracts for useApp(...) bindings.
		if err != nil {
			return nil, nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: fmt.Sprintf("referenced app %q does not use Manifest v2", appRef.Name)}
		}
		// Enforce compatible major version when caller pins a version constraint.
		if appRef.Version != "" && !majorVersionCompatible(targetManifest.App.Version, appRef.Version) {
			return nil, nil, workspaceConfigHTTPError{status: http.StatusConflict, message: fmt.Sprintf("referenced app %q version %q is incompatible with constraint %q", appRef.Name, targetManifest.App.Version, appRef.Version)}
		}
		// Enforce static cycle & max depth 8 check across transitive app dependencies.
		if err := checkStaticAppDependencyCycle(ctx, promoRepo, bundleRepo, rootName, targetManifest, 1, map[uuid.UUID]bool{targetFamily.AppFamilyID: true}); err != nil {
			return nil, nil, err
		}
		// Expose ONLY manifest.Exports (public-export-only contract); private entries stay hidden.
		entriesByID := indexEntriesByID(targetManifest.Entries)
		exports := make(map[string]resolvedAppExportContract, len(targetManifest.Exports))
		for exportPath, entryID := range targetManifest.Exports {
			entry := entriesByID[entryID]
			exports[exportPath] = resolvedAppExportContract{
				InputSchema:  entry.InputSchema,
				OutputSchema: entry.OutputSchema,
			}
		}
		versionConstraint := strings.TrimSpace(appRef.Version)
		// Pin unversioned useApp("name") references to the resolved promoted version so Manifest v2 stays non-empty and immutable.
		if versionConstraint == "" {
			versionConstraint = targetManifest.App.Version
		}
		out = append(out, resolvedAppContract{
			LocalID:           appRef.LocalID,
			Name:              appRef.Name,
			TargetFamilyID:    targetFamily.AppFamilyID.String(),
			VersionConstraint: versionConstraint,
			ContractDigest:    targetManifest.Delivery.PublicContractDigest,
			Exports:           exports,
		})
		displayName := targetFamily.DisplayName
		// Match ResolveUnifiedAppBindings SQL projection (family.display_name) with canonical fallback.
		if displayName == "" {
			displayName = targetFamily.CanonicalName
		}
		bindings = append(bindings, models.UnifiedAppBinding{
			Alias:        appRef.LocalID,
			Name:         displayName,
			Version:      targetManifest.App.Version,
			AppFamilyID:  targetFamily.AppFamilyID,
			AppID:        activeAppID,
			SourceHash:   targetBundle.SourceHash,
			BundleDigest: store.UnifiedAppBundleDigest([]byte(targetBundle.BundleJS)),
		})
	}
	sort.Slice(bindings, func(i, j int) bool { return bindings[i].Alias < bindings[j].Alias })
	return out, bindings, nil
}

// checkStaticAppDependencyCycle detects cross-app cycles and enforces maxUnifiedAppCallDepth (8) at plan time.
func checkStaticAppDependencyCycle(
	ctx context.Context,
	promoRepo store.UnifiedAppPromotionStore,
	bundleRepo store.UnifiedAppBundleStore,
	rootName string,
	manifest *UnifiedAppManifestV2,
	depth int,
	stack map[uuid.UUID]bool,
) error {
	// Reject dependency graphs deeper than the runtime call-chain limit (8).
	if depth >= maxUnifiedAppCallDepth {
		return workspaceConfigHTTPError{status: http.StatusBadRequest, message: fmt.Sprintf("useApp dependency depth exceeds %d", maxUnifiedAppCallDepth)}
	}
	for _, dep := range manifest.Apps {
		if dep.Name == rootName {
			return workspaceConfigHTTPError{status: http.StatusBadRequest, message: fmt.Sprintf("useApp dependency cycle back to %q", rootName)}
		}
		depFamilyID, err := uuid.Parse(dep.TargetFamilyID)
		if err != nil {
			continue
		}
		if stack[depFamilyID] {
			return workspaceConfigHTTPError{status: http.StatusBadRequest, message: fmt.Sprintf("useApp dependency cycle detected on %q", dep.Name)}
		}
		depAppID, err := promoRepo.UnifiedAppTrafficTarget(ctx, depFamilyID)
		if err != nil || depAppID == uuid.Nil {
			continue
		}
		depBundle, err := bundleRepo.GetUnifiedAppBundle(ctx, depAppID)
		if err != nil || depBundle == nil {
			continue
		}
		depManifest, err := ParseUnifiedAppManifestV2(depBundle.Manifest)
		if err != nil {
			continue
		}
		stack[depFamilyID] = true
		if err := checkStaticAppDependencyCycle(ctx, promoRepo, bundleRepo, rootName, depManifest, depth+1, stack); err != nil {
			return err
		}
		delete(stack, depFamilyID)
	}
	return nil
}

// majorVersionCompatible delegates strict SemVer constraint matching (including caret lower bounds)
// to the shared store implementation so API planning and published service resolution stay aligned.
func majorVersionCompatible(actual, constraint string) bool {
	matched, err := store.MatchesSemverConstraint(actual, constraint)
	return err == nil && matched
}

// endpointStableKey returns an endpoint's explicit stable key, falling back to a deterministic
// rest:METHOD:path identifier for older snapshots omitting stable_key.
func endpointStableKey(ep fusedobject.Endpoint) string {
	// Prefer the persisted stable key so contract references stay stable across spec updates.
	if strings.TrimSpace(ep.StableKey) != "" {
		return ep.StableKey
	}
	return fmt.Sprintf("rest:%s:%s", strings.ToUpper(ep.Method), ep.Path)
}

// computeProjectPlanDiff enforces same-version immutability and computes the structured diff
// against the family's currently promoted version.
func computeProjectPlanDiff(
	ctx context.Context,
	s store.Store,
	accountID uuid.UUID,
	candidate *UnifiedAppManifestV2,
	policyEntries []planPolicyEntry,
	sourceHash string,
) (unifiedAppPlanDiff, error) {
	diff := unifiedAppPlanDiff{
		CandidateVersion:        candidate.App.Version,
		Policy:                  policyEntries,
		HiddenFromDirectCallers: hiddenFromDirectCallers(candidate),
		PublicOperations:        planListDiff{Added: []string{}, Removed: []string{}, Changed: []string{}},
		InternalAccess:          []planEntryAccess{},
		BackgroundAccess:        planBackgroundDiff{AddedTriggers: []string{}, RemovedTriggers: []string{}, AddedLifecycle: []string{}, RemovedLifecycle: []string{}},
		TriggerIdentityChanges:  []planTriggerIdentityChange{},
		Removals:                []string{},
		SchemaBreaks:            []planSchemaBreak{},
		VersionPins:             []planVersionPinRow{},
	}
	families, _, err := s.ListAppFamilies(ctx, accountID, store.AppKindUnifiedApp.String(), 200, 0)
	// Propagate family listing failures so callers never receive an inaccurate fresh-family diff.
	if err != nil {
		return diff, workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: "failed to list app families for plan diff"}
	}
	var family *store.AppFamily
	for i := range families {
		if families[i].CanonicalName == candidate.App.Name {
			family = &families[i]
			break
		}
	}
	// New families have no promoted baseline; diff against an empty manifest so exports, per-entry
	// internal access, triggers, lifecycle hooks, and pins all surface as additions through the same
	// comparison path promoted versions use (keeping CLI and UI review output identical in shape).
	if family == nil {
		populateManifestComparisonDiff(&diff, &UnifiedAppManifestV2{}, candidate)
		return diff, nil
	}
	// Same-version immutability check: reject changing source content for an already-published version.
	existing, err := s.GetAppByFamilyAndVersion(ctx, family.AppFamilyID, candidate.App.Version)
	// Only ErrAppNotFound confirms this version tag is unused; propagate real storage errors.
	if err != nil && !errors.Is(err, store.ErrAppNotFound) {
		return diff, workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: "failed to check existing app version"}
	}
	if existing != nil && existing.SourceHash != sourceHash {
		return diff, workspaceConfigHTTPError{status: http.StatusConflict, message: fmt.Sprintf("version %q already exists with different source; bump the app version", candidate.App.Version)}
	}
	promoRepo, okPromo := s.(store.UnifiedAppPromotionStore)
	bundleRepo, okBundle := s.(store.UnifiedAppBundleStore)
	// Skip baseline diffing when the store does not implement promotion or bundle repositories.
	if !okPromo || !okBundle {
		return diff, nil
	}
	activeID, err := promoRepo.UnifiedAppTrafficTarget(ctx, family.AppFamilyID)
	// Treat absent family promotion pointer as no baseline; propagate real DB errors.
	if err != nil {
		if errors.Is(err, store.ErrAppFamilyNotFound) {
			return diff, nil
		}
		return diff, workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: "failed to load promoted app target for plan diff"}
	}
	if activeID == uuid.Nil {
		return diff, nil
	}
	baseBundle, err := bundleRepo.GetUnifiedAppBundle(ctx, activeID)
	// Treat an absent promoted bundle as no baseline; propagate storage failures.
	if err != nil {
		if errors.Is(err, store.ErrUnifiedAppBundleNotFound) {
			return diff, nil
		}
		return diff, workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: "failed to load promoted app bundle for plan diff"}
	}
	if baseBundle == nil {
		return diff, nil
	}
	baseManifest, err := ParseUnifiedAppManifestV2(baseBundle.Manifest)
	// Fail explicitly if the promoted baseline manifest is unreadable rather than emitting a partial diff.
	if err != nil {
		return diff, workspaceConfigHTTPError{status: http.StatusConflict, message: "promoted app manifest is invalid"}
	}
	diff.BaseAppID = activeID.String()
	diff.BaseVersion = baseManifest.App.Version
	populateManifestComparisonDiff(&diff, baseManifest, candidate)
	return diff, nil
}

// populateManifestComparisonDiff compares two validated Manifest v2 documents across exports,
// entry access, background triggers/lifecycle, schema breaks, and pinned versions.
func populateManifestComparisonDiff(diff *unifiedAppPlanDiff, base, cand *UnifiedAppManifestV2) {
	baseEntries := indexEntriesByID(base.Entries)
	candEntries := indexEntriesByID(cand.Entries)
	// Compare public export surface and flag schema changes as schema_breaks.
	for pathKey, candEntryID := range cand.Exports {
		baseEntryID, existed := base.Exports[pathKey]
		if !existed {
			diff.PublicOperations.Added = append(diff.PublicOperations.Added, pathKey)
			continue
		}
		be, ce := baseEntries[baseEntryID], candEntries[candEntryID]
		inChanged := hashJSONContract(be.InputSchema) != hashJSONContract(ce.InputSchema)
		outChanged := hashJSONContract(be.OutputSchema) != hashJSONContract(ce.OutputSchema)
		if inChanged || outChanged {
			diff.PublicOperations.Changed = append(diff.PublicOperations.Changed, pathKey)
			if inChanged {
				diff.SchemaBreaks = append(diff.SchemaBreaks, planSchemaBreak{ExportPath: pathKey, Field: "inputSchema"})
			}
			if outChanged {
				diff.SchemaBreaks = append(diff.SchemaBreaks, planSchemaBreak{ExportPath: pathKey, Field: "outputSchema"})
			}
		}
	}
	for pathKey := range base.Exports {
		if _, exists := cand.Exports[pathKey]; !exists {
			diff.PublicOperations.Removed = append(diff.PublicOperations.Removed, pathKey)
			diff.Removals = append(diff.Removals, "export:"+pathKey)
		}
	}
	// Compare internal per-entry operation and app access.
	for entryID, ce := range candEntries {
		be, existed := baseEntries[entryID]
		candOps := unionEntryOps(ce)
		baseOps := unionEntryOps(be)
		addedOps, removedOps := diffStrings(baseOps, candOps)
		addedApps, removedApps := diffStrings(be.CalledAppExports, ce.CalledAppExports)
		if !existed {
			diff.InternalAccess = append(diff.InternalAccess, planEntryAccess{EntryID: entryID, Change: "added", AddedOps: addedOps, AddedApps: ce.CalledAppExports})
			continue
		}
		if len(addedOps) > 0 || len(removedOps) > 0 || len(addedApps) > 0 || len(removedApps) > 0 {
			diff.InternalAccess = append(diff.InternalAccess, planEntryAccess{EntryID: entryID, Change: "changed", AddedOps: addedOps, RemovedOps: removedOps, AddedApps: addedApps, RemovedApps: removedApps})
		}
	}
	for entryID := range baseEntries {
		if _, exists := candEntries[entryID]; !exists {
			diff.InternalAccess = append(diff.InternalAccess, planEntryAccess{EntryID: entryID, Change: "removed"})
			diff.Removals = append(diff.Removals, "entry:"+entryID)
		}
	}
	// Compare background triggers and lifecycle hooks.
	baseTrigs := triggerIDSet(base.Triggers)
	candTrigs := triggerIDSet(cand.Triggers)
	diff.BackgroundAccess.AddedTriggers, diff.BackgroundAccess.RemovedTriggers = diffStrings(baseTrigs, candTrigs)
	diff.TriggerIdentityChanges = computeTriggerIdentityChanges(base.Triggers, cand.Triggers)
	baseLife := lifecycleSet(base.Lifecycle)
	candLife := lifecycleSet(cand.Lifecycle)
	diff.BackgroundAccess.AddedLifecycle, diff.BackgroundAccess.RemovedLifecycle = diffStrings(baseLife, candLife)
	// Compare pinned service and app dependency versions.
	baseSvcs := make(map[string]string, len(base.Services))
	for _, s := range base.Services {
		baseSvcs[s.ServiceKey] = s.ServiceVersionID
	}
	for _, s := range cand.Services {
		prev, existed := baseSvcs[s.ServiceKey]
		if !existed {
			diff.VersionPins = append(diff.VersionPins, planVersionPinRow{Kind: "service", Ref: s.ServiceKey, NewPin: s.ServiceVersionID, Change: "added"})
		} else if prev != s.ServiceVersionID {
			diff.VersionPins = append(diff.VersionPins, planVersionPinRow{Kind: "service", Ref: s.ServiceKey, PreviousPin: prev, NewPin: s.ServiceVersionID, Change: "changed"})
		}
		delete(baseSvcs, s.ServiceKey)
	}
	for k, prev := range baseSvcs {
		diff.VersionPins = append(diff.VersionPins, planVersionPinRow{Kind: "service", Ref: k, PreviousPin: prev, Change: "removed"})
	}
	// Compare cross-app dependency pins by contract digest so useApp upgrades are reviewed like service pins.
	baseApps := make(map[string]string, len(base.Apps))
	for _, dep := range base.Apps {
		baseApps[dep.Name] = dep.ContractDigest
	}
	for _, dep := range cand.Apps {
		prev, existed := baseApps[dep.Name]
		// New dependencies are additions; digest drift on an existing dependency is a changed pin.
		if !existed {
			diff.VersionPins = append(diff.VersionPins, planVersionPinRow{Kind: "app", Ref: dep.Name, NewPin: dep.ContractDigest, Change: "added"})
		} else if prev != dep.ContractDigest {
			diff.VersionPins = append(diff.VersionPins, planVersionPinRow{Kind: "app", Ref: dep.Name, PreviousPin: prev, NewPin: dep.ContractDigest, Change: "changed"})
		}
		delete(baseApps, dep.Name)
	}
	for name, prev := range baseApps {
		diff.VersionPins = append(diff.VersionPins, planVersionPinRow{Kind: "app", Ref: name, PreviousPin: prev, Change: "removed"})
	}
	sort.Strings(diff.PublicOperations.Added)
	sort.Strings(diff.PublicOperations.Removed)
	sort.Strings(diff.PublicOperations.Changed)
	sort.Strings(diff.Removals)
	// Map iteration above is unordered; sort row-shaped sections so identical inputs yield a stable JSON diff.
	sort.SliceStable(diff.InternalAccess, func(i, j int) bool {
		return diff.InternalAccess[i].EntryID < diff.InternalAccess[j].EntryID
	})
	sort.SliceStable(diff.SchemaBreaks, func(i, j int) bool {
		// Order by export path, then field, so input/output breaks for one export stay adjacent.
		if diff.SchemaBreaks[i].ExportPath != diff.SchemaBreaks[j].ExportPath {
			return diff.SchemaBreaks[i].ExportPath < diff.SchemaBreaks[j].ExportPath
		}
		return diff.SchemaBreaks[i].Field < diff.SchemaBreaks[j].Field
	})
	sort.SliceStable(diff.VersionPins, func(i, j int) bool {
		// Group service pins before app pins, then order by reference for deterministic review output.
		if diff.VersionPins[i].Kind != diff.VersionPins[j].Kind {
			return diff.VersionPins[i].Kind > diff.VersionPins[j].Kind
		}
		return diff.VersionPins[i].Ref < diff.VersionPins[j].Ref
	})
}

// hiddenFromDirectCallers lists everything the app can reach internally that public callers cannot
// invoke directly: private entries absent from manifest.Exports, plus pinned provider operations
// that no exported native entry re-exposes (e.g. a raw createRefund only reachable via a guarded function).
func hiddenFromDirectCallers(m *UnifiedAppManifestV2) []string {
	exported := make(map[string]struct{}, len(m.Exports))
	for _, entryID := range m.Exports {
		exported[entryID] = struct{}{}
	}
	publicOps := make(map[string]struct{}, len(m.Exports))
	hidden := []string{}
	for _, entry := range m.Entries {
		_, isExported := exported[entry.ID]
		// Private entries (helpers, triggers, lifecycle hooks) never reach the caller catalog.
		if !isExported {
			hidden = append(hidden, entry.ID)
			continue
		}
		// Only an exported native entry makes its provider operation directly callable; functions that
		// call an operation internally do not publish it.
		if entry.NativeOperationID != "" {
			publicOps[entry.NativeOperationID] = struct{}{}
		}
	}
	for _, op := range m.Operations {
		// Report each pinned operation that stays internal so reviewers see what is shielded from callers.
		if _, ok := publicOps[op.ID]; !ok {
			hidden = append(hidden, op.ID)
		}
	}
	sort.Strings(hidden)
	return hidden
}

// persistProjectPlan records the reviewed v2 project envelope, sealed compiler artifact,
// and permission snapshot inside fused_config_plans.
func persistProjectPlan(
	ctx context.Context,
	configStore store.ConfigRepository,
	s store.Store,
	actor accesscontrol.Actor,
	owner configOwner,
	configKey string,
	currentState *store.ConfigState,
	req UnifiedAppPlanRequest,
	manifest *UnifiedAppManifestV2,
	analysis *compilerAnalyzeResult,
	bundle *compilerBundleResult,
	inspectedManifest json.RawMessage,
	selections []models.SDKSelection,
	contractBindings []sdkContractBinding,
	appBindings []models.UnifiedAppBinding,
	approvalRev int64,
	sdkLanguages []string,
	defaultEngineURL string,
	planWarnings []map[string]any,
) (*store.ConfigPlan, error) {
	bucketName := strings.TrimSpace(req.Bucket)
	var bucket store.Bucket
	// Reject service-backed plans without a bucket so apply never fails later with missing bucket identity.
	if bucketName == "" && len(selections) > 0 {
		return nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: "bucket is required when the app calls services"}
	}
	// Resolve the configured bucket via the shared helper so the persisted plan binds to an existing bucket ID.
	if bucketName != "" {
		foundBucket, err := resolveAppBucket(ctx, s, bucketName)
		// Propagate missing or inaccessible buckets before persisting any plan artifact.
		if err != nil {
			return nil, err
		}
		bucket = *foundBucket
	}
	artifact := &executionPlanArtifact{
		Digest:   bundle.BundleDigest,
		BundleJS: bundle.Code,
		Manifest: inspectedManifest,
	}
	description := ""
	// Persist authored MCP server description onto fused_apps so hosted MCP sessions pass metadata validation.
	if manifest.Delivery.MCP != nil && manifest.Delivery.MCP.Enabled {
		description = strings.TrimSpace(manifest.Delivery.MCP.Description)
	}
	payload := appResolvedPayload{
		BucketID:             bucket.ID,
		UnifiedApps:          appBindings,
		Name:                 manifest.App.Name,
		Description:          description,
		Version:              manifest.App.Version,
		Selections:           selections,
		ContractBindings:     contractBindings,
		SkipPackaging:        len(sdkLanguages) == 0,
		SDKLanguages:         sdkLanguages,
		PublicContractDigest: strings.TrimSpace(manifest.Delivery.PublicContractDigest),
		DefaultEngineURL:     strings.TrimSpace(defaultEngineURL),
		HostedMCP:            manifest.Delivery.MCP != nil && manifest.Delivery.MCP.Enabled,
		TargetType:           store.AppKindUnifiedApp.String(),
		TargetLanguage:       "typescript",
		ExecutionBundle:      artifact,
		ApprovalRevision:     approvalRev,
		Project:              req.Project,
	}
	desired := map[string]any{
		"apiVersion":    "fused/v2",
		"kind":          store.AppKindUnifiedApp.String(),
		"name":          manifest.App.Name,
		"version":       manifest.App.Version,
		"language":      "typescript",
		"bundle_digest": bundle.BundleDigest,
		"project":       req.Project,
		"manifest":      manifest,
	}
	// Persist normalized SDK target languages in desired state so sdkConfigGeneratesPackage recognizes v2 SDK builds.
	if len(sdkLanguages) > 0 {
		desired["sdk_languages"] = sdkLanguages
	}
	// Persist bucket name in desired state so apply-time decodeAppApplyPlan matches payload.BucketID.
	if bucketName != "" {
		desired["bucket"] = bucketName
	}
	// Persist exact cross-app references in desired state so apply-time verifyUnifiedAppAttachments
	// re-resolves and verifies provenance against payload.UnifiedApps.
	if len(appBindings) > 0 {
		refs := make(map[string]models.UnifiedAppReference, len(appBindings))
		for _, binding := range appBindings {
			refs[binding.Alias] = models.UnifiedAppReference{
				Name:    binding.Name,
				Version: binding.Version,
			}
		}
		desired["unified_apps"] = refs
	}
	desiredBytes, err := json.Marshal(desired)
	if err != nil {
		return nil, err
	}
	// Detect unchanged re-plan of an already-applied immutable release so apply converges as a no-op
	// without minting duplicate app rows or failing on UNIQUE (account_id, config_key).
	if currentState != nil && currentState.LatestResourceID != nil && currentState.SourceHash == req.Project.SourceHash {
		existingApp, getErr := s.GetApp(ctx, *currentState.LatestResourceID)
		// Propagate real storage errors while leaving missing/deactivated targets on the normal apply path.
		if getErr != nil && !errors.Is(getErr, store.ErrAppNotFound) {
			return nil, workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: "failed to load existing app version"}
		}
		// Require matching account, hosted MCP flag, source hash, bundle digest, version, canonical desired state
		// (covering bucket, unified_apps, entry_path, lock_digest, services, and manifest), and runnable status
		// so changing metadata without editing source files never triggers a false no-op.
		if existingApp != nil &&
			existingApp.Status.Runnable() &&
			existingApp.AccountID == actor.AccountID &&
			existingApp.HostedMCP == payload.HostedMCP &&
			existingApp.Version == manifest.App.Version &&
			existingApp.SourceHash == req.Project.SourceHash &&
			existingApp.BundleDigest == bundle.BundleDigest &&
			sameCanonicalJSON(desiredBytes, currentState.DesiredState) {
			payload.AppID = existingApp.AppID
			payload.Noop = true
		}
	}
	resolvedBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	buckets := []store.Bucket{}
	// Include the resolved bucket only when present so bucketless apps do not require bucket grants.
	if bucket.ID != uuid.Nil {
		buckets = append(buckets, bucket)
	}
	reqPerms, _, err := configPlanRequiredPermissionsWithoutServiceConsume(
		ctx, s, currentState, buckets, manifest.App.Name, store.AppKindUnifiedApp.String(), payload.HostedMCP,
	)
	// Fail closed rather than persisting a plan without its computed authorization requirements.
	if err != nil {
		return nil, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to compute required permissions"}
	}
	reqPerms, _, err = attachmentPermissions(reqPerms, appBindings)
	// Surface invalid or missing app dependency permissions before ownership preflight runs.
	if err != nil {
		return nil, err
	}
	// Enforce actor ownership and required grants prior to creating the durable config plan.
	if err := preflightConfigOwnership(ctx, s, actor, owner, existingConfigResourceID(currentState), reqPerms); err != nil {
		return nil, err
	}
	warningsBytes := []byte("[]")
	// Persist non-empty eligibility warnings on the durable plan record for review before apply.
	if len(planWarnings) > 0 {
		if encoded, err := json.Marshal(planWarnings); err == nil {
			warningsBytes = encoded
		}
	}
	return configStore.CreateConfigPlan(ctx, store.CreateConfigPlanParams{
		ConfigKey:           configKey,
		ConfigType:          store.ConfigTypeUnifiedApp,
		OwnerSubjectID:      owner.subjectID,
		OwnerTeamID:         owner.teamID,
		SourceHash:          req.Project.SourceHash,
		BaseGeneration:      currentGeneration(currentState),
		Actions:             []byte("[]"),
		DesiredState:        desiredBytes,
		ResolvedPayload:     resolvedBytes,
		Blockers:            []byte("[]"),
		Warnings:            warningsBytes,
		RequiredPermissions: reqPerms,
		CreatedBy:           actor.AccountID,
		SupersedeExisting:   true,
	})
}

// endpointDeclaresSSE reports whether any response representation on ep streams text/event-stream.
func endpointDeclaresSSE(ep fusedobject.Endpoint) bool {
	for _, resp := range ep.Responses {
		for _, rep := range resp.Representations {
			if strings.Contains(strings.ToLower(rep.MediaType), "text/event-stream") {
				return true
			}
		}
	}
	return false
}

// checkStepRecoveryEligibility rejects stepRecovery: true (or snapshot: true) on
// function entries referencing SOAP, SSE/streaming, paginated operations, or nested
// app calls, and emits warnings when stepRecovery is disabled.
func checkStepRecoveryEligibility(manifest *UnifiedAppManifestV2, resolvedServices []resolvedServiceContract) ([]map[string]any, error) {
	warnings := make([]map[string]any, 0)
	if manifest == nil {
		return warnings, nil
	}
	// Index resolved operation contracts by endpoint ID for direct lookup.
	opsByEndpoint := make(map[string]resolvedOperationContract)
	for _, svc := range resolvedServices {
		for _, op := range svc.Operations {
			if op.EndpointID != "" {
				opsByEndpoint[op.EndpointID] = op
			}
		}
	}
	manifestOps := indexOperationsByID(manifest.Operations)
	for _, entry := range manifest.Entries {
		if entry.Kind != "function" {
			continue
		}
		// Warn operators only when step recovery is disabled and snapshots are not enabled;
		// snapshot: true with stepRecovery: false must still run the rejection checks below.
		if !entry.Snapshot && entry.StepRecovery != nil && !*entry.StepRecovery {
			message := fmt.Sprintf("Entry %q explicitly disables step recovery; automatic restart after failure is not guaranteed.", entry.ID)
			// Surface nested app exports in the warning so operators know recovery may be unavailable due to unsupported nested calls.
			if len(entry.CalledAppExports) > 0 {
				message = fmt.Sprintf("Entry %q disables step recovery because it calls nested app exports (%s); automatic restart after failure is not guaranteed.", entry.ID, strings.Join(entry.CalledAppExports, ", "))
			}
			warnings = append(warnings, map[string]any{
				"code":     "step_recovery_disabled",
				"entry_id": entry.ID,
				"message":  message,
			})
			continue
		}
		recoveryEnabled := entry.Snapshot || (entry.StepRecovery != nil && *entry.StepRecovery)
		if !recoveryEnabled {
			continue
		}
		// Reject explicit step recovery or snapshots on functions invoking nested apps because nested runs are not step-checkpointed.
		if len(entry.CalledAppExports) > 0 {
			return nil, fmt.Errorf("entry %q enables step recovery but calls nested app exports (%s)", entry.ID, strings.Join(entry.CalledAppExports, ", "))
		}
		for _, opID := range unionEntryOps(entry) {
			pin, ok := manifestOps[opID]
			if !ok {
				continue
			}
			op, hasOp := opsByEndpoint[pin.EndpointID]
			if !hasOp {
				continue
			}
			method, _ := op.ProtocolMeta["method"].(string)
			isSSE, _ := op.ProtocolMeta["sse"].(bool)
			isPaginated, _ := op.ProtocolMeta["paginated"].(bool)
			// Reject SOAP, streaming SSE, and auto-paginated operations under step recovery.
			if strings.EqualFold(method, "SOAP") || strings.EqualFold(op.Protocol, "soap") {
				return nil, fmt.Errorf("entry %q enables step recovery but calls SOAP operation %q", entry.ID, pin.Operation)
			}
			if isSSE {
				return nil, fmt.Errorf("entry %q enables step recovery but calls streaming SSE operation %q", entry.ID, pin.Operation)
			}
			if isPaginated {
				return nil, fmt.Errorf("entry %q enables step recovery but calls paginated operation %q", entry.ID, pin.Operation)
			}
		}
	}
	return warnings, nil
}

// maxCachePolicyTTLMs caps both ttlMs and staleMs at 24 hours to match the compiler's MAX_CACHE_TTL_MS bound.
const maxCachePolicyTTLMs int64 = 86_400_000

// checkCachePolicyEligibility validates service-level compiledPolicy.cache and explicit
// operation-level policy.cache entries at plan time, failing closed on unsafe targets.
func checkCachePolicyEligibility(manifest *UnifiedAppManifestV2, resolvedServices []resolvedServiceContract) error {
	// Skip validation when no manifest is present; caching is disabled by default.
	if manifest == nil {
		return nil
	}
	svcByLocal, svcByKey := indexResolvedServicesForCache(resolvedServices)
	pinsByEndpoint := indexManifestPinsByEndpoint(manifest.Operations)
	lifecycleOpIDs := collectLifecycleOperationIDs(manifest)

	// First validate service-layer cache policy configuration (while allowing clearedBy write targets to coexist).
	cachedServices := make([]struct {
		key string
		svc resolvedServiceContract
	}, 0)
	for _, svcBinding := range manifest.Services {
		rawCache, present := svcBinding.CompiledPolicy["cache"]
		// Caching is disabled for this service unless compiledPolicy.cache is explicitly set.
		if !present {
			continue
		}
		resolvedSvc := lookupResolvedServiceForCache(svcBinding.LocalID, svcBinding.ServiceKey, svcByLocal, svcByKey)
		// Fail closed when the service contract is unavailable because clearedBy and read eligibility cannot be verified.
		if resolvedSvc == nil {
			return fmt.Errorf("service %q declares cache policy but resolved service contract is missing", svcBinding.ServiceKey)
		}
		if err := validateCachePolicyConfig(rawCache, fmt.Sprintf("service %q", svcBinding.ServiceKey), resolvedSvc.Operations); err != nil {
			return err
		}
		cachedServices = append(cachedServices, struct {
			key string
			svc resolvedServiceContract
		}{key: svcBinding.ServiceKey, svc: *resolvedSvc})
	}

	// Validate explicit operation-level policy.cache entries before the aggregate service check so
	// callers receive the most specific error for POST, SSE, missing digest, or lifecycle operations.
	for _, pin := range manifest.Operations {
		rawCache, present := pin.Policy["cache"]
		// Skip operations without an explicit cache policy override.
		if !present {
			continue
		}
		resolvedSvc := lookupResolvedServiceForCache(pin.ServiceLocalID, pin.Service, svcByLocal, svcByKey)
		// Guard against missing service contracts when verifying operation-level cache policies.
		if resolvedSvc == nil {
			return fmt.Errorf("operation %q declares cache policy but resolved service contract for %q is missing", pin.Operation, pin.Service)
		}
		if err := validateCachePolicyConfig(rawCache, fmt.Sprintf("operation %q", pin.Operation), resolvedSvc.Operations); err != nil {
			return err
		}
		if err := validateExplicitOperationCacheTarget(pin, *resolvedSvc, lifecycleOpIDs); err != nil {
			return err
		}
	}

	// Require every cached service to expose at least one eligible non-lifecycle, non-SSE read operation with a non-zero contract digest.
	for _, cs := range cachedServices {
		if !serviceHasEligibleCachedRead(cs.svc, pinsByEndpoint, lifecycleOpIDs) {
			return fmt.Errorf("service %q enables cache policy but has no eligible read operations (GET/HEAD or GraphQL query with non-zero contractDigest and non-SSE responses)", cs.key)
		}
	}
	return nil
}

// serviceEndpointPinKey scopes endpoint pin lookups to a specific service binding so distinct
// services or aliases cannot leak GraphQL documents or digests across shared endpoint IDs.
type serviceEndpointPinKey struct {
	serviceRef string
	endpointID string
}

// indexResolvedServicesForCache indexes resolved service contracts by localId and by unique serviceKey.
func indexResolvedServicesForCache(services []resolvedServiceContract) (map[string]*resolvedServiceContract, map[string]*resolvedServiceContract) {
	byLocal := make(map[string]*resolvedServiceContract, len(services))
	byKey := make(map[string]*resolvedServiceContract, len(services))
	ambiguousKeys := make(map[string]struct{})
	for i := range services {
		svc := &services[i]
		// Skip blank identifiers so empty keys cannot alias unrelated services.
		if svc.LocalID != "" {
			byLocal[svc.LocalID] = svc
		}
		// Index by serviceKey only when unique so duplicate aliases cannot cross-match policies.
		if svc.ServiceKey != "" {
			// Leave keys previously marked ambiguous unindexed so fallback lookups fail closed.
			if _, ambiguous := ambiguousKeys[svc.ServiceKey]; ambiguous {
				continue
			}
			// Remove previously indexed entries upon seeing a duplicate serviceKey.
			if _, exists := byKey[svc.ServiceKey]; exists {
				delete(byKey, svc.ServiceKey)
				ambiguousKeys[svc.ServiceKey] = struct{}{}
				continue
			}
			byKey[svc.ServiceKey] = svc
		}
	}
	return byLocal, byKey
}

// lookupResolvedServiceForCache matches a service or operation binding to its resolved contract
// by localId first, falling back to serviceKey only when that key is unique.
func lookupResolvedServiceForCache(
	localID, serviceKey string,
	byLocal, byKey map[string]*resolvedServiceContract,
) *resolvedServiceContract {
	// Prefer exact localId matching so multiple aliases of one service stay isolated.
	if localID != "" {
		if svc := byLocal[localID]; svc != nil {
			return svc
		}
	}
	// Fall back to unique serviceKey matching when localId is absent or unindexed.
	if serviceKey != "" {
		return byKey[serviceKey]
	}
	return nil
}

// indexManifestPinsByEndpoint groups manifest operation pins by service binding and endpointId
// for scoped GraphQL document and contract digest inspection.
func indexManifestPinsByEndpoint(pins []ManifestV2OperationPin) map[serviceEndpointPinKey][]ManifestV2OperationPin {
	byEndpoint := make(map[serviceEndpointPinKey][]ManifestV2OperationPin, len(pins))
	for _, pin := range pins {
		// Ignore pins lacking an endpointId so unrelated contracts never collide on "".
		if pin.EndpointID == "" {
			continue
		}
		// Scope pins by localId when present so multiple aliases of the same service never collide.
		if pin.ServiceLocalID != "" {
			k := serviceEndpointPinKey{serviceRef: "local:" + pin.ServiceLocalID, endpointID: pin.EndpointID}
			byEndpoint[k] = append(byEndpoint[k], pin)
			continue
		}
		// Index by serviceKey only when localId is absent so anonymous pins still match their service.
		if pin.Service != "" {
			k := serviceEndpointPinKey{serviceRef: "key:" + pin.Service, endpointID: pin.EndpointID}
			byEndpoint[k] = append(byEndpoint[k], pin)
		}
	}
	return byEndpoint
}

// matchingPinsForServiceEndpoint returns manifest pins scoped to svc for endpointID.
func matchingPinsForServiceEndpoint(
	svc resolvedServiceContract,
	endpointID string,
	pinsByEndpoint map[serviceEndpointPinKey][]ManifestV2OperationPin,
) []ManifestV2OperationPin {
	// Blank endpoint IDs cannot reliably associate pins with a contract.
	if endpointID == "" {
		return nil
	}
	// Prefer pins bound to the exact localId when the service contract declares one.
	if svc.LocalID != "" {
		if pins := pinsByEndpoint[serviceEndpointPinKey{serviceRef: "local:" + svc.LocalID, endpointID: endpointID}]; len(pins) > 0 {
			return pins
		}
	}
	// Fall back to anonymous serviceKey-scoped pins when no localId-scoped pins matched.
	if svc.ServiceKey != "" {
		return pinsByEndpoint[serviceEndpointPinKey{serviceRef: "key:" + svc.ServiceKey, endpointID: endpointID}]
	}
	return nil
}

// collectLifecycleOperationIDs gathers every operation ID referenced by lifecycle entries or bindings.
func collectLifecycleOperationIDs(manifest *UnifiedAppManifestV2) map[string]struct{} {
	ids := make(map[string]struct{})
	for _, entry := range manifest.Entries {
		// Only lifecycle entries are barred from explicitly caching invoked operations.
		if entry.Kind != "lifecycle" {
			continue
		}
		for _, opID := range unionEntryOps(entry) {
			ids[opID] = struct{}{}
		}
	}
	for _, lc := range manifest.Lifecycle {
		for _, opID := range lc.OperationIDs {
			ids[opID] = struct{}{}
		}
	}
	return ids
}

// validateCachePolicyConfig enforces allowed keys, bounded ttlMs/staleMs, valid scope,
// non-empty key entries, and known clearedBy operation names.
func validateCachePolicyConfig(raw any, ownerLabel string, serviceOps []resolvedOperationContract) error {
	cfg, ok := raw.(map[string]any)
	// Reject non-object or explicit null cache policy entries.
	if !ok || cfg == nil {
		return fmt.Errorf("%s cache policy must be an object", ownerLabel)
	}
	// Reject unknown fields so typos or unsupported policy knobs fail loudly at plan time.
	for k := range cfg {
		switch k {
		case "ttlMs", "staleMs", "scope", "key", "clearedBy":
		default:
			return fmt.Errorf("%s cache policy contains unknown field %q", ownerLabel, k)
		}
	}
	rawTTL, hasTTL := cfg["ttlMs"]
	// Every cache policy requires an explicit positive bounded ttlMs.
	if !hasTTL {
		return fmt.Errorf("%s cache policy requires ttlMs", ownerLabel)
	}
	if _, err := parseBoundedCacheDurationMs(rawTTL, ownerLabel+" cache ttlMs"); err != nil {
		return err
	}
	// Validate optional staleMs against the same 24h ceiling so total max age (ttlMs + staleMs) stays bounded.
	if rawStale, hasStale := cfg["staleMs"]; hasStale {
		if _, err := parseBoundedCacheDurationMs(rawStale, ownerLabel+" cache staleMs"); err != nil {
			return err
		}
	}
	// Validate optional scope against the closed global/user/tenant isolation set.
	if rawScope, hasScope := cfg["scope"]; hasScope {
		scope, ok := rawScope.(string)
		if !ok || (scope != "global" && scope != "user" && scope != "tenant") {
			return fmt.Errorf("%s cache scope must be global, user, or tenant", ownerLabel)
		}
	}
	// Validate optional key entries are non-empty strings so cache key composition stays deterministic.
	if rawKey, hasKey := cfg["key"]; hasKey {
		if err := validateCacheKey(rawKey, ownerLabel); err != nil {
			return err
		}
	}
	// Validate optional clearedBy entries reference real declared operations on this service (invalidation-only).
	if rawClearedBy, hasClearedBy := cfg["clearedBy"]; hasClearedBy {
		if err := validateCacheClearedBy(rawClearedBy, ownerLabel, serviceOps); err != nil {
			return err
		}
	}
	return nil
}

// parseBoundedCacheDurationMs validates a positive finite integer millisecond duration within 24 hours.
func parseBoundedCacheDurationMs(raw any, label string) (int64, error) {
	var ms int64
	switch v := raw.(type) {
	case float64:
		// Reject NaN, Infinity, and fractional numbers decoded from JSON.
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
			return 0, fmt.Errorf("%s must be a positive finite integer between 1 and %d", label, maxCachePolicyTTLMs)
		}
		// Reject out-of-range floats before int64 conversion to prevent signed integer overflow.
		if v < 1 || v > float64(maxCachePolicyTTLMs) {
			return 0, fmt.Errorf("%s must be between 1 and %d", label, maxCachePolicyTTLMs)
		}
		ms = int64(v)
	case int:
		ms = int64(v)
	case int64:
		ms = v
	case json.Number:
		parsed, err := v.Int64()
		// Reject unparseable, fractional, or overflowing JSON number literals.
		if err != nil {
			return 0, fmt.Errorf("%s must be a positive finite integer between 1 and %d", label, maxCachePolicyTTLMs)
		}
		ms = parsed
	default:
		// Reject non-numeric duration types (strings, booleans, arrays, objects, or nil).
		return 0, fmt.Errorf("%s must be a positive finite integer between 1 and %d", label, maxCachePolicyTTLMs)
	}
	// Enforce the positive 24h ceiling uniformly across all numeric representations.
	if ms < 1 || ms > maxCachePolicyTTLMs {
		return 0, fmt.Errorf("%s must be between 1 and %d", label, maxCachePolicyTTLMs)
	}
	return ms, nil
}

// extractCacheStringList extracts a string slice from a decoded JSON array or Go []string value.
func extractCacheStringList(raw any, label, arrayErr string) ([]string, error) {
	switch v := raw.(type) {
	case []any:
		names := make([]string, 0, len(v))
		for _, item := range v {
			s, ok := item.(string)
			// Reject non-string entries inside decoded JSON string arrays.
			if !ok {
				return nil, fmt.Errorf("%s entries must be non-empty strings", label)
			}
			names = append(names, s)
		}
		return names, nil
	case []string:
		return v, nil
	default:
		// Reject non-array values so malformed policy fields never silently coerce to empty lists.
		return nil, fmt.Errorf("%s %s", label, arrayErr)
	}
}

// validateCacheKey ensures cache key entries are non-empty strings.
func validateCacheKey(raw any, ownerLabel string) error {
	label := ownerLabel + " cache key"
	entries, err := extractCacheStringList(raw, label, "must be an array of strings")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		// Reject blank key entries that would produce ambiguous cache keys.
		if strings.TrimSpace(entry) == "" {
			return fmt.Errorf("%s entries must be non-empty strings", label)
		}
	}
	return nil
}

// validateCacheClearedBy ensures clearedBy entries are non-empty strings referencing real operations on the service.
func validateCacheClearedBy(raw any, ownerLabel string, serviceOps []resolvedOperationContract) error {
	label := ownerLabel + " cache clearedBy"
	names, err := extractCacheStringList(raw, label, "must be an array of operation names")
	if err != nil {
		return err
	}
	declared := make(map[string]struct{}, len(serviceOps))
	for _, op := range serviceOps {
		declared[op.Operation] = struct{}{}
	}
	for _, name := range names {
		trimmed := strings.TrimSpace(name)
		// Reject blank operation names so invalidation targets stay unambiguous.
		if trimmed == "" {
			return fmt.Errorf("%s entries must be non-empty strings", label)
		}
		// Reject unknown invalidation triggers so typos fail loudly without granting any execution authority.
		if _, exists := declared[trimmed]; !exists {
			return fmt.Errorf("%s references unknown operation %q", label, trimmed)
		}
	}
	return nil
}

// serviceHasEligibleCachedRead reports whether a service contains at least one non-lifecycle,
// non-SSE read operation with a non-zero contract digest eligible for caching.
func serviceHasEligibleCachedRead(
	svc resolvedServiceContract,
	pinsByEndpoint map[serviceEndpointPinKey][]ManifestV2OperationPin,
	lifecycleOpIDs map[string]struct{},
) bool {
	for _, op := range svc.Operations {
		// Skip operations invoked by lifecycle hooks because connect/webhook hooks must never serve cached reads.
		if op.ID != "" {
			if _, inLifecycle := lifecycleOpIDs[op.ID]; inLifecycle {
				continue
			}
		}
		matchingPins := matchingPinsForServiceEndpoint(svc, op.EndpointID, pinsByEndpoint)
		// When pins exist for this service binding and endpoint, require at least one non-lifecycle pin
		// to pass eligibility instead of short-circuiting with nil pin metadata.
		if len(matchingPins) > 0 {
			for _, pin := range matchingPins {
				// Exclude pins invoked by lifecycle hooks.
				if _, inLifecycle := lifecycleOpIDs[pin.ID]; inLifecycle {
					continue
				}
				// Reject pins with empty or all-zero digests even if the resolved contract carries a digest.
				if isZeroContractDigest(pin.ContractDigest) || isZeroContractDigest(op.ContractDigest) {
					continue
				}
				protocol := pin.Protocol
				// Fall back to the resolved operation protocol when the pin omits it.
				if protocol == "" {
					protocol = op.Protocol
				}
				if isEligibleCacheOperation(protocol, pin.ContractDigest, op.ProtocolMeta, pin.ProtocolMeta) {
					return true
				}
			}
			continue
		}
		// No pins matched this service binding and endpoint; evaluate the resolved contract directly.
		if isEligibleCacheOperation(op.Protocol, op.ContractDigest, op.ProtocolMeta, nil) {
			return true
		}
	}
	return false
}

// validateExplicitOperationCacheTarget enforces strict read/digest/non-SSE/non-lifecycle checks on op.policy.cache.
func validateExplicitOperationCacheTarget(
	pin ManifestV2OperationPin,
	svc resolvedServiceContract,
	lifecycleOpIDs map[string]struct{},
) error {
	// Reject caching operations invoked by lifecycle hooks because connect/webhook hooks must never serve stale responses.
	if _, inLifecycle := lifecycleOpIDs[pin.ID]; inLifecycle {
		return fmt.Errorf("operation %q cannot enable cache policy because it is used by a lifecycle entry", pin.Operation)
	}
	var resolvedOp *resolvedOperationContract
	for i := range svc.Operations {
		// Match the operation pin to its resolved service contract by endpoint ID or operation name.
		if svc.Operations[i].EndpointID == pin.EndpointID || svc.Operations[i].Operation == pin.Operation {
			resolvedOp = &svc.Operations[i]
			break
		}
	}
	// Require a valid non-zero contract digest on both the pin and its resolved service operation.
	if isZeroContractDigest(pin.ContractDigest) || (resolvedOp != nil && isZeroContractDigest(resolvedOp.ContractDigest)) {
		return fmt.Errorf("operation %q cannot enable cache policy without a non-zero contractDigest", pin.Operation)
	}
	protocol := pin.Protocol
	var opMeta map[string]any
	// Fall back to the resolved service contract's protocol metadata when the pin omits fields.
	if resolvedOp != nil {
		if protocol == "" {
			protocol = resolvedOp.Protocol
		}
		opMeta = resolvedOp.ProtocolMeta
	}
	// Reject streaming SSE endpoints because cached replay breaks incremental event delivery.
	if isStreamingSSEOperation(opMeta) || isStreamingSSEOperation(pin.ProtocolMeta) {
		return fmt.Errorf("operation %q cannot enable cache policy because it uses SSE streaming", pin.Operation)
	}
	// Fail closed for mutating HTTP methods or non-query GraphQL operations.
	if !isEligibleCacheReadMethod(protocol, opMeta, pin.ProtocolMeta) {
		return fmt.Errorf("operation %q cannot enable cache policy because only GET, HEAD, and GraphQL query operations are cacheable", pin.Operation)
	}
	return nil
}

// isEligibleCacheOperation checks digest presence, non-SSE streaming, and cacheable read method semantics.
func isEligibleCacheOperation(protocol, contractDigest string, opMeta, pinMeta map[string]any) bool {
	// Reject empty or placeholder digests so cache keys stay bound to immutable contract revisions.
	if isZeroContractDigest(contractDigest) {
		return false
	}
	// Exclude streaming SSE responses regardless of HTTP verb.
	if isStreamingSSEOperation(opMeta) || isStreamingSSEOperation(pinMeta) {
		return false
	}
	return isEligibleCacheReadMethod(protocol, opMeta, pinMeta)
}

// isZeroContractDigest reports whether a digest is empty or an all-zero sha256 placeholder.
func isZeroContractDigest(digest string) bool {
	// Normalize case so uppercase prefixes like "SHA256:000..." are treated identically to lowercase.
	trimmed := strings.ToLower(strings.TrimSpace(digest))
	// Treat blank digests as missing.
	if trimmed == "" {
		return true
	}
	hexPart := strings.TrimPrefix(trimmed, "sha256:")
	// Reject prefix-only strings lacking digest bytes.
	if hexPart == "" {
		return true
	}
	for i := 0; i < len(hexPart); i++ {
		// Return early once any non-zero character proves the digest is populated.
		if hexPart[i] != '0' {
			return false
		}
	}
	return true
}

// isStreamingSSEOperation reports whether either protocolMeta map marks the operation as SSE streaming.
func isStreamingSSEOperation(meta map[string]any) bool {
	// Missing metadata cannot assert SSE streaming.
	if meta == nil {
		return false
	}
	isSSE, _ := meta["sse"].(bool)
	return isSSE
}

// isEligibleCacheReadMethod returns true only for GET/HEAD operations or GraphQL query operations.
func isEligibleCacheReadMethod(protocol string, opMeta, pinMeta map[string]any) bool {
	// Inspect GraphQL documents from both pinMeta and opMeta so mutations/subscriptions are rejected even over GET.
	if docs, found := extractGraphQLDocuments(pinMeta, opMeta); found {
		return allGraphQLDocumentsAreQueries(docs)
	}
	// GraphQL operations without parsed documents qualify only when explicitly marked as query operations.
	if strings.EqualFold(protocol, "graphql") {
		if kind := lookupMetaString("operationKind", pinMeta, opMeta); kind != "" {
			return strings.EqualFold(kind, "query")
		}
		return strings.EqualFold(lookupMetaString("method", pinMeta, opMeta), "QUERY")
	}
	// Non-GraphQL operations are cacheable only for safe HTTP read verbs (GET or HEAD).
	method := lookupMetaString("method", pinMeta, opMeta)
	return strings.EqualFold(method, "GET") || strings.EqualFold(method, "HEAD")
}

// extractGraphQLDocuments collects graphqlDocuments across both pinMeta and opMeta so neither
// metadata layer can shadow a mutation or subscription declared in the other.
func extractGraphQLDocuments(pinMeta, opMeta map[string]any) ([]any, bool) {
	var combined []any
	found := false
	for _, meta := range []map[string]any{pinMeta, opMeta} {
		// Skip absent metadata maps while still inspecting both pin and contract layers.
		if meta == nil {
			continue
		}
		if raw, ok := meta["graphqlDocuments"]; ok {
			found = true
			docs, isSlice := raw.([]any)
			// Treat malformed non-slice or empty graphqlDocuments as present and invalid so callers fail closed.
			if !isSlice || len(docs) == 0 {
				return nil, true
			}
			combined = append(combined, docs...)
		}
	}
	return combined, found
}

// allGraphQLDocumentsAreQueries returns true only when at least one GraphQL document exists and all are queries.
func allGraphQLDocumentsAreQueries(docs []any) bool {
	// Empty or unparseable document lists cannot prove read-only GraphQL semantics.
	if len(docs) == 0 {
		return false
	}
	for _, doc := range docs {
		docMap, ok := doc.(map[string]any)
		// Reject malformed non-object entries.
		if !ok {
			return false
		}
		kind, _ := docMap["operationKind"].(string)
		// Fail closed if any document is a mutation, subscription, or lacks operationKind.
		if !strings.EqualFold(kind, "query") {
			return false
		}
	}
	return true
}

// lookupMetaString reads the first non-empty string value for key from pinMeta or opMeta.
func lookupMetaString(key string, pinMeta, opMeta map[string]any) string {
	for _, meta := range []map[string]any{pinMeta, opMeta} {
		// Skip absent metadata maps while preferring pin-level metadata over contract defaults.
		if meta == nil {
			continue
		}
		if val, ok := meta[key].(string); ok && strings.TrimSpace(val) != "" {
			return strings.TrimSpace(val)
		}
	}
	return ""
}

// hydrateManifestFromInspectedBundle validates and canonical-hashes the QuickJS-inspected Manifest v2 bytes,
// returning the decoded manifest (carrying real Zod and native provider schemas), standard JSON bytes, and canonical digest.
func hydrateManifestFromInspectedBundle(inspectedRaw json.RawMessage) (*UnifiedAppManifestV2, json.RawMessage, string, error) {
	parsed, canonical, err := parseUnifiedAppManifestV2Canonical(inspectedRaw)
	// Fail closed if the QuickJS-inspected manifest fails strict Manifest v2 validation or canonicalization.
	if err != nil {
		return nil, nil, "", workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: "unified app bundle inspection produced invalid manifest v2"}
	}
	sum := sha256.Sum256(canonical)
	// Preserve inspectedRaw (standard JSON integer formatting) rather than canonicaljson's scientific-notation integers (e.g. 2e1)
	// so downstream encoding/json int struct decoders parse stored manifests cleanly while CanonicalManifestV2Digest matches 1-for-1.
	return parsed, append(json.RawMessage(nil), inspectedRaw...), "sha256:" + hex.EncodeToString(sum[:]), nil
}

// loadServiceSnapshotOperations loads all immutable endpoints and optional version metadata for (serviceID, serviceVersionID),
// deriving self-contained H2 input/output JSON Schemas, inherited per-operation policies, and the canonical contract digest.
func loadServiceSnapshotOperations(
	ctx context.Context,
	endpointRepo store.ServiceContractEndpointSelectionBatchStore,
	metaRepo store.ServiceContractMetadataBatchStore,
	targetLabel string,
	localID string,
	serviceID, serviceVersionID uuid.UUID,
	published *store.PublishedService,
) ([]resolvedOperationContract, []string, []uuid.UUID, string, error) {
	matches, err := endpointRepo.ListServiceContractEndpointsForSelections(ctx, []store.ServiceContractEndpointSelection{{
		SelectionIndex:   0,
		ServiceID:        serviceID,
		ServiceVersionID: serviceVersionID,
		SelectAll:        true,
	}}, nil)
	// Surface endpoint storage outages as 503 rather than planning against empty operation lists.
	if err != nil {
		return nil, nil, nil, "", workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: fmt.Sprintf("failed to load contracts for %s", targetLabel)}
	}
	var svcMeta *fusedobject.ServiceMetadata
	var contractDigest string
	// Load version-pinned service metadata upfront so shared schema $defs resolve for H2 operation schemas
	// and the service contract digest stays anchored to the immutable snapshot hash.
	if metaRepo != nil {
		metas, metaErr := metaRepo.ListServiceContractMetadata(ctx, []store.ServiceContractMetadataRef{{ServiceID: serviceID, ServiceVersionID: serviceVersionID}})
		// Propagate metadata lookup failures as 503 instead of silently changing the contract digest source.
		if metaErr != nil {
			return nil, nil, nil, "", workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: fmt.Sprintf("failed to load contract metadata for %s", targetLabel)}
		}
		svcMeta = metas[store.ServiceContractMetadataRef{ServiceID: serviceID, ServiceVersionID: serviceVersionID}]
		// Initialize shared definition lookup indices for stores that do not pre-populate DefinitionIndex on read.
		if svcMeta != nil {
			// Prepare the definition index lazily when reading raw unindexed metadata fixtures.
			if svcMeta.DefinitionIndex == nil {
				_ = schemacontract.PrepareDefinitions(svcMeta)
			}
			contractDigest = hashJSONContract(svcMeta)
		}
	}
	ops := make([]resolvedOperationContract, 0, len(matches))
	opNames := make([]string, 0, len(matches))
	endpointIDs := make([]uuid.UUID, 0, len(matches))
	for _, m := range matches {
		inSchema, outSchema := deriveResolvedEndpointSchemas(m.Endpoint, svcMeta)
		var inheritedOpPolicy map[string]any
		// Inherit published per-operation .use(...) policy defaults unless overridden later in Pass 2 by local .use(...).
		if published != nil && len(published.OperationPolicies) > 0 {
			inheritedOpPolicy = cloneJSONMap(lookupPublishedOperationPolicy(published.OperationPolicies, m.Endpoint.Name))
		}
		ops = append(ops, resolvedOperationContract{
			ID:             fmt.Sprintf("op_%s_%s", sanitizeIdentifier(localID), sanitizeIdentifier(m.Endpoint.Name)),
			Operation:      m.Endpoint.Name,
			StableKey:      endpointStableKey(m.Endpoint),
			EndpointID:     m.Endpoint.ID.String(),
			Protocol:       "rest",
			ContractDigest: hashJSONContract(m.Endpoint),
			Description:    strings.TrimSpace(m.Endpoint.Description),
			ProtocolMeta: map[string]any{
				"method":    m.Endpoint.Method,
				"sse":       endpointDeclaresSSE(m.Endpoint),
				"paginated": m.Endpoint.Pagination != nil,
			},
			Policy:       inheritedOpPolicy,
			InputSchema:  inSchema,
			OutputSchema: outSchema,
		})
		opNames = append(opNames, m.Endpoint.Name)
		endpointIDs = append(endpointIDs, m.Endpoint.ID)
	}
	// Fall back to hashing resolved operations when metadata rows are absent or produce an empty digest.
	if contractDigest == "" {
		contractDigest = hashJSONContract(ops)
	}
	return ops, opNames, endpointIDs, contractDigest, nil
}

// buildServiceCompiledPolicy materializes the optional Manifest v2 service compiledPolicy map
// when timeout, retry, or inherited cache defaults are present, returning nil when all are unset.
func buildServiceCompiledPolicy(resolvedPol *ResolvedOperationPolicy, publishedCache map[string]any) map[string]any {
	// Return nil so Manifest v2 omits compiledPolicy entirely when zero service-level policies apply.
	if (resolvedPol == nil || (resolvedPol.TimeoutMs == nil && resolvedPol.RetryConfig == nil)) && len(publishedCache) == 0 {
		return nil
	}
	polMap := map[string]any{}
	// Attach merged timeout in milliseconds when configured.
	if resolvedPol != nil && resolvedPol.TimeoutMs != nil {
		polMap["timeoutMs"] = *resolvedPol.TimeoutMs
	}
	// Attach merged retry policy configuration when configured.
	if resolvedPol != nil && resolvedPol.RetryConfig != nil {
		polMap["retryConfig"] = resolvedPol.RetryConfig
	}
	// Seed published cache defaults so Pass 2 preserves them unless overridden locally.
	if len(publishedCache) > 0 {
		polMap["cache"] = cloneJSONMap(publishedCache)
	}
	return polMap
}

// deriveResolvedEndpointSchemas projects a pinned provider endpoint's flat execution input schema
// and 2xx JSON output schema into self-contained JSON Schema objects matching Engine runtime execution 1-for-1.
func deriveResolvedEndpointSchemas(endpoint fusedobject.Endpoint, svcMeta *fusedobject.ServiceMetadata) (map[string]any, map[string]any) {
	// fallback mints a fresh unconstrained JSON Schema object whenever an endpoint omits structured parameters or responses.
	fallback := func() map[string]any { return map[string]any{"type": "object"} }

	inExport := &appOpenAPIExport{components: make(map[string]any)}
	inScope := &appOpenAPISchemaScope{export: inExport, namespace: "Def_"}
	// Bind the immutable version's shared definition dictionary when available.
	if svcMeta != nil {
		inScope.index = svcMeta.DefinitionIndex
	}
	rawIn, inErr := physicalOpenAPIInputSchema(endpoint, inScope)
	inSchema := fallback()
	// Materialize the flat parameter + request-body schema into a standalone JSON Schema when projection succeeds.
	if inErr == nil && inExport.err == nil && len(rawIn) > 0 {
		// Replace the generic object fallback only when component expansion yields a non-empty schema object.
		if resolved := standaloneJSONSchemaFromOpenAPIScope(rawIn, inExport.components); len(resolved) > 0 {
			inSchema = resolved
		}
	}

	outExport := &appOpenAPIExport{components: make(map[string]any)}
	outScope := &appOpenAPISchemaScope{export: outExport, namespace: "Def_"}
	// Share the same version-pinned definition dictionary for 2xx response schema resolution.
	if svcMeta != nil {
		outScope.index = svcMeta.DefinitionIndex
	}
	successSchemas := physicalSuccessSchemas(endpoint, outScope)
	outSchema := fallback()
	// Combine documented 2xx representations into a self-contained JSON Schema, falling back only when absent or unstructured.
	if outExport.err == nil && len(successSchemas) > 0 {
		combined := combineSuccessResultSchemas(successSchemas, fallback())
		// Replace the generic object fallback only when standalone component expansion yields a non-empty schema object.
		if resolved := standaloneJSONSchemaFromOpenAPIScope(combined, outExport.components); len(resolved) > 0 {
			outSchema = resolved
		}
	}
	return inSchema, outSchema
}

// standaloneJSONSchemaFromOpenAPIScope inlines non-cyclic OpenAPI component references into root
// while rewriting cyclic back-edges onto local "#/$defs/<key>" entries so the returned JSON Schema is self-contained.
func standaloneJSONSchemaFromOpenAPIScope(root map[string]any, components map[string]any) map[string]any {
	// Nil roots normalize to an empty map for caller fallback handling.
	if root == nil {
		return nil
	}
	active := make(map[string]bool)
	neededDefs := make(map[string]bool)
	defs := make(map[string]any)

	var expand func(node any) any
	// expandComponent resolves one "#/components/schemas/<key>" target with cycle detection.
	expandComponent := func(key string) any {
		// Break recursive schema cycles by emitting a local JSON Schema $defs pointer.
		if active[key] {
			neededDefs[key] = true
			return map[string]any{"$ref": "#/$defs/" + key}
		}
		target, exists := components[key]
		// Unknown component references degrade safely to an unconstrained object map rather than dangling pointers.
		if !exists {
			return map[string]any{}
		}
		active[key] = true
		expanded := expand(target)
		delete(active, key)
		// Record the expanded definition in root $defs whenever a descendant hit a recursive back-edge to this key.
		if neededDefs[key] {
			defs[key] = expanded
		}
		return expanded
	}

	// expand recursively rewrites hoisted OpenAPI "#/components/schemas/<key>" pointers into inline objects or local $defs refs.
	expand = func(node any) any {
		// Dispatch traversal by JSON value kind so booleans, objects, and arrays normalize recursively.
		switch typed := node.(type) {
		case bool:
			// Represent boolean JSON Schemas as equivalent object schemas for strict map-typed Manifest v2 consumers.
			if typed {
				return map[string]any{}
			}
			return map[string]any{"not": map[string]any{}}
		case map[string]any:
			// Follow hoisted OpenAPI component pointers directly when "$ref" is the sole or primary schema reference.
			if ref, ok := typed["$ref"].(string); ok && strings.HasPrefix(ref, "#/components/schemas/") {
				key := strings.TrimPrefix(ref, "#/components/schemas/")
				resolved := expandComponent(key)
				// When the referrer carried no sibling annotations, return the resolved target directly.
				if len(typed) == 1 {
					return resolved
				}
				merged := make(map[string]any, len(typed)+4)
				// Copy resolved target keywords first so sibling referrer annotations (such as description) take precedence.
				if resMap, isMap := resolved.(map[string]any); isMap {
					for k, v := range resMap {
						merged[k] = v
					}
				}
				for k, v := range typed {
					// Omit the consumed OpenAPI component $ref while preserving sibling keywords (e.g. description).
					if k == "$ref" {
						continue
					}
					merged[k] = expand(v)
				}
				return merged
			}
			out := make(map[string]any, len(typed))
			for k, v := range typed {
				out[k] = expand(v)
			}
			return out
		case []any:
			out := make([]any, len(typed))
			for i := range typed {
				out[i] = expand(typed[i])
			}
			return out
		default:
			return node
		}
	}

	expandedRoot, ok := expand(root).(map[string]any)
	// Guard against non-map roots even though callers always pass a JSON Schema map.
	if !ok || expandedRoot == nil {
		return nil
	}
	// Attach local $defs only when at least one recursive cycle required a named definition anchor.
	if len(defs) > 0 {
		existingDefs, _ := expandedRoot["$defs"].(map[string]any)
		mergedDefs := make(map[string]any, len(existingDefs)+len(defs))
		for k, v := range existingDefs {
			mergedDefs[k] = v
		}
		for k, v := range defs {
			mergedDefs[k] = v
		}
		expandedRoot["$defs"] = mergedDefs
	}
	return expandedRoot
}

// enrichNativeManifestEntries populates provider endpoint descriptions onto exported kind: "native"
// entries when the author did not specify a custom description, keeping analysis.Manifest synchronized.
func enrichNativeManifestEntries(
	analysis *compilerAnalyzeResult,
	manifest *UnifiedAppManifestV2,
	resolvedServices []resolvedServiceContract,
) error {
	// Nothing to enrich when either manifest or resolved service contracts are empty.
	if analysis == nil || manifest == nil || len(resolvedServices) == 0 {
		return nil
	}
	descByOpID := make(map[string]string)
	for _, svc := range resolvedServices {
		for _, op := range svc.Operations {
			// Index non-empty endpoint descriptions by operation ID for O(1) lookup.
			if op.ID != "" && op.Description != "" {
				descByOpID[op.ID] = op.Description
			}
		}
	}
	// Skip re-marshaling when no resolved endpoints carry descriptions.
	if len(descByOpID) == 0 {
		return nil
	}
	changed := false
	for i := range manifest.Entries {
		entry := &manifest.Entries[i]
		// Only hydrate missing descriptions on native passthrough entries.
		if entry.Kind != "native" || entry.Description != "" {
			continue
		}
		// Copy the pinned endpoint description when available.
		if desc := descByOpID[entry.NativeOperationID]; desc != "" {
			entry.Description = desc
			changed = true
		}
	}
	// Keep raw analysis.Manifest bytes aligned with manifest before Pass 3 embeds prebuiltManifest.
	if changed {
		raw, err := json.Marshal(manifest)
		// Propagate unexpected serialization failures rather than leaving analysis.Manifest out of sync.
		if err != nil {
			return err
		}
		analysis.Manifest = raw
	}
	return nil
}

var asciiAlnumWordsPattern = regexp.MustCompile(`[A-Za-z0-9]+`)

// camelCaseOperationAlias mirrors execution/src/aliases.ts operationIdentifier(value, "op")
// so per-operation .use(...) and clearedBy aliases resolve identically between TypeScript and Go.
func camelCaseOperationAlias(value string) string {
	words := asciiAlnumWordsPattern.FindAllString(value, -1)
	// Fallback prefix matches operationIdentifier(value, "op") when an identifier lacks ASCII alphanumerics.
	if len(words) == 0 {
		return "op"
	}
	var b strings.Builder
	for i, w := range words {
		// Lowercase the leading character of the first word and uppercase subsequent word boundaries.
		if i == 0 {
			b.WriteString(strings.ToLower(w[:1]))
		} else {
			b.WriteString(strings.ToUpper(w[:1]))
		}
		b.WriteString(w[1:])
	}
	out := b.String()
	// Prefix leading digits with "op" so the identifier remains dot-accessible in TypeScript.
	if out[0] >= '0' && out[0] <= '9' {
		return "op" + out
	}
	return out
}

// matchByOperationNameOrAlias resolves candidate against items using 3-tier precedence:
// (1) exact name match, (2) unambiguous camelCase operation alias match, and (3) unambiguous case-insensitive match.
func matchByOperationNameOrAlias[T any](items []T, nameOf func(T) string, candidate string) (T, bool) {
	var zero T
	for _, item := range items {
		// Tier 1: exact provider operation name match takes highest precedence.
		if nameOf(item) == candidate {
			return item, true
		}
	}
	candidateAlias := camelCaseOperationAlias(candidate)
	var aliasMatch T
	aliasCount := 0
	for _, item := range items {
		name := nameOf(item)
		// Tier 2: match camelCase ServiceRef property aliases in either direction (e.g. getIssue <-> GetIssue).
		if camelCaseOperationAlias(name) == candidate || name == candidateAlias {
			aliasMatch = item
			aliasCount++
		}
	}
	// Accept camelCase alias fallback only when unambiguous across all candidate items.
	if aliasCount == 1 {
		return aliasMatch, true
	}
	var ciMatch T
	ciCount := 0
	for _, item := range items {
		// Tier 3: allow case-insensitive fallback only when unambiguous across all candidate items.
		if strings.EqualFold(nameOf(item), candidate) {
			ciMatch = item
			ciCount++
		}
	}
	// Fail closed when zero items matched or multiple items collided case-insensitively.
	if ciCount == 1 {
		return ciMatch, true
	}
	return zero, false
}

// lookupPublishedOperationPolicy matches an endpoint name against published per-operation policies
// using the shared 3-tier exact / camelCase alias / unambiguous case-insensitive matcher.
func lookupPublishedOperationPolicy(policies map[string]map[string]any, endpointName string) map[string]any {
	// Fast-path empty policy maps without allocating sorted key slices.
	if len(policies) == 0 {
		return nil
	}
	keys := sortedMapKeys(policies)
	matchedKey, ok := matchByOperationNameOrAlias(keys, func(k string) string { return k }, endpointName)
	// Return nil when no unambiguous policy entry matches endpointName.
	if !ok {
		return nil
	}
	return policies[matchedKey]
}

// cloneJSONMap deep-copies a JSON-compatible map via JSON round-trip so callers never mutate shared policy maps.
func cloneJSONMap(src map[string]any) map[string]any {
	// Preserve nil vs non-nil omission semantics on optional Manifest v2 maps.
	if len(src) == 0 {
		return nil
	}
	raw, err := json.Marshal(src)
	// Return nil if src contains non-JSON-serializable values.
	if err != nil {
		return nil
	}
	var dst map[string]any
	// Return nil if JSON round-trip decoding fails unexpectedly.
	if json.Unmarshal(raw, &dst) != nil {
		return nil
	}
	return dst
}

// sortPlanPolicyEntries orders plan policy provenance rows deterministically by service then field.
func sortPlanPolicyEntries(entries []planPolicyEntry) {
	sort.Slice(entries, func(i, j int) bool {
		// Primary sort groups policy provenance rows by service reference.
		if entries[i].Service != entries[j].Service {
			return entries[i].Service < entries[j].Service
		}
		return entries[i].Field < entries[j].Field
	})
}

// mergePublishedServiceExtensions merges published dynamic_headers, auth_policy, cache_policy,
// and operation_policies with local useService(...) overrides while recording plan provenance rows.
func mergePublishedServiceExtensions(
	serviceRef string,
	published *store.PublishedService,
	globalPolicies []compilerPolicyDecl,
	svcRef compilerServiceRef,
	mergedDefaultHeaders map[string]string,
) (map[string]string, map[string]string, map[string]any, []planPolicyEntry) {
	extraEntries := make([]planPolicyEntry, 0)
	pubSource := ""
	// Construct the canonical published-service provenance label when inheriting from an extension.
	if published != nil {
		pubSource = "published_service:" + published.ServiceRef + "@" + published.Version
	}
	localSource := "use_service:" + serviceRef

	// Merge dynamic headers case-insensitively: published dynamic headers -> local useService dynamic headers,
	// ensuring local static defaultHeaders supersede inherited dynamicHeaders of the same header name and vice versa.
	outDefault := mergedDefaultHeaders
	dynByLower := make(map[string]struct {
		key    string
		val    string
		source string
	})
	// Seed published dynamic headers as the base layer before applying local useService overrides.
	if published != nil {
		for k, v := range published.DynamicHeaders {
			lower := strings.ToLower(strings.TrimSpace(k))
			// Drop inherited dynamic headers when the local useService declaration overrode that header with a static value.
			if hasHeaderCaseInsensitive(svcRef.DefaultHeaders, lower) {
				continue
			}
			dynByLower[lower] = struct {
				key    string
				val    string
				source string
			}{key: strings.TrimSpace(k), val: v, source: pubSource}
		}
	}
	for k, v := range svcRef.DynamicHeaders {
		lower := strings.ToLower(strings.TrimSpace(k))
		// Local dynamic headers supersede any inherited static default header sharing the same name.
		outDefault = deleteHeaderCaseInsensitive(outDefault, lower)
		dynByLower[lower] = struct {
			key    string
			val    string
			source string
		}{key: strings.TrimSpace(k), val: v, source: localSource}
	}
	var outDynamic map[string]string
	// Materialize the merged dynamic header map and record provenance entries only when non-empty.
	if len(dynByLower) > 0 {
		outDynamic = make(map[string]string, len(dynByLower))
		for lower, item := range dynByLower {
			outDynamic[item.key] = item.val
			extraEntries = append(extraEntries, planPolicyEntry{
				Service: serviceRef,
				Field:   "dynamic_headers." + lower,
				Value:   item.val,
				Source:  item.source,
			})
		}
	}

	// Merge auth policy: explicit local useService({ auth }) overrides published auth_policy defaults.
	var outAuth map[string]any
	if len(svcRef.AuthPolicy) > 0 {
		outAuth = cloneJSONMap(svcRef.AuthPolicy)
		extraEntries = append(extraEntries, planPolicyEntry{
			Service: serviceRef,
			Field:   "auth",
			Value:   outAuth,
			Source:  localSource,
		})
	} else if published != nil && len(published.AuthPolicy) > 0 {
		outAuth = cloneJSONMap(published.AuthPolicy)
		extraEntries = append(extraEntries, planPolicyEntry{
			Service: serviceRef,
			Field:   "auth",
			Value:   outAuth,
			Source:  pubSource,
		})
	}

	// Record cache policy provenance across published defaults, app-global cache(), and inline useService cache().
	hasInlineCache := hasPolicyCategory(svcRef.Policies, "cache")
	hasGlobalCache := hasPolicyCategory(globalPolicies, "cache")
	if !hasInlineCache && !hasGlobalCache && published != nil && len(published.CachePolicy) > 0 {
		extraEntries = append(extraEntries, planPolicyEntry{
			Service: serviceRef,
			Field:   "cache",
			Value:   cloneJSONMap(published.CachePolicy),
			Source:  pubSource,
		})
	}
	return outDefault, outDynamic, outAuth, extraEntries
}

// hasPolicyCategory reports whether decls contains a policy entry matching category.
func hasPolicyCategory(decls []compilerPolicyDecl, category string) bool {
	for _, d := range decls {
		// Match exact lowered compiler policy category names ("cache", "retry", "timeout").
		if d.Category == category {
			return true
		}
	}
	return false
}

// hasHeaderCaseInsensitive reports whether headers defines a key matching lowerKey case-insensitively.
func hasHeaderCaseInsensitive(headers map[string]string, lowerKey string) bool {
	for k := range headers {
		// Compare trimmed lowercase RFC 9110 header names.
		if strings.ToLower(strings.TrimSpace(k)) == lowerKey {
			return true
		}
	}
	return false
}

// deleteHeaderCaseInsensitive removes any header matching lowerKey without mutating the input map in place.
func deleteHeaderCaseInsensitive(headers map[string]string, lowerKey string) map[string]string {
	// Return early when there are no headers or no matching key to remove.
	if len(headers) == 0 || !hasHeaderCaseInsensitive(headers, lowerKey) {
		return headers
	}
	out := make(map[string]string, len(headers))
	for k, v := range headers {
		// Copy all headers except the superseded case-insensitive key.
		if strings.ToLower(strings.TrimSpace(k)) != lowerKey {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

type inheritedCompiledHookScript struct {
	bundleJS string
	mappings [][2]string // [origEntryID, targetEntryID]
}

// mergeInheritedPublishedServiceHooks compiles and merges non-overridden useConnect/useWebhook lifecycle
// hooks from consumed PublishedService extensions into analysis and manifest prior to grant checking and bundling.
func mergeInheritedPublishedServiceHooks(
	ctx context.Context,
	analysis *compilerAnalyzeResult,
	manifest *UnifiedAppManifestV2,
	resolvedServices []resolvedServiceContract,
	disabledFeatures []string,
) ([]inheritedCompiledHookScript, error) {
	// Skip hook compilation when no manifest exists or no consumed service carries a published hook bundle.
	if analysis == nil || manifest == nil {
		return nil, nil
	}
	localPhases := make(map[string]bool, len(manifest.Lifecycle))
	for _, lc := range manifest.Lifecycle {
		localPhases[lc.ServiceLocalID+"\x00"+lc.Phase] = true
	}

	scripts := make([]inheritedCompiledHookScript, 0)
	manifestChanged := false
	for _, svc := range resolvedServices {
		hb := svc.inheritedHookBundle
		// Only services backed by a published HookBundle with embedded source files can contribute executable hooks.
		if hb == nil || len(hb.Declarations) == 0 || len(hb.Files) == 0 {
			continue
		}
		missingPhases := make(map[string]bool)
		for _, decl := range hb.Declarations {
			// Inherit a published lifecycle hook phase only when the consuming app did not override it locally.
			if !localPhases[svc.LocalID+"\x00"+decl.Phase] {
				missingPhases[decl.Phase] = true
			}
		}
		// Skip compiling the published service bundle when the app overrode every declared hook phase locally.
		if len(missingPhases) == 0 {
			continue
		}
		script, changed, err := compileAndMergeSingleServiceHooks(ctx, analysis, manifest, svc, hb, missingPhases, disabledFeatures)
		// Abort planning if a consumed published service's hook bundle fails compilation against the pinned contract.
		if err != nil {
			return nil, err
		}
		// Record the compiled hook bundle only when at least one non-overridden lifecycle phase was spliced in.
		if changed {
			manifestChanged = true
			scripts = append(scripts, script)
		}
	}
	// Re-encode analysis.Manifest so grant extraction and Pass 3 prebuiltManifest include inherited lifecycle entries.
	if manifestChanged {
		raw, err := json.Marshal(manifest)
		// Surface unexpected manifest marshaling errors rather than continuing with unsynchronized bytes.
		if err != nil {
			return nil, err
		}
		analysis.Manifest = raw
	}
	return scripts, nil
}

// compileAndMergeSingleServiceHooks compiles one published service(...) hook bundle against svc's pinned contract
// and merges only the non-overridden lifecycle phases into the consuming app's Manifest v2 and admitted operations.
func compileAndMergeSingleServiceHooks(
	ctx context.Context,
	analysis *compilerAnalyzeResult,
	manifest *UnifiedAppManifestV2,
	svc resolvedServiceContract,
	hb *store.PublishedServiceHookBundle,
	missingPhases map[string]bool,
	disabledFeatures []string,
) (inheritedCompiledHookScript, bool, error) {
	hookFiles := make(map[string]string, len(hb.Files))
	for _, f := range hb.Files {
		hookFiles[f.Path] = f.Content
	}
	svcForHooks := svc
	cleanInnerRef := stripInlineServiceVersion(hb.ParentServiceRef)
	// Analyze the published service's hook source against its authored inner service ref (e.g. "@public/jira")
	// so Pass 2 AST effect tracing resolves inner useService(...) operation calls cleanly.
	if cleanInnerRef != "" {
		svcForHooks.ServiceKey = cleanInnerRef
	}
	hookAnalysis, hookManifest, err := runAnalyzePass(ctx, hookFiles, hb.EntryPath, disabledFeatures, []resolvedServiceContract{svcForHooks}, nil)
	// Surface Pass 2 compiler errors if the published hook source no longer resolves against the parent contract.
	if err != nil {
		return inheritedCompiledHookScript{}, false, err
	}

	// Re-bind the compiled hook manifest and admitted pins onto the consuming app's serviceKey while keeping
	// cleanInnerRef in parentLineage so QuickJS runtime dispatch sends fetch({ service: svc.ServiceKey, ... }).
	for i := range hookManifest.Services {
		hookManifest.Services[i].ServiceKey = svc.ServiceKey
		hookManifest.Services[i].ParentServiceRef = svc.ParentServiceRef
		// Append the authored inner parent ref so runtime resolvePinnedServiceKey maps inner handles back to svc.ServiceKey.
		if cleanInnerRef != "" {
			hookManifest.Services[i].ParentLineage = append(append([]string(nil), svc.ParentLineage...), cleanInnerRef)
		}
	}
	for i := range hookManifest.Operations {
		hookManifest.Operations[i].Service = svc.ServiceKey
	}
	for i := range hookAnalysis.AdmittedOperations {
		hookAnalysis.AdmittedOperations[i].Service = svc.ServiceKey
	}
	reboundHookManifest, err := json.Marshal(hookManifest)
	// Fail closed if re-encoding the rebound hook manifest fails unexpectedly.
	if err != nil {
		return inheritedCompiledHookScript{}, false, err
	}
	hookAnalysis.Manifest = reboundHookManifest

	wrappedFiles, err := wrapServiceFilesForHookBundle(hookFiles, hb.EntryPath, hb.RootLine, hb.RootColumn)
	// Fail closed if the persisted hook entry module cannot be wrapped for Pass 3 bundling.
	if err != nil {
		return inheritedCompiledHookScript{}, false, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: err.Error()}
	}
	hookBundle, err := runBundlePass(ctx, wrappedFiles, hb.EntryPath, hookAnalysis, nil)
	// Propagate esbuild or TypeScript bundling errors on the inherited hook module.
	if err != nil {
		return inheritedCompiledHookScript{}, false, err
	}

	hookEntriesByID := indexEntriesByID(hookManifest.Entries)
	hookOpsByID := indexOperationsByID(hookManifest.Operations)
	appOpIDByPair := make(map[string]string, len(manifest.Operations))
	for _, op := range manifest.Operations {
		appOpIDByPair[executionOperationKey(op.Service, op.Operation)] = op.ID
	}
	admittedSet := make(map[string]bool, len(analysis.AdmittedOperations))
	for _, adm := range analysis.AdmittedOperations {
		admittedSet[executionOperationKey(adm.Service, adm.Operation)] = true
	}
	svcOpsByName := make(map[string]resolvedOperationContract, len(svc.Operations))
	for _, op := range svc.Operations {
		svcOpsByName[op.Operation] = op
	}

	mappings := make([][2]string, 0, len(missingPhases))
	for _, lc := range hookManifest.Lifecycle {
		// Skip lifecycle phases that the consuming app already implemented locally.
		if !missingPhases[lc.Phase] {
			continue
		}
		origEntry, ok := hookEntriesByID[lc.HandlerEntryID]
		// Ignore malformed lifecycle bindings whose handler entry is missing from hookManifest.Entries.
		if !ok {
			continue
		}
		// remapOpID translates operation IDs from the published service's isolated manifest into the consuming app's manifest.
		remapOpID := func(hookOpID string) string {
			hPin, exists := hookOpsByID[hookOpID]
			// Preserve unknown IDs verbatim so downstream Manifest v2 validation catches any dangling reference.
			if !exists {
				return hookOpID
			}
			pair := executionOperationKey(svc.ServiceKey, hPin.Operation)
			// Reuse the consuming app's existing operation pin ID whenever the app already calls the same operation.
			if existingID, found := appOpIDByPair[pair]; found {
				return existingID
			}
			newOpID := fmt.Sprintf("op_%s_%s", sanitizeIdentifier(svc.LocalID), sanitizeIdentifier(hPin.Operation))
			// Disambiguate if an operation ID string already exists under another service alias.
			if _, idTaken := indexOperationsByID(manifest.Operations)[newOpID]; idTaken {
				newOpID = fmt.Sprintf("op_inh_%s_%s", sanitizeIdentifier(svc.LocalID), sanitizeIdentifier(hPin.Operation))
			}
			newPin := hPin
			newPin.ID = newOpID
			newPin.ServiceLocalID = svc.LocalID
			newPin.Service = svc.ServiceKey
			manifest.Operations = append(manifest.Operations, newPin)
			appOpIDByPair[pair] = newOpID
			// Admit the newly referenced hook operation into Pass 3 selectedOperations if not already present.
			if !admittedSet[pair] {
				resolvedOp := svcOpsByName[hPin.Operation]
				analysis.AdmittedOperations = append(analysis.AdmittedOperations, compilerBundleSelection{
					executionCompilerSelection: executionCompilerSelection{
						Service:          svc.ServiceKey,
						Operation:        hPin.Operation,
						ServiceID:        hPin.ServiceID,
						ServiceVersionID: hPin.ServiceVersionID,
						EndpointID:       hPin.EndpointID,
					},
					InputSchema:  resolvedOp.InputSchema,
					OutputSchema: resolvedOp.OutputSchema,
				})
				admittedSet[pair] = true
			}
			return newOpID
		}

		direct := make([]string, 0, len(origEntry.DirectOperationIds))
		for _, id := range origEntry.DirectOperationIds {
			direct = append(direct, remapOpID(id))
		}
		transitive := make([]string, 0, len(origEntry.TransitiveOperationIds))
		for _, id := range origEntry.TransitiveOperationIds {
			transitive = append(transitive, remapOpID(id))
		}
		lcOps := make([]string, 0, len(lc.OperationIDs))
		for _, id := range lc.OperationIDs {
			lcOps = append(lcOps, remapOpID(id))
		}

		targetEntryID := fmt.Sprintf("entry_lc_inherited_%s_%s", sanitizeIdentifier(svc.LocalID), lc.Phase)
		newEntry := origEntry
		newEntry.ID = targetEntryID
		newEntry.HandlerID = targetEntryID
		newEntry.DirectOperationIds = direct
		newEntry.TransitiveOperationIds = transitive
		newEntry.CalledAppExports = []string{}
		newEntry.ApprovedEntryCalls = []string{}
		manifest.Entries = append(manifest.Entries, newEntry)
		manifest.Lifecycle = append(manifest.Lifecycle, ManifestV2LifecycleBinding{
			Phase:          lc.Phase,
			ServiceLocalID: svc.LocalID,
			HandlerEntryID: targetEntryID,
			OperationIDs:   lcOps,
		})
		mappings = append(mappings, [2]string{lc.HandlerEntryID, targetEntryID})
	}
	// Report unchanged when zero missing lifecycle entries were materialized.
	if len(mappings) == 0 {
		return inheritedCompiledHookScript{}, false, nil
	}
	return inheritedCompiledHookScript{bundleJS: hookBundle.Code, mappings: mappings}, true, nil
}

// stripInlineServiceVersion removes an optional trailing "@<version>" constraint from a service reference
// while preserving leading "@scope/" namespace prefixes.
func stripInlineServiceVersion(raw string) string {
	trimmed := strings.TrimSpace(raw)
	// Return empty strings immediately.
	if trimmed == "" {
		return ""
	}
	lastAt := strings.LastIndexByte(trimmed, '@')
	// Preserve bare refs and leading "@scope/name" prefixes when no trailing version suffix is present.
	if lastAt <= 0 {
		return trimmed
	}
	return trimmed[:lastAt]
}

// wrapServiceFilesForHookBundle clones the published service file map and wraps the root service(...) call
// in an app(...) adapter for Pass 3 bundling so lifecycle handlers register into runtimeEntries cleanly.
func wrapServiceFilesForHookBundle(
	files map[string]string,
	entryPath string,
	rootLine, rootCol int,
) (map[string]string, error) {
	cloned := make(map[string]string, len(files))
	for k, v := range files {
		cloned[k] = v
	}
	src, ok := cloned[entryPath]
	// Fail closed if the persisted hook bundle omits its declared entry file.
	if !ok {
		return nil, fmt.Errorf("published service hook bundle is missing entry file %q", entryPath)
	}
	const wrapperExpr = `((__n: string, __o: any, __fn: () => unknown) => __fused_svc_hook_app(__n, __o, () => { __fn(); return {}; }))(`
	const importTrailer = "\nimport { app as __fused_svc_hook_app } from \"@fused/unified-app\";\n"

	offset := lineColumnByteOffset(src, rootLine, rootCol)
	// Prefer exact 1-based AST span replacement when rootLine/rootCol point at the service(...) call.
	if offset >= 0 {
		rem := src[offset:]
		// Bound the opening-paren scan to the root call identifier (including optional alias qualifiers).
		if idx := strings.Index(rem, "("); idx >= 0 && idx <= 64 {
			cloned[entryPath] = src[:offset] + wrapperExpr + rem[idx+1:] + importTrailer
			return cloned, nil
		}
	}
	// Fallback for direct fixtures without recorded span coordinates: replace export default service( once.
	const marker = "export default service("
	if idx := strings.Index(src, marker); idx >= 0 {
		cloned[entryPath] = src[:idx] + "export default " + wrapperExpr + src[idx+len(marker):] + importTrailer
		return cloned, nil
	}
	return nil, fmt.Errorf("unable to locate root service(...) declaration in %q", entryPath)
}

// lineColumnByteOffset converts 1-based UTF-8/UTF-16 line and column coordinates into a byte offset within src.
func lineColumnByteOffset(src string, line, col int) int {
	// Zero or negative coordinates indicate omitted span metadata.
	if line < 1 || col < 1 {
		return -1
	}
	curLine := 1
	lineStart := 0
	for i := 0; i < len(src) && curLine < line; i++ {
		// Advance line tracking at each LF boundary.
		if src[i] == '\n' {
			curLine++
			lineStart = i + 1
		}
	}
	// Reject out-of-range line numbers beyond the end of the source text.
	if curLine != line {
		return -1
	}
	// Advance col-1 runes from lineStart to reach the target token start.
	pos := lineStart
	for c := 1; c < col && pos < len(src); c++ {
		// Abort if the requested column crosses past the end of the target line.
		if src[pos] == '\n' {
			return -1
		}
		_, width := utf8.DecodeRuneInString(src[pos:])
		pos += width
	}
	// Reject column coordinates pointing at or past EOF.
	if pos >= len(src) {
		return -1
	}
	return pos
}

// attachInheritedHooksToBundle appends an isolated IIFE registering inherited lifecycle hook handlers
// onto globalThis.FusedUnifiedApp.entries while preserving the consuming app's manifest and globals,
// then refreshes bundle.BundleDigest.
func attachInheritedHooksToBundle(bundle *compilerBundleResult, scripts []inheritedCompiledHookScript) {
	var b strings.Builder
	b.WriteString(bundle.Code)
	for _, script := range scripts {
		b.WriteString("\n;(() => {\n")
		b.WriteString("  const __mainApp = globalThis.FusedUnifiedApp;\n")
		b.WriteString("  const __mainManifestDesc = Object.getOwnPropertyDescriptor(globalThis, \"FusedExecutionManifest\");\n")
		b.WriteString(script.bundleJS)
		b.WriteString("\n  const __hookApp = globalThis.FusedUnifiedApp;\n")
		b.WriteString("  if (__mainApp && __mainApp.entries && __hookApp && __hookApp.entries) {\n")
		for _, pair := range script.mappings {
			origJSON, _ := json.Marshal(pair[0])
			targetJSON, _ := json.Marshal(pair[1])
			fmt.Fprintf(&b, "    if (__hookApp.entries[%s]) __mainApp.entries[%s] = __hookApp.entries[%s];\n", origJSON, targetJSON, origJSON)
		}
		b.WriteString("  }\n")
		b.WriteString("  globalThis.FusedUnifiedApp = __mainApp;\n")
		b.WriteString("  if (__mainManifestDesc) Object.defineProperty(globalThis, \"FusedExecutionManifest\", __mainManifestDesc);\n")
		b.WriteString("})();\n")
	}
	bundle.Code = b.String()
	bundle.BundleDigest = store.UnifiedAppBundleDigest([]byte(bundle.Code))
}

// hasErrorDiagnostics reports whether any compiler diagnostic carries severity "error".
func hasErrorDiagnostics(diags []compilerDiagnostic) bool {
	for _, d := range diags {
		if d.Severity == "error" {
			return true
		}
	}
	return false
}

// formatCompilerDiagnostics joins error diagnostics with source-span locations for API callers.
func formatCompilerDiagnostics(diags []compilerDiagnostic) string {
	parts := make([]string, 0, len(diags))
	for _, d := range diags {
		if d.Severity != "error" {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s:%d:%d [%s] %s", d.Span.File, d.Span.Line, d.Span.Column, d.Code, d.Message))
	}
	return strings.Join(parts, "; ")
}

// hashJSONContract computes a canonical sha256 digest over a JSON-serializable contract object.
func hashJSONContract(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	canon, err := canonicaljson.Canonicalize(raw)
	if err != nil {
		canon = raw
	}
	sum := sha256.Sum256(canon)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// sameCanonicalJSON reports whether two JSON documents normalize to identical canonical bytes,
// failing closed (false) on empty or invalid inputs so no-op detection never skips real changes.
func sameCanonicalJSON(expected, actual []byte) bool {
	// Treat missing candidate or persisted state as changed to avoid false no-op convergence.
	if len(expected) == 0 || len(actual) == 0 {
		return false
	}
	// Use the 4 MiB schema profile so valid envelopes carrying a 256 KiB project plus 1 MiB manifest canonicalize cleanly.
	canonExpected, err := canonicaljson.CanonicalizeSchema(expected)
	// Fail closed if the candidate desired state cannot be canonicalized.
	if err != nil {
		return false
	}
	canonActual, err := canonicaljson.CanonicalizeSchema(actual)
	// Fail closed if the persisted desired state cannot be canonicalized.
	if err != nil {
		return false
	}
	return bytes.Equal(canonExpected, canonActual)
}

// sanitizeIdentifier replaces non-identifier characters with underscores for generated operation IDs.
func sanitizeIdentifier(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// unionEntryOps merges direct and transitive operation IDs for one entry in sorted order.
func unionEntryOps(e ManifestV2EntryDefinition) []string {
	seen := make(map[string]struct{}, len(e.DirectOperationIds)+len(e.TransitiveOperationIds))
	out := make([]string, 0, len(e.DirectOperationIds)+len(e.TransitiveOperationIds))
	for _, id := range e.DirectOperationIds {
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	for _, id := range e.TransitiveOperationIds {
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// triggerIDSet returns all declared trigger IDs for manifest diff comparison.
func triggerIDSet(triggers []ManifestV2TriggerBinding) []string {
	out := make([]string, 0, len(triggers))
	for _, t := range triggers {
		out = append(out, t.ID)
	}
	return out
}

// computeTriggerIdentityChanges detects added, removed, and remapped trigger IDs across promoted versions.
func computeTriggerIdentityChanges(base, cand []ManifestV2TriggerBinding) []planTriggerIdentityChange {
	baseByID := make(map[string]ManifestV2TriggerBinding, len(base))
	for _, t := range base {
		baseByID[t.ID] = t
	}
	changes := []planTriggerIdentityChange{}
	for _, ct := range cand {
		bt, existed := baseByID[ct.ID]
		// Record newly introduced trigger IDs separately from remapped existing IDs.
		if !existed {
			changes = append(changes, planTriggerIdentityChange{
				ID:                ct.ID,
				Change:            "added",
				NewSourceRef:      ct.SourceRef,
				NewEventName:      ct.EventName,
				NewHandlerEntryID: ct.HandlerEntryID,
			})
			continue
		}
		// Flag any identity remap when kind, scope, sourceRef, eventName, or handlerEntryId diverges on the same trigger ID.
		if bt.Kind != ct.Kind || bt.Scope != ct.Scope || bt.SourceRef != ct.SourceRef || bt.EventName != ct.EventName || bt.HandlerEntryID != ct.HandlerEntryID {
			changes = append(changes, planTriggerIdentityChange{
				ID:                     ct.ID,
				Change:                 "remapped",
				PreviousSourceRef:      bt.SourceRef,
				NewSourceRef:           ct.SourceRef,
				PreviousEventName:      bt.EventName,
				NewEventName:           ct.EventName,
				PreviousHandlerEntryID: bt.HandlerEntryID,
				NewHandlerEntryID:      ct.HandlerEntryID,
			})
		}
		delete(baseByID, ct.ID)
	}
	for _, bt := range baseByID {
		changes = append(changes, planTriggerIdentityChange{
			ID:                     bt.ID,
			Change:                 "removed",
			PreviousSourceRef:      bt.SourceRef,
			PreviousEventName:      bt.EventName,
			PreviousHandlerEntryID: bt.HandlerEntryID,
		})
	}
	sortTriggerIdentityChanges(changes)
	return changes
}

// sortTriggerIdentityChanges keeps trigger identity diff output deterministic across map iterations.
func sortTriggerIdentityChanges(changes []planTriggerIdentityChange) {
	sort.Slice(changes, func(i, j int) bool {
		if changes[i].ID != changes[j].ID {
			return changes[i].ID < changes[j].ID
		}
		return changes[i].Change < changes[j].Change
	})
}

// lifecycleSet returns canonical phase:service keys for manifest diff comparison.
func lifecycleSet(hooks []ManifestV2LifecycleBinding) []string {
	out := make([]string, 0, len(hooks))
	for _, h := range hooks {
		out = append(out, h.Phase+":"+h.ServiceLocalID)
	}
	return out
}
