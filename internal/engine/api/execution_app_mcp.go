package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/strictjson"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

// UnifiedAppInputSchema exposes the Manifest v2 public export input schemas for an exact hosted MCP Unified App.
func (s *EngineGRPCServer) UnifiedAppInputSchema(ctx context.Context, identity auth.RuntimeIdentity) (json.RawMessage, bool, error) {
	// Direct adapter calls cannot widen the modern route's immutable SDK authority.
	if !admittedUnifiedAppMCPIdentity(s, identity) {
		return nil, false, sandbox.ErrMCPCapabilityUnavailable
	}
	// An old pinned MCP version cannot advertise authored execution after promotion.
	if s.admitUnifiedAppTraffic(ctx, identity.AppID) != nil {
		return nil, false, sandbox.ErrMCPCapabilityUnavailable
	}
	_, manifest, found, requestErr := s.findUnifiedAppBundle(ctx, identity.AppID)
	if requestErr != nil {
		return nil, false, errors.New("unified app bundle is unavailable")
	}
	// A version without attached authored code retains selected raw MCP tools.
	if !found {
		return nil, false, nil
	}
	exportNames := sortedMapKeys(manifest.Exports)
	// Apps with zero public exports expose no authored MCP input contract.
	if len(exportNames) == 0 {
		return nil, false, nil
	}
	// Single-export apps advertise that export's input schema directly for concise MCP ergonomics.
	if len(exportNames) == 1 {
		entry := findManifestV2Entry(manifest, manifest.Exports[exportNames[0]])
		if entry == nil {
			return nil, false, sandbox.ErrMCPCapabilityUnavailable
		}
		raw, err := json.Marshal(entry.InputSchema)
		return raw, err == nil, err
	}
	// Multi-export apps advertise a closed oneOf union keyed strictly by public export path.
	branches := make([]map[string]any, 0, len(exportNames))
	for _, exportPath := range exportNames {
		entry := findManifestV2Entry(manifest, manifest.Exports[exportPath])
		if entry == nil {
			continue
		}
		branches = append(branches, map[string]any{
			"type": "object",
			"properties": map[string]any{
				"operation": map[string]any{"type": "string", "const": exportPath},
				"input":     entry.InputSchema,
			},
			"required":             []string{"operation", "input"},
			"additionalProperties": false,
		})
	}
	raw, err := json.Marshal(map[string]any{"type": "object", "oneOf": branches})
	return raw, err == nil, err
}

// ExecuteUnifiedApp resolves the target Manifest v2 public export and invokes the shared durable executor.
func (s *EngineGRPCServer) ExecuteUnifiedApp(ctx context.Context, identity auth.RuntimeIdentity, input json.RawMessage) (json.RawMessage, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.unified_app.execute")
	defer span.End()
	span.SetAttributes(attribute.String("execution.trigger", "mcp"), attribute.String("execution.mode", "live"), attribute.String("app.id", identity.AppID.String()))
	// Only an exact runnable Unified App opted into hosted MCP may enter the shared command.
	if !admittedUnifiedAppMCPIdentity(s, identity) {
		span.SetStatus(codes.Error, "mcp_unified_app_denied")
		return nil, sandbox.ErrMCPCapabilityUnavailable
	}
	// A session pinned before promotion must recheck the family target at each invocation.
	if s.admitUnifiedAppTraffic(ctx, identity.AppID) != nil {
		span.SetStatus(codes.Error, "mcp_unified_app_not_current")
		return nil, sandbox.ErrMCPCapabilityUnavailable
	}
	bundle, manifest, found, requestErr := s.findUnifiedAppBundle(ctx, identity.AppID)
	// Missing or invalid authored code cannot fall through to the raw MCP child runtime.
	if requestErr != nil || !found {
		span.SetStatus(codes.Error, "mcp_unified_app_unavailable")
		return nil, sandbox.ErrMCPCapabilityUnavailable
	}
	publicPath, callInput, err := selectMCPPublicExport(manifest, input)
	if err != nil {
		span.SetStatus(codes.Error, "mcp_unified_app_invalid_export")
		return nil, sandbox.ErrMCPCapabilityUnavailable
	}
	resolvedEntry, err := resolveUnifiedAppEntry(bundle.Manifest, publicPath)
	if err != nil {
		span.SetStatus(codes.Error, "mcp_unified_app_invalid_export")
		return nil, sandbox.ErrMCPCapabilityUnavailable
	}
	result, requestErr := s.executeCapabilityRun(ctx, capabilityRunSpec{
		transport: "mcp",
		identity:  identity, version: identity.AppVersion, bundle: bundle,
		manifest: synthesizeV2RunManifest(resolvedEntry), resolvedEntry: resolvedEntry,
		EntryID: resolvedEntry.EntryID, PublicOperation: resolvedEntry.PublicPath,
		input: callInput, mode: "live",
	})
	// A preflight or storage failure has no public execution envelope to return.
	if requestErr != nil {
		span.SetStatus(codes.Error, "mcp_unified_app_runtime_unavailable")
		return nil, errors.New("unified app runtime is unavailable")
	}
	span.SetAttributes(attribute.String("execution.id", result.ExecutionID.String()), attribute.String("execution.status", result.Status))
	// The same typed output and metadata projection is used by the REST response.
	return json.Marshal(result)
}

// selectMCPPublicExport picks the requested public export path from a multi-export MCP envelope
// or passes raw input straight through when the app exposes exactly one public export (matching UnifiedAppInputSchema).
func selectMCPPublicExport(manifest *UnifiedAppManifestV2, raw json.RawMessage) (string, json.RawMessage, error) {
	// Single-export MCP apps advertise entry.InputSchema directly without an {operation, input}
	// wrapper, so checking sole export first prevents misclassifying inputs that legitimately have those keys.
	if solePath, ok := soleManifestV2Export(manifest); ok {
		return solePath, raw, nil
	}
	var envelope struct {
		Operation string          `json:"operation"`
		Input     json.RawMessage `json:"input"`
	}
	// Multi-export apps must send the strict closed {operation, input} envelope targeting a declared export.
	if err := strictjson.Decode(raw, &envelope, "mcp unified app invocation"); err != nil {
		return "", nil, ErrUnifiedAppExportNotFound
	}
	// Reject unknown export names, missing input, and explicit JSON null input before invoking the executor.
	trimmedInput := bytes.TrimSpace(envelope.Input)
	if _, known := manifest.Exports[envelope.Operation]; !known || len(trimmedInput) == 0 || bytes.Equal(trimmedInput, []byte("null")) {
		return "", nil, ErrUnifiedAppExportNotFound
	}
	return envelope.Operation, envelope.Input, nil
}

// admittedUnifiedAppMCPIdentity checks the exact Unified App token scope before reading authored code.
func admittedUnifiedAppMCPIdentity(s *EngineGRPCServer, identity auth.RuntimeIdentity) bool {
	return s != nil && s.store != nil && identity.Kind == store.AppKindUnifiedApp && identity.HostedMCP && identity.Status.Runnable()
}
