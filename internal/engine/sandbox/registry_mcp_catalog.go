package sandbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/Usefused/engine/internal/engine/mcpcatalog"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
)

// registryMCPCatalogPayload matches the canonical MCPCatalogDocument persisted by Registry on service_versions.
type registryMCPCatalogPayload struct {
	URL               string                 `json:"url"`
	ProtocolVersion   string                 `json:"protocol_version"`
	Server            mcpcatalog.ServerInfo  `json:"server"`
	Supported         map[string]bool        `json:"supported"`
	Tools             []json.RawMessage      `json:"tools"`
	Prompts           []json.RawMessage      `json:"prompts"`
	Resources         []json.RawMessage      `json:"resources"`
	ResourceTemplates []json.RawMessage      `json:"resource_templates"`
}

// FetchServiceMCPCatalog loads the Registry-persisted MCP catalog snapshot for one exact service version.
// It returns nil when the version has no attached MCP catalog so callers can fall back cleanly.
func (c *HTTPRegistryClient) FetchServiceMCPCatalog(ctx context.Context, serviceID, versionID uuid.UUID, apiKey string) (*store.MCPCatalogSnapshot, error) {
	// Skip network calls when no Registry endpoint or valid identity is supplied.
	if c == nil || c.endpoint == "" || serviceID == uuid.Nil || versionID == uuid.Nil {
		return nil, nil
	}
	query := `query ServiceMCPCatalog($id: String!) {
		service(id: $id) {
			service_versions {
				id
				mcp_catalog
			}
		}
	}`
	body, err := json.Marshal(graphqlQuery{Query: query, Variables: map[string]any{"id": serviceID.String()}})
	// Fail closed if the GraphQL lookup payload cannot be serialized.
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	// Reject malformed Registry URLs or cancelled contexts before issuing a network call.
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	// Forward the caller API key when available so private services remain visible to their owner.
	if apiKey != "" {
		req.Header.Set("X-API-Key", apiKey)
	}
	resp, err := c.doWithCallerDeadline(req)
	// Propagate transport and deadline failures so callers can decide whether to fall back.
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	// Treat non-2xx responses as unavailable rather than returning a partial snapshot.
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, errors.New("Registry MCP catalog lookup failed")
	}
	var envelope struct {
		Data struct {
			Service *struct {
				ServiceVersions []struct {
					ID         string          `json:"id"`
					MCPCatalog json.RawMessage `json:"mcp_catalog"`
				} `json:"service_versions"`
			} `json:"service"`
		} `json:"data"`
	}
	// Reject malformed GraphQL JSON so corrupt Registry responses cannot masquerade as an empty catalog.
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		return nil, err
	}
	// Missing services or versions simply have no Registry-persisted MCP catalog.
	if envelope.Data.Service == nil {
		return nil, nil
	}
	target := versionID.String()
	for _, version := range envelope.Data.Service.ServiceVersions {
		// Match the exact immutable version UUID rather than falling back to another version.
		if version.ID != target || len(version.MCPCatalog) == 0 || string(version.MCPCatalog) == "null" {
			continue
		}
		var doc registryMCPCatalogPayload
		// Require a valid persisted catalog payload with a non-empty MCP server URL.
		if err := json.Unmarshal(version.MCPCatalog, &doc); err != nil || doc.URL == "" {
			return nil, mcpcatalog.ErrInvalidCatalog
		}
		catalog := mcpcatalog.Catalog{
			ProtocolVersion:   doc.ProtocolVersion,
			Server:            doc.Server,
			Supported:         doc.Supported,
			Tools:             doc.Tools,
			Prompts:           doc.Prompts,
			Resources:         doc.Resources,
			ResourceTemplates: doc.ResourceTemplates,
		}
		// Normalize so revision hashes and item sorting match Engine-local snapshots identically.
		if err := catalog.Normalize(); err != nil {
			return nil, err
		}
		sum := sha256.Sum256(version.MCPCatalog)
		revisionID := uuid.NewSHA1(uuid.NameSpaceOID, []byte("fused:registry-mcp:"+serviceID.String()+":"+versionID.String()+":"+hex.EncodeToString(sum[:])))
		return &store.MCPCatalogSnapshot{
			ID:      revisionID,
			URL:     doc.URL,
			Catalog: catalog,
		}, nil
	}
	return nil, nil
}
