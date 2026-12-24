package webhooklifecycle

import (
	"errors"
	"regexp"
	"strings"
)

// WebhookSigningSecretPlaceholder binds a service signature_policy secret_ref
// to the dynamic signing secret returned by lifecycle.register.extract.signing_secret_path.
const WebhookSigningSecretPlaceholder = "${webhook.signing_secret}"

// SourceKind classifies how one lifecycle binding string resolves at Engine runtime.
type SourceKind string

const (
	// SourceLiteral carries a static non-template string value.
	SourceLiteral SourceKind = "literal"
	// SourceWebhook resolves one closed Engine-managed subscription field (${webhook.<field>}).
	SourceWebhook SourceKind = "webhook"
	// SourceWebhookParam resolves a validated non-secret parameter (${webhook.params.<key>}).
	SourceWebhookParam SourceKind = "webhook_param"
	// SourceWebhookState resolves a persisted non-secret state key (${webhook.state.<key>}).
	SourceWebhookState SourceKind = "webhook_state"
	// SourceConnectionResource resolves a connected OAuth resource attribute (${resource.<path>}).
	SourceConnectionResource SourceKind = "connection_resource"
)

const (
	// WebhookFieldCallbackURL resolves Engine's trusted public callback URL.
	WebhookFieldCallbackURL = "callback_url"
	// WebhookFieldChannelID resolves the generated subscription UUID.
	WebhookFieldChannelID = "channel_id"
	// WebhookFieldChannelToken resolves the generated per-subscription verification token.
	WebhookFieldChannelToken = "channel_token"
	// WebhookFieldRemoteID resolves the persisted provider subscription ID.
	WebhookFieldRemoteID = "remote_id"
	// WebhookFieldResourceID resolves the persisted provider resource ID.
	WebhookFieldResourceID = "resource_id"
	// WebhookFieldEvents resolves the configured event allowlist.
	WebhookFieldEvents = "events"
	// WebhookFieldTTLSeconds resolves renewal.requested_ttl_seconds.
	WebhookFieldTTLSeconds = "ttl_seconds"
	// WebhookFieldExpiresAtMs resolves now + requested_ttl_seconds in Unix epoch milliseconds.
	WebhookFieldExpiresAtMs = "expires_at_ms"
	// WebhookFieldExpiresAtRFC3339 resolves now + requested_ttl_seconds as RFC 3339 UTC.
	WebhookFieldExpiresAtRFC3339 = "expires_at_rfc3339"
)

// Expression is the compiled representation of one lifecycle binding string.
// Raw retains the original expression while Kind and Field/Key/SourcePath drive
// closed runtime evaluation without re-parsing arbitrary strings.
type Expression struct {
	Kind       SourceKind
	Raw        string
	Field      string
	Key        string
	SourcePath string
}

var (
	// lifecycleKeyPattern matches bounded parameter and state key identifiers.
	lifecycleKeyPattern = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_.-]{0,63}$`)
	// resourceMetadataPathPattern mirrors connectionprofile's closed resource metadata grammar.
	resourceMetadataPathPattern = regexp.MustCompile(`^metadata\.([A-Za-z_][A-Za-z0-9_.-]{0,127})$`)
	// dollarReferencePattern catches unescaped $VAR spellings anywhere inside a literal string.
	dollarReferencePattern = regexp.MustCompile(`\$[A-Za-z_][A-Za-z0-9_]*`)
)

// errInvalidExpression omits caller input so malformed values are never echoed in errors or logs.
var errInvalidExpression = errors.New("webhook lifecycle binding expression is invalid")

// IsWebhookSigningSecretRef reports whether value selects the dynamic
// provider-returned signing secret managed by webhooklifecycle.
func IsWebhookSigningSecretRef(value string) bool {
	return strings.TrimSpace(value) == WebhookSigningSecretPlaceholder
}

// ParseExpression classifies a lifecycle binding string against the closed
// ${webhook.*} and ${resource.*} allowlist, rejecting arbitrary interpolation
// or environment variable syntax.
func ParseExpression(value string) (Expression, error) {
	// Any string containing "${" must be one exact closed tag; never downgrade malformed templates to literals.
	if strings.Contains(value, "${") {
		return parseDynamicExpression(value)
	}
	// Reject leading "$" or embedded "$VAR" references so shell/env syntax cannot slip through as literals.
	if strings.HasPrefix(value, "$") || dollarReferencePattern.MatchString(value) {
		return Expression{}, errInvalidExpression
	}
	return Expression{Kind: SourceLiteral, Raw: value}, nil
}

// parseDynamicExpression parses one whole-value ${...} tag into a closed webhook or resource reference.
func parseDynamicExpression(value string) (Expression, error) {
	inner, ok := singleTag(value)
	// Multi-tag strings or text wrapped around tags are rejected to keep the grammar non-templating.
	if !ok {
		return Expression{}, errInvalidExpression
	}
	// Route webhook.* and resource.* through their independent closed allowlists.
	switch {
	case strings.HasPrefix(inner, "webhook."):
		return parseWebhookExpression(value, strings.TrimPrefix(inner, "webhook."))
	case strings.HasPrefix(inner, "resource."):
		return parseResourceExpression(value, strings.TrimPrefix(inner, "resource."))
	default:
		return Expression{}, errInvalidExpression
	}
}

// parseWebhookExpression validates exact ${webhook.*} runtime references, params, and state keys.
func parseWebhookExpression(raw, path string) (Expression, error) {
	// Prefix branches handle dynamic non-secret params and persisted state keys.
	if strings.HasPrefix(path, "params.") {
		return parseWebhookKeyExpression(raw, SourceWebhookParam, strings.TrimPrefix(path, "params."))
	}
	// State keys allow steps to consume opaque cursors captured by prepare or hydrate.
	if strings.HasPrefix(path, "state.") {
		return parseWebhookKeyExpression(raw, SourceWebhookState, strings.TrimPrefix(path, "state."))
	}
	// Built-in subscription fields are checked against the closed runtime table.
	if isAllowedWebhookField(path) {
		return Expression{Kind: SourceWebhook, Raw: raw, Field: path}, nil
	}
	return Expression{}, errInvalidExpression
}

// parseWebhookKeyExpression enforces the bounded identifier pattern on param and state keys.
func parseWebhookKeyExpression(raw string, kind SourceKind, key string) (Expression, error) {
	// Reject keys outside the identifier grammar so path traversal or empty keys cannot reach runtime maps.
	if !lifecycleKeyPattern.MatchString(key) {
		return Expression{}, errInvalidExpression
	}
	return Expression{Kind: kind, Raw: raw, Key: key}, nil
}

// parseResourceExpression admits only the exact connection-resource paths supported by connectionprofile.
func parseResourceExpression(raw, path string) (Expression, error) {
	// Restrict addressable resource fields to stable identity, trusted routing base URL, and declared metadata.
	if path == "provider_resource_id" || path == "base_url" || resourceMetadataPathPattern.MatchString(path) {
		return Expression{Kind: SourceConnectionResource, Raw: raw, SourcePath: path}, nil
	}
	return Expression{}, errInvalidExpression
}

// isAllowedWebhookField reports whether field is one of the closed built-in ${webhook.*} references.
func isAllowedWebhookField(field string) bool {
	// Explicit allowlist excludes ${webhook.signing_secret} from outbound hook bindings.
	switch field {
	case WebhookFieldCallbackURL,
		WebhookFieldChannelID,
		WebhookFieldChannelToken,
		WebhookFieldRemoteID,
		WebhookFieldResourceID,
		WebhookFieldEvents,
		WebhookFieldTTLSeconds,
		WebhookFieldExpiresAtMs,
		WebhookFieldExpiresAtRFC3339:
		return true
	default:
		return false
	}
}

// singleTag extracts the inner reference when value is exactly one ${...} expression with no nested braces.
func singleTag(value string) (string, bool) {
	// Whole-value delimiters prevent partial interpolation templates.
	if !strings.HasPrefix(value, "${") || !strings.HasSuffix(value, "}") {
		return "", false
	}
	inner := value[2 : len(value)-1]
	// Reject empty tags and concatenated expressions such as "${a}${b}".
	if inner == "" || strings.ContainsAny(inner, "{}") {
		return "", false
	}
	return inner, true
}
