package api

import (
	"context"
	"encoding/json"
	"sort"
	"strings"

	"github.com/google/uuid"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/models"
)

type capabilityManifestEntryOperations struct {
	Operations []string `json:"operations"`
}

// parseManifestOperations extracts all compiled flat-catalog "<service>:<operation>" references
// from a Fused Capability App manifest's entries (supporting both map and array layouts).
func parseManifestOperations(raw json.RawMessage) ([]string, error) {
	trimmed := strings.TrimSpace(string(raw))
	// Empty manifests declare no downstream operations.
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	var doc struct {
		Entries json.RawMessage `json:"entries"`
	}
	// Fail cleanly if the stored manifest is not a valid JSON object.
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	entriesTrimmed := strings.TrimSpace(string(doc.Entries))
	// Manifests without an entries section have no downstream operations.
	if entriesTrimmed == "" || entriesTrimmed == "null" {
		return nil, nil
	}

	var ops []string
	// Support array-shaped entries alongside the standard name-keyed object map.
	if strings.HasPrefix(entriesTrimmed, "[") {
		var list []capabilityManifestEntryOperations
		// Reject malformed array entries rather than returning partial operation sets.
		if err := json.Unmarshal(doc.Entries, &list); err != nil {
			return nil, err
		}
		for _, entry := range list {
			ops = append(ops, entry.Operations...)
		}
		return ops, nil
	}

	var byName map[string]capabilityManifestEntryOperations
	// Reject malformed object entries rather than returning partial operation sets.
	if err := json.Unmarshal(doc.Entries, &byName); err != nil {
		return nil, err
	}
	for _, entry := range byName {
		ops = append(ops, entry.Operations...)
	}
	return ops, nil
}

// bareCapabilityServiceSlug extracts the unscoped "<slug>" suffix from a provider-qualified
// "@provider/<slug>" service slug, or returns the trimmed lowercase slug as-is.
func bareCapabilityServiceSlug(slug string) string {
	normalized := strings.ToLower(strings.TrimSpace(slug))
	// Only strip the namespace prefix when the slug uses the "@provider/slug" format.
	if strings.HasPrefix(normalized, "@") {
		if _, bare, ok := strings.Cut(normalized, "/"); ok && bare != "" {
			return bare
		}
	}
	return normalized
}

// deriveCapabilityAppSelectionsFromManifest resolves a compiled Capability App manifest's
// `entries[].operations` against active workspace services into V3 SDKSelections and
// matching AppServiceSummaries for persistence and UI/GraphQL display.
func deriveCapabilityAppSelectionsFromManifest(
	ctx context.Context,
	s store.Store,
	manifest json.RawMessage,
) ([]models.SDKSelection, []store.AppServiceSummary, error) {
	emptySelections := []models.SDKSelection{}
	emptySummaries := []store.AppServiceSummary{}
	// Guard against nil store handles in lightweight unit tests.
	if s == nil {
		return emptySelections, emptySummaries, nil
	}
	ops, err := parseManifestOperations(manifest)
	// Return empty slices when the manifest cannot be parsed or declares zero operations.
	if err != nil || len(ops) == 0 {
		return emptySelections, emptySummaries, err
	}

	workspaceServices, err := s.ListWorkspaceServices(ctx, nil)
	// Propagate workspace service listing errors so callers can decide whether to fail or fall back.
	if err != nil {
		return emptySelections, emptySummaries, err
	}
	// Without active workspace services there are no service identities to bind against.
	if len(workspaceServices) == 0 {
		return emptySelections, emptySummaries, nil
	}

	byExactSlug := make(map[string]store.WorkspaceService, len(workspaceServices))
	byServiceID := make(map[string]store.WorkspaceService, len(workspaceServices))
	byBareSlug := make(map[string]store.WorkspaceService, len(workspaceServices))
	ambiguousBareSlug := make(map[string]bool)

	for _, ws := range workspaceServices {
		// V3 app selections require both a service ID and a pinned service version ID.
		if ws.ServiceID == uuid.Nil || ws.ServiceVersionID == uuid.Nil {
			continue
		}
		exactSlug := strings.ToLower(strings.TrimSpace(ws.ServiceSlug))
		// Index canonical slug (e.g. "@local/stripe" or "stripe") for exact matching first.
		if exactSlug != "" {
			byExactSlug[exactSlug] = ws
		}
		byServiceID[strings.ToLower(ws.ServiceID.String())] = ws

		bare := bareCapabilityServiceSlug(ws.ServiceSlug)
		// Track bare slug collisions so an unscoped reference never binds to the wrong provider.
		if bare != "" && bare != exactSlug {
			if existing, exists := byBareSlug[bare]; exists && existing.ServiceID != ws.ServiceID {
				ambiguousBareSlug[bare] = true
			} else {
				byBareSlug[bare] = ws
			}
		}
	}

	matchedServices := make(map[uuid.UUID]store.WorkspaceService)
	opsByService := make(map[uuid.UUID]map[string]struct{})

	for _, rawOp := range ops {
		_, opName, hasColon := strings.Cut(strings.TrimSpace(rawOp), ":")
		opName = strings.TrimSpace(opName)
		refKey, validTarget := auth.BaseTargetFromOperation(rawOp)
		// Skip malformed references that do not carry a valid base target and non-empty operation name.
		if !hasColon || !validTarget || opName == "" {
			continue
		}
		ws, found := byExactSlug[refKey]
		// Fall back to UUID matching if a caller referenced a service by its ID.
		if !found {
			ws, found = byServiceID[refKey]
		}
		// Fall back to an unambiguous bare slug (e.g. "stripe" -> "@local/stripe").
		if !found && !ambiguousBareSlug[refKey] {
			ws, found = byBareSlug[refKey]
		}
		// Ignore targets that do not correspond to an enabled workspace service (e.g. nested app calls).
		if !found {
			continue
		}
		matchedServices[ws.ServiceID] = ws
		// Initialize the per-service deduplication set lazily.
		if opsByService[ws.ServiceID] == nil {
			opsByService[ws.ServiceID] = make(map[string]struct{})
		}
		opsByService[ws.ServiceID][opName] = struct{}{}
	}

	// Return empty slices cleanly when no manifest operations matched enabled workspace services.
	if len(matchedServices) == 0 {
		return emptySelections, emptySummaries, nil
	}

	ordered := make([]store.WorkspaceService, 0, len(matchedServices))
	for _, ws := range matchedServices {
		ordered = append(ordered, ws)
	}
	sort.Slice(ordered, func(i, j int) bool {
		leftSlug := strings.ToLower(strings.TrimSpace(ordered[i].ServiceSlug))
		rightSlug := strings.ToLower(strings.TrimSpace(ordered[j].ServiceSlug))
		// Order primarily by service slug for stable UI and plan diff presentation.
		if leftSlug != rightSlug {
			return leftSlug < rightSlug
		}
		return ordered[i].ServiceID.String() < ordered[j].ServiceID.String()
	})

	selections := make([]models.SDKSelection, 0, len(ordered))
	summaries := make([]store.AppServiceSummary, 0, len(ordered))
	for _, ws := range ordered {
		opSet := opsByService[ws.ServiceID]
		opNames := make([]string, 0, len(opSet))
		for opName := range opSet {
			opNames = append(opNames, opName)
		}
		sort.Strings(opNames)

		selections = append(selections, models.SDKSelection{
			ServiceID:        ws.ServiceID,
			ServiceVersionID: ws.ServiceVersionID,
			SchemaVersion:    models.AppScopeSchemaVersion,
			EndpointIDs:      []uuid.UUID{},
			OperationNames:   opNames,
		})

		serviceName := strings.TrimSpace(ws.ServiceName)
		// Fall back to the service slug when no display name is populated.
		if serviceName == "" {
			serviceName = ws.ServiceSlug
		}
		summaries = append(summaries, store.AppServiceSummary{
			ServiceID:     ws.ServiceID,
			ServiceSlug:   ws.ServiceSlug,
			ServiceName:   serviceName,
			Version:       ws.Version,
			SelectAll:     false,
			EndpointCount: len(opNames),
			WebhookCount:  0,
		})
	}

	return selections, summaries, nil
}
