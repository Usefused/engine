// Package agentcard validates the finite A2A contract supported by Fused's gateway.
package agentcard

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"strings"

	"github.com/Usefused/engine/internal/shared/canonicaljson"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/Usefused/engine/internal/shared/secretref"
	"github.com/google/uuid"
)

const MaxCardBytes = 1 << 20

var NamePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)
var AliasPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// Card retains the fields needed for routing while the original document remains stored verbatim.
type Card struct {
	Name                 string                                `json:"name"`
	Description          string                                `json:"description"`
	Version              string                                `json:"version"`
	SupportedInterfaces  []Interface                           `json:"supportedInterfaces"`
	DefaultInputModes    []string                              `json:"defaultInputModes"`
	DefaultOutputModes   []string                              `json:"defaultOutputModes"`
	Skills               []Skill                               `json:"skills"`
	SecurityRequirements []json.RawMessage                     `json:"securityRequirements"`
	SecuritySchemes      map[string]map[string]json.RawMessage `json:"securitySchemes"`
}
type Interface struct {
	URL             string `json:"url"`
	ProtocolBinding string `json:"protocolBinding"`
	ProtocolVersion string `json:"protocolVersion"`
	Tenant          string `json:"tenant,omitempty"`
}
type Skill struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Tags        []string `json:"tags"`
}

// Decode rejects incomplete cards before their descriptive metadata enters discovery.
func Decode(raw json.RawMessage) (Card, error) {
	var card Card
	// Duplicate keys and excessive nesting must not change meaning between storage and protocol clients.
	if _, err := canonicaljson.Canonicalize(raw); err != nil {
		return Card{}, errors.New("Agent Card must be bounded JSON with unique object keys")
	}
	// Bounded object input prevents large or null documents becoming valid registrations.
	if len(raw) == 0 || len(raw) > MaxCardBytes || json.Unmarshal(raw, &card) != nil || strings.TrimSpace(card.Name) == "" || strings.TrimSpace(card.Description) == "" || card.Version == "" || len(card.SupportedInterfaces) == 0 || len(card.DefaultInputModes) == 0 || len(card.DefaultOutputModes) == 0 || len(card.Skills) == 0 {
		return Card{}, errors.New("Agent Card requires name, description, version, interfaces, input/output modes, and skills")
	}
	seen := map[string]bool{}
	for _, skill := range card.Skills {
		// Duplicate skill identifiers would make card descriptions ambiguous across revisions.
		if skill.ID == "" || skill.Name == "" || skill.Description == "" || len(skill.Tags) == 0 || seen[skill.ID] {
			return Card{}, errors.New("Agent Card skills require unique IDs, names, descriptions, and tags")
		}
		seen[skill.ID] = true
	}
	return card, nil
}

// ValidateRegistration fixes one supported interface and hashes authorization-relevant routing separately.
func ValidateRegistration(value *models.AgentRegistration) error {
	card, err := Decode(value.Card)
	// Card failures cannot fall back to accepting unvalidated endpoint metadata.
	if err != nil {
		return err
	}
	// Stable deployment names and environments are distinct from publisher display names.
	if !NamePattern.MatchString(value.Name) || !NamePattern.MatchString(value.Environment) || strings.TrimSpace(value.Owner) == "" {
		return errors.New("name, environment, and owner are required; names use lowercase letters, digits, underscores, or hyphens")
	}
	// Only explicitly supported A2A interfaces may become the forwarding destination.
	selected := ""
	for _, candidate := range card.SupportedInterfaces {
		// The first usable interface is the default only when no reviewed override was supplied.
		if candidate.ProtocolBinding == "HTTP+JSON" && candidate.ProtocolVersion == "1.0" && candidate.Tenant == "" && (value.Upstream.URL == "" || strings.TrimRight(candidate.URL, "/") == value.Upstream.URL) {
			selected = candidate.URL
			break
		}
	}
	// A supplied endpoint must occur in the card rather than bypassing its contract.
	if selected == "" || ValidateURL(selected) != nil {
		return errors.New("select a valid HTTP+JSON A2A 1.0 interface from the card")
	}
	value.Upstream.URL = strings.TrimRight(selected, "/")
	// Secret references must pin a bucket; runtime names never select credential destinations.
	if (value.Upstream.SecretRef == "") != (value.Upstream.BucketID == uuid.Nil) {
		return errors.New("upstream secret_ref and bucket_id must be provided together")
	}
	// Reject unusable credentials during registration instead of discovering invalid reference syntax at dispatch.
	if value.Upstream.SecretRef != "" {
		if _, err := OriginSecretReference(value.Upstream.SecretRef); err != nil {
			return err
		}
	}
	// Bearer setup can follow registration. Unsupported schemes and mismatched supplied credentials still fail.
	if !AuthenticationReady(card, value.Upstream.SecretRef != "") && !AuthenticationReady(card, true) {
		return errors.New("the card must allow anonymous access or a single HTTP bearer scheme")
	}
	// Lifecycle values remain finite so unknown states cannot accidentally become callable.
	if value.Status != "active" && value.Status != "disabled" {
		return errors.New("agent status must be active or disabled")
	}
	// Dependencies are an explicit bounded request, never a wildcard grant.
	if len(value.RequiresAgents) > 64 {
		return errors.New("at most 64 agent dependencies are supported")
	}
	seen := map[string]bool{}
	for _, ref := range value.RequiresAgents {
		key := ref.Environment + "/" + ref.Agent
		// Ambiguous declarations must be corrected before any access review.
		if !NamePattern.MatchString(ref.Agent) || !NamePattern.MatchString(ref.Environment) || seen[key] {
			return errors.New("agent dependencies require unique valid names and environments")
		}
		seen[key] = true
	}
	value.SourceHash = Hash(value.Card)
	binding, _ := json.Marshal(value.Upstream)
	value.BindingHash = Hash(binding)
	return nil
}

// OriginSecretReference accepts agent-picker and named-bucket syntax without changing the pinned bucket identity.
func OriginSecretReference(value string) (secretref.Ref, error) {
	inner, ok := secretref.SingleTag(value)
	// Origin credentials are whole references, never literals or interpolated header expressions.
	if !ok {
		return secretref.Ref{}, errors.New("agent origin requires a bucket secret reference")
	}
	parts := strings.Split(inner, ".")
	// Normalize only the store segment; a bucket named "secrets" must retain its own name.
	if (len(parts) == 3 || len(parts) == 4) && parts[0] == "bucket" && parts[len(parts)-2] == "secrets" {
		parts[len(parts)-2] = "secret"
	}
	ref, err := secretref.Parse("${" + strings.Join(parts, ".") + "}")
	// Non-secret namespaces cannot supply bearer material, even when their reference grammar is otherwise valid.
	if err != nil || ref.Kind != secretref.KindSecret {
		return secretref.Ref{}, errors.New("agent origin requires a bucket secret reference")
	}
	return ref, nil
}

// AuthenticationReady checks whether the gateway can satisfy at least one declared alternative with the current binding.
func AuthenticationReady(card Card, hasSecret bool) bool {
	// An unsecured origin can optionally accept an administrator-supplied bearer credential.
	if len(card.SecurityRequirements) == 0 {
		return true
	}
	for _, raw := range card.SecurityRequirements {
		var requirement struct {
			Schemes map[string]struct {
				List []string `json:"list"`
			} `json:"schemes"`
		}
		// Malformed alternatives are not evidence that a destination permits anonymous access.
		if json.Unmarshal(raw, &requirement) != nil || requirement.Schemes == nil {
			continue
		}
		// An explicitly empty alternative allows unauthenticated access only.
		if len(requirement.Schemes) == 0 && !hasSecret {
			return true
		}
		// This release supports one bearer credential, not combined or negotiated authentication.
		if !hasSecret || len(requirement.Schemes) != 1 {
			continue
		}
		for name, scopes := range requirement.Schemes {
			scheme := card.SecuritySchemes[name]
			var httpAuth struct {
				Scheme string `json:"scheme"`
			}
			// OAuth scopes and other security union variants require a future explicit implementation.
			if len(scopes.List) == 0 && len(scheme) == 1 && json.Unmarshal(scheme["httpAuthSecurityScheme"], &httpAuth) == nil && strings.EqualFold(httpAuth.Scheme, "bearer") {
				return true
			}
		}
	}
	return false
}

// ValidateURL rejects credentials and fragments so approved origins cannot smuggle alternate routing.
func ValidateURL(raw string) error {
	u, err := url.Parse(raw)
	// HTTPS is required remotely; loopback HTTP supports local development fixtures.
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" || (u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1"))) {
		return errors.New("expected an HTTPS URL, or HTTP on loopback, without userinfo, query, or fragment")
	}
	return nil
}

// Hash makes stored source and routing revisions reproducible without retaining secrets.
func Hash(raw []byte) string { sum := sha256.Sum256(raw); return hex.EncodeToString(sum[:]) }

// GatewayCard rewrites only a fresh projection, never reusing a publisher signature over changed content.
func GatewayCard(value models.AgentRegistration, baseURL string) (json.RawMessage, error) {
	var card map[string]any
	// Corrupt stored cards cannot produce a partially trusted discovery response.
	if err := json.Unmarshal(value.Card, &card); err != nil {
		return nil, err
	}
	delete(card, "signatures")
	delete(card, "supportsAuthenticatedExtendedCard")
	card["supportedInterfaces"] = []Interface{{URL: strings.TrimRight(baseURL, "/") + "/a2a/" + value.ID.String(), ProtocolBinding: "HTTP+JSON", ProtocolVersion: "1.0"}}
	card["capabilities"] = map[string]any{}
	card["securitySchemes"] = map[string]any{"fused": map[string]any{"httpAuthSecurityScheme": map[string]any{"scheme": "bearer"}}}
	card["securityRequirements"] = []any{map[string]any{"schemes": map[string]any{"fused": map[string]any{"list": []string{}}}}}
	return json.Marshal(card)
}
