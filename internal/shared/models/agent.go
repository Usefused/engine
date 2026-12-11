package models

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// AgentReference selects a registered deployment without implying a caller grant.
type AgentReference struct {
	Agent       string `json:"agent" yaml:"agent"`
	Environment string `json:"environment" yaml:"environment"`
}

// AgentBinding pins an app alias to the reviewed deployment revision.
type AgentBinding struct {
	Alias       string    `json:"alias"`
	AgentID     uuid.UUID `json:"agent_id"`
	Name        string    `json:"name"`
	Environment string    `json:"environment"`
	Revision    int64     `json:"revision"`
	BindingHash string    `json:"binding_hash"`
	Description string    `json:"description"`
}

// AgentRegistration keeps the publisher card separate from Fused identity and authorization.
type AgentRegistration struct {
	ID             uuid.UUID        `json:"id"`
	AccountID      uuid.UUID        `json:"-"`
	Name           string           `json:"name"`
	Environment    string           `json:"environment"`
	Owner          string           `json:"owner"`
	Status         string           `json:"status"`
	Revision       int64            `json:"revision"`
	Card           json.RawMessage  `json:"card"`
	SourceURL      string           `json:"source_url,omitempty"`
	SourceHash     string           `json:"source_hash"`
	BindingHash    string           `json:"binding_hash"`
	Upstream       AgentUpstream    `json:"upstream"`
	RequiresAgents []AgentReference `json:"requires_agents"`
	CreatedAt      time.Time        `json:"created_at"`
	UpdatedAt      time.Time        `json:"updated_at"`
}

// AgentUpstream contains only approved routing and secret references, never secret values.
type AgentUpstream struct {
	URL       string    `json:"url" yaml:"url"`
	BucketID  uuid.UUID `json:"bucket_id,omitempty" yaml:"bucket_id,omitempty"`
	SecretRef string    `json:"secret_ref,omitempty" yaml:"secret_ref,omitempty"`
}

// AgentCaller represents a direct agent deployment or an independently authenticated app family.
type AgentCaller struct {
	Kind      string    `json:"kind"`
	ID        uuid.UUID `json:"id"`
	AccountID uuid.UUID `json:"-"`
	AppID     uuid.UUID `json:"app_id,omitempty"`
}

// AgentGrant is the single directed relationship used by incoming and outgoing views.
type AgentGrant struct {
	Caller   AgentCaller `json:"caller"`
	TargetID uuid.UUID   `json:"target_id"`
	Active   bool        `json:"active"`
	Revision int64       `json:"revision"`
}

// AgentTokenMetadata exposes revocation state without returning persisted token material.
type AgentTokenMetadata struct {
	ID        uuid.UUID  `json:"id"`
	AgentID   uuid.UUID  `json:"agent_id"`
	Name      string     `json:"name"`
	ExpiresAt time.Time  `json:"expires_at"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
}
