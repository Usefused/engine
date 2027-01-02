package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine/executionappvm"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

const maxUnifiedAppSourceBytes = 256 << 10

// executionPlanArtifact carries the compiled v1 Capability App bundle, its SHA-256 digest,
// and its QuickJS WASM-inspected canonical manifest pinned inside a reviewed ConfigPlan.
type executionPlanArtifact struct {
	Digest         string                               `json:"digest"`
	BundleJS       string                               `json:"bundle_js"`
	Manifest       json.RawMessage                      `json:"manifest"`
	ParsedManifest executionappvm.CapabilityAppManifest `json:"-"`
}

// validateCapabilityAppSourceMode requires non-empty inline TypeScript source within Engine's size ceiling.
func validateCapabilityAppSourceMode(doc capabilityAppConfigDoc) error {
	// Engine is the sole authoritative Capability App compiler, so inline TypeScript source is mandatory and bounded.
	if strings.TrimSpace(doc.Source) == "" || len(doc.Source) > maxUnifiedAppSourceBytes {
		return errors.New("capability app config requires non-empty TypeScript source (at most 256 KiB)")
	}
	return nil
}

// compileCapabilityAppSource compiles inline TypeScript source through Fused's v1 compiler
// and validates its QuickJS WASM-inspected manifest against the declared app name, version, and optional ownerTeam.
func compileCapabilityAppSource(ctx context.Context, source, canonicalName, version, ownerTeam string) (*executionPlanArtifact, error) {
	// Engine compiles every Capability App from inline TypeScript source; empty source must never bypass compilation.
	if strings.TrimSpace(source) == "" {
		return nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: "capability app config requires non-empty TypeScript source"}
	}
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.capability_app.compile")
	defer span.End()

	artifact, err := runExecutionCompiler(ctx, source)
	// Keep authored source and raw compiler output out of OTEL spans.
	if err != nil {
		span.SetStatus(codes.Error, "compile_failed")
		return nil, err
	}
	// Compiled app identity must match the planned config name, version, and optional ownerTeam.
	if err := validateCompiledCapabilityIdentity(artifact.ParsedManifest, canonicalName, version, ownerTeam); err != nil {
		span.SetStatus(codes.Error, "compile_identity_mismatch")
		return nil, err
	}
	span.SetAttributes(
		attribute.String("outcome", "compiled"),
		attribute.Int("execution.bundle_bytes", len(artifact.BundleJS)),
		attribute.Int("execution.entry_count", len(artifact.ParsedManifest.Entries)),
	)
	return artifact, nil
}

// validateCompiledCapabilityIdentity verifies the inspected manifest's app name, version, and optional ownerTeam match the config document.
func validateCompiledCapabilityIdentity(manifest executionappvm.CapabilityAppManifest, canonicalName, version, ownerTeam string) error {
	// Require exact app name match so a compiled bundle cannot impersonate another app family.
	if strings.TrimSpace(manifest.App.Name) != canonicalName {
		return workspaceConfigHTTPError{
			status:  400,
			code:    "capability_app_name_mismatch",
			message: "compiled capability app name does not match config name",
		}
	}
	// Require exact version match so immutable version rows match the compiled metadata.
	if strings.TrimSpace(manifest.App.Version) != strings.TrimSpace(version) {
		return workspaceConfigHTTPError{
			status:  400,
			code:    "capability_app_version_mismatch",
			message: "compiled capability app version does not match config version",
		}
	}
	manifestOwnerTeam := strings.TrimSpace(manifest.App.OwnerTeam)
	configOwnerTeam := strings.TrimSpace(ownerTeam)
	// When both compiled manifest and config declare ownerTeam, fail closed if they disagree.
	if manifestOwnerTeam != "" && configOwnerTeam != "" && !strings.EqualFold(manifestOwnerTeam, configOwnerTeam) {
		return workspaceConfigHTTPError{
			status:  400,
			code:    "capability_app_owner_team_mismatch",
			message: "compiled capability app ownerTeam does not match config owner_team",
		}
	}
	return nil
}

// executionPlanBundleForApply extracts the immutable bundle pinned inside a reviewed plan
// and verifies its digest before committing it alongside the Capability App version.
func executionPlanBundleForApply(expectedDigest string, artifact *executionPlanArtifact, sourceHash string, appID uuid.UUID) (*store.UnifiedAppBundle, error) {
	// Refuse apply if the reviewed compiled bundle is missing, unpinned, or fails SHA-256 verification.
	if artifact == nil || !store.IsCanonicalUnifiedAppBundleDigest(expectedDigest) || artifact.Digest != expectedDigest || store.UnifiedAppBundleDigest([]byte(artifact.BundleJS)) != expectedDigest {
		return nil, workspaceConfigHTTPError{status: http.StatusConflict, message: "capability app compiled plan artifact is missing or changed"}
	}
	// Re-verify parsed manifest structure without re-executing user code during apply.
	if _, err := executionappvm.ParseCapabilityAppManifest(artifact.Manifest); err != nil {
		return nil, workspaceConfigHTTPError{status: http.StatusConflict, message: "capability app compiled plan manifest is invalid"}
	}
	return &store.UnifiedAppBundle{
		AppID:      appID,
		SourceHash: sourceHash,
		BundleJS:   artifact.BundleJS,
		Manifest:   artifact.Manifest,
	}, nil
}

// runExecutionCompiler invokes Fused's v1 capability compiler CLI in bundle-only mode
// and inspects the emitted bundle strictly inside the QuickJS WASM sandbox.
func runExecutionCompiler(ctx context.Context, source string) (*executionPlanArtifact, error) {
	release, err := admitExecutionCompile(ctx)
	// Bound aggregate compile concurrency before allocating temp directories or child processes.
	if err != nil {
		return nil, err
	}
	defer release()

	compiler := resolveExecutionCompilerPath()
	dir, err := os.MkdirTemp("", "fused-capability-compile-")
	// Fail cleanly when temporary workspace storage cannot be created.
	if err != nil {
		return nil, workspaceConfigHTTPError{status: 503, message: "capability app compiler storage is unavailable"}
	}
	defer os.RemoveAll(dir)

	entryPath := filepath.Join(dir, "app.ts")
	bundlePath := filepath.Join(dir, "bundle.js")
	digestPath := filepath.Join(dir, "digest.json")

	// Keep authored source private to this single bounded compiler invocation.
	if err := os.WriteFile(entryPath, []byte(source), 0600); err != nil {
		return nil, workspaceConfigHTTPError{status: 503, message: "capability app compiler storage is unavailable"}
	}

	// One bounded deadline covers esbuild compilation and QuickJS WASM declaration inspection.
	compileCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	command := exec.CommandContext(
		compileCtx,
		"node",
		"--max-old-space-size=256",
		compiler,
		"--entry", entryPath,
		"--out", bundlePath,
		"--bundle-only", "true",
		"--digest", digestPath,
	)
	// Pass only PATH so ambient secrets and host environment variables never reach compiler plugins.
	command.Env = []string{"PATH=" + os.Getenv("PATH")}
	output := &executionCompilerOutput{}
	command.Stdout, command.Stderr = output, output
	err = command.Run()
	// Return bounded compiler diagnostics without recording source in OTEL.
	if err != nil {
		return nil, executionCompilerFailure(compileCtx, err, output.bytes)
	}
	return readExecutionCompilerArtifacts(compileCtx, bundlePath, digestPath)
}

// resolveExecutionCompilerPath locates the compiled v1 runtime/execution CLI script.
func resolveExecutionCompilerPath() string {
	// Honor an explicit override first so tests and custom packages can pin the compiler path.
	if configured := strings.TrimSpace(os.Getenv("FUSED_EXECUTION_COMPILER")); configured != "" {
		return configured
	}
	// Prefer the packaged container image location before falling back to repository-relative paths.
	const containerCompiler = "/app/runtime/execution/dist/src/cli.js"
	if _, err := os.Stat(containerCompiler); err == nil {
		return containerCompiler
	}
	// Check repo-root and package-relative paths for local development and go test invocations.
	for _, candidate := range []string{
		"runtime/execution/dist/src/cli.js",
		filepath.Join("..", "..", "..", "runtime", "execution", "dist", "src", "cli.js"),
	} {
		// Return the first existing local build output without traversing arbitrary directories.
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return "runtime/execution/dist/src/cli.js"
}

// executionCompilerFailure maps Node/esbuild failures into bounded HTTP errors without leaking host internals.
func executionCompilerFailure(ctx context.Context, err error, output []byte) error {
	// Distinguish build timeout from authoring syntax errors.
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || strings.Contains(string(output), "ETIMEDOUT") {
		return workspaceConfigHTTPError{status: 504, message: "capability app compiler timed out"}
	}
	var executableError *exec.Error
	// Missing Node binary is an Engine deployment error, not invalid TypeScript.
	if errors.As(err, &executableError) {
		return workspaceConfigHTTPError{status: 503, message: "capability app compiler is unavailable"}
	}
	// Truncate compiler output so malformed source cannot return unbounded error bodies.
	return workspaceConfigHTTPError{status: 400, message: fmt.Sprintf("capability app compile failed: %.1024s", strings.TrimSpace(string(output)))}
}

// readExecutionCompilerArtifacts verifies bundle size, SHA-256 digest, and QuickJS WASM v1 manifest inspection.
func readExecutionCompilerArtifacts(ctx context.Context, bundlePath, digestPath string) (*executionPlanArtifact, error) {
	bundle, digest, err := readBoundedCompilerOutputs(bundlePath, digestPath)
	// Stop immediately if either emitted file is missing or exceeds size bounds.
	if err != nil {
		return nil, err
	}
	var identity struct {
		BundleDigest string `json:"bundle_digest"`
	}
	// Digest sidecar must match the exact SHA-256 of the emitted bundle bytes.
	if json.Unmarshal(digest, &identity) != nil || identity.BundleDigest != store.UnifiedAppBundleDigest(bundle) {
		return nil, workspaceConfigHTTPError{status: 503, message: "capability app compiler artifact digest mismatch"}
	}
	// Evaluate top-level declarations strictly inside QuickJS WASM (never Node) to enforce v1 capability_app invariants.
	parsedManifest, err := sandbox.InspectCapabilityApp(ctx, bundle)
	// Map QuickJS WASM manifest rejections onto bounded client-facing HTTP errors.
	if err != nil {
		return nil, unifiedAppBundleInspectionError(err)
	}
	encodedManifest, err := json.Marshal(parsedManifest)
	// Marshal the strictly validated v1 manifest so stored JSON matches parsed fields exactly.
	if err != nil {
		return nil, workspaceConfigHTTPError{status: 503, message: "capability app manifest encoding failed"}
	}
	// Re-parse encoded bytes defensively to guarantee canonical round-trip validity.
	if _, err := executionappvm.ParseCapabilityAppManifest(encodedManifest); err != nil {
		return nil, workspaceConfigHTTPError{status: 400, message: "capability app manifest is invalid"}
	}
	return &executionPlanArtifact{
		Digest:         identity.BundleDigest,
		BundleJS:       string(bundle),
		Manifest:       encodedManifest,
		ParsedManifest: parsedManifest,
	}, nil
}

// readBoundedCompilerOutputs enforces strict size caps on emitted bundle.js and digest.json artifacts.
func readBoundedCompilerOutputs(bundlePath, digestPath string) ([]byte, []byte, error) {
	bundle, bundleErr := readBoundedCompilerFile(bundlePath, 2<<20)
	digest, digestErr := readBoundedCompilerFile(digestPath, 1<<10)
	// Missing or oversized outputs indicate a compiler fault rather than an authoring error.
	if bundleErr != nil || digestErr != nil || len(bundle) == 0 {
		return nil, nil, workspaceConfigHTTPError{status: 503, message: "capability app compiler produced invalid artifacts"}
	}
	return bundle, digest, nil
}

// unifiedAppBundleInspectionError distinguishes QuickJS WASM unavailability from invalid user declarations.
func unifiedAppBundleInspectionError(err error) error {
	// Overload is retryable infrastructure backpressure.
	if errors.Is(err, sandbox.ErrCapabilityWorkerOverloaded) {
		return workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: "capability app worker is busy; retry later"}
	}
	// Missing WASM sandbox initialization is a deployment fault.
	if errors.Is(err, sandbox.ErrCapabilityWorkerUnavailable) {
		return workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: "capability app worker is unavailable"}
	}
	return workspaceConfigHTTPError{status: http.StatusBadRequest, message: "bundle declaration is invalid"}
}
