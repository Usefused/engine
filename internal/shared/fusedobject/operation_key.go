package fusedobject

import (
	"errors"
	"strings"
	"unicode"
)

// ValidateStableOperationKey verifies that a stable operation key conforms to
// Fused's canonical protocol grammar before it is persisted or evaluated in grants.
func ValidateStableOperationKey(key string) error {
	// Empty keys cannot identify a provider operation for authorization.
	if key == "" {
		return errors.New("stable operation key must not be empty")
	}
	// Reject control characters and whitespace so keys remain unambiguous across SQL and audit logs.
	if strings.ContainsAny(key, "\r\n\x00") || strings.IndexFunc(key, unicode.IsSpace) >= 0 {
		return errors.New("stable operation key must not contain whitespace or control characters")
	}
	prefix, _, hasColon := strings.Cut(key, ":")
	// Every canonical key begins with a protocol prefix separated by a colon.
	if !hasColon {
		return errors.New("stable operation key is missing protocol prefix")
	}
	// Dispatch exact segment validation per supported protocol prefix.
	switch prefix {
	case "rest":
		return validateRestOperationKey(key)
	case "graphql":
		return validateGraphQLOperationKey(key)
	case "mcp":
		return validateMCPOperationKey(key)
	case "a2a":
		return validateA2AOperationKey(key)
	case "bridge":
		return validateBridgeOperationKey(key)
	default:
		return errors.New("unsupported stable operation key prefix")
	}
}

// validateRestOperationKey enforces rest:<method>:/... while allowing colons inside normalized paths.
func validateRestOperationKey(key string) error {
	// Split into at most three parts because REST paths may include custom-method colons.
	parts := strings.SplitN(key, ":", 3)
	// Require non-empty method and an absolute normalized path.
	if len(parts) != 3 || parts[1] == "" || !strings.HasPrefix(parts[2], "/") {
		return errors.New("REST stable operation key must match rest:<method>:/<path>")
	}
	method := parts[1]
	upper := strings.ToUpper(method)
	// Mirror Registry's canonical standard HTTP method casing so lowercase standard methods are rejected,
	// while preserving case-sensitive extension methods (e.g. OpenAPI 3.2 additionalOperations).
	switch upper {
	case "DELETE", "GET", "HEAD", "OPTIONS", "PATCH", "POST", "PUT", "QUERY", "TRACE":
		// Reject non-uppercase forms of standard methods so grants cannot split on method casing.
		if method != upper {
			return errors.New("REST stable operation key standard HTTP method must be uppercase")
		}
	}
	return nil
}

// validateGraphQLOperationKey enforces graphql:<query|mutation|subscription>:<name>.
func validateGraphQLOperationKey(key string) error {
	parts := strings.Split(key, ":")
	// GraphQL keys contain exactly three segments with no colons inside the operation name.
	if len(parts) != 3 || parts[2] == "" {
		return errors.New("GraphQL stable operation key must match graphql:<kind>:<name>")
	}
	// Restrict operation kinds to the three canonical GraphQL root types.
	switch parts[1] {
	case "query", "mutation", "subscription":
		return nil
	default:
		return errors.New("GraphQL stable operation key requires kind query, mutation, or subscription")
	}
}

// validateMCPOperationKey enforces mcp:<tool|prompt|resource>:<name>.
func validateMCPOperationKey(key string) error {
	parts := strings.Split(key, ":")
	// MCP identities contain exactly three colon-delimited segments with a non-empty capability name.
	if len(parts) != 3 || parts[2] == "" {
		return errors.New("MCP stable operation key must match mcp:<tool|prompt|resource>:<name>")
	}
	// Restrict MCP stable operation keys to the three admitted runtime capability kinds.
	switch parts[1] {
	case "tool", "prompt", "resource":
		return nil
	default:
		return errors.New("MCP stable operation key requires kind tool, prompt, or resource")
	}
}

// validateA2AOperationKey enforces a2a:action:<sendMessage|getTask|cancelTask>.
func validateA2AOperationKey(key string) error {
	parts := strings.Split(key, ":")
	// A2A identities must use the action namespace with a non-empty action name.
	if len(parts) != 3 || parts[1] != "action" || parts[2] == "" {
		return errors.New("A2A stable operation key must match a2a:action:<action>")
	}
	// Closed allowlist keeps grants scoped to supported A2A protocol actions.
	switch parts[2] {
	case "sendMessage", "getTask", "cancelTask":
		return nil
	default:
		return errors.New("A2A stable operation key requires sendMessage, getTask, or cancelTask")
	}
}

// validateBridgeOperationKey enforces bridge:<profile>:<connection>:<op>.
func validateBridgeOperationKey(key string) error {
	parts := strings.Split(key, ":")
	// Bridge identities require profile, connection, and operation segments with no extras.
	if len(parts) != 4 || parts[1] == "" || parts[2] == "" || parts[3] == "" {
		return errors.New("bridge stable operation key must match bridge:<profile>:<connection>:<op>")
	}
	return nil
}
