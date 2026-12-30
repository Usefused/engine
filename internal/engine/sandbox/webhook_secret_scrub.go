package sandbox

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// RedactedWebhookSecret replaces every extracted or known webhook secret in payloads,
// errors, logs, diagnostics, step storage, and caches before leaving the Go boundary.
const RedactedWebhookSecret = "[REDACTED]"

var (
	// ErrWebhookSecretMissing is returned when a contract declares a secret extraction path
	// whose target field is absent, null, or empty in a registration response.
	ErrWebhookSecretMissing = errors.New("webhook registration secret is missing")
	// ErrWebhookSecretAmbiguous is returned when a declared secret extraction path uses
	// wildcard/recursive selectors, resolves to a non-scalar container, or yields conflicting secrets.
	ErrWebhookSecretAmbiguous = errors.New("webhook registration secret declaration is ambiguous")
)

// ExtractAndScrubWebhookSecrets extracts declared provider webhook secrets from rawBody
// and returns scrubbed bytes with every declared secret path and extraSecrets replaced by
// "[REDACTED]". It fails closed when a declared secret path is missing or ambiguous, and
// ALWAYS returns scrubbed bytes even alongside an error so callers never leak raw secrets.
func ExtractAndScrubWebhookSecrets(rawBody []byte, secretPaths []string, extraSecrets ...string) ([]string, []byte, error) {
	return extractAndScrubWebhookSecrets(rawBody, secretPaths, extraSecrets, true)
}

// ScrubWebhookSecrets redacts any matching secretPaths and all extraSecrets with "[REDACTED]"
// without failing when a provider error body omits the declared secret fields or has malformed paths.
func ScrubWebhookSecrets(rawBody []byte, secretPaths []string, extraSecrets ...string) []byte {
	_, scrubbed, _ := extractAndScrubWebhookSecrets(rawBody, secretPaths, extraSecrets, false)
	return scrubbed
}

// extractAndScrubWebhookSecrets implements both strict registration extraction and best-effort
// error-body scrubbing through one shared path so redaction invariants never drift.
func extractAndScrubWebhookSecrets(rawBody []byte, secretPaths []string, extraSecrets []string, strict bool) ([]string, []byte, error) {
	// Empty bodies cannot satisfy a strict secret declaration; best-effort scrubbing preserves empty payloads.
	if len(bytes.TrimSpace(rawBody)) == 0 {
		// Fail closed in strict mode when at least one signing secret path is required.
		if strict && len(secretPaths) > 0 {
			return nil, nil, ErrWebhookSecretMissing
		}
		// Preserve nil for empty inputs rather than allocating an empty byte slice.
		if len(rawBody) == 0 {
			return nil, nil, nil
		}
		return nil, append([]byte(nil), rawBody...), nil
	}
	// Parse every declared path before returning any error so valid secret paths are still redacted.
	parsedPaths := make([][]string, 0, len(secretPaths))
	var firstErr error
	for _, rawPath := range secretPaths {
		segments, err := parseStrictSecretPath(rawPath)
		// In strict mode record the first invalid path while continuing to parse remaining valid paths.
		if err != nil {
			// Retain the earliest path error while allowing subsequent valid paths to be scrubbed.
			if strict && firstErr == nil {
				firstErr = err
			}
			continue
		}
		parsedPaths = append(parsedPaths, segments)
	}
	decoded, isJSON := decodeWebhookJSONUseNumber(rawBody)
	// Non-JSON bodies cannot satisfy declared JSON secret paths; still scrub known extraSecrets.
	if !isJSON {
		scrubbed := scrubTextSecrets(rawBody, extraSecrets)
		// Reject non-JSON payloads in strict mode whenever a secret path was declared.
		if strict {
			// Valid JSON paths cannot resolve against non-JSON payloads, so report missing secret.
			if len(parsedPaths) > 0 {
				return nil, scrubbed, ErrWebhookSecretMissing
			}
			// Propagate path-parse errors when all declared paths were malformed.
			if firstErr != nil {
				return nil, scrubbed, firstErr
			}
		}
		return nil, scrubbed, nil
	}
	extracted := make([]string, 0, len(parsedPaths))
	redactOnly := make([]string, 0)
	for _, segments := range parsedPaths {
		val, err := extractStrictSecretValue(decoded, segments)
		// Handle extraction failures while ensuring echoed values are still collected for redaction.
		if err != nil {
			// Record the first extraction failure in strict mode while continuing to redact all paths.
			if strict && firstErr == nil {
				firstErr = err
			}
			// When a secret path resolves to a container or rejected number, collect its scalar leaves
			// solely for text redaction so echoed copies elsewhere in the payload cannot leak.
			if errors.Is(err, ErrWebhookSecretAmbiguous) {
				collectSecretRedactionLeaves(decoded, segments, &redactOnly)
			}
			continue
		}
		extracted = append(extracted, val)
	}
	// Deduplicate identical extracted secrets and reject multiple distinct secrets as ambiguous
	// when a single channel/signing secret slot must be persisted unambiguously.
	unique := dedupeNonEmptyStrings(extracted)
	if strict && len(unique) > 1 && firstErr == nil {
		firstErr = ErrWebhookSecretAmbiguous
	}
	allSecrets := append(append(append([]string(nil), unique...), redactOnly...), extraSecrets...)
	scrubbed := redactDecodedJSON(decoded, parsedPaths, allSecrets)
	encoded, encErr := json.Marshal(scrubbed)
	// Fall back to plain-text scrubbing if re-encoding ever fails.
	if encErr != nil {
		fallback := scrubTextSecrets(rawBody, allSecrets)
		// Surface the original strict error ahead of marshal errors when present.
		if strict {
			if firstErr != nil {
				return nil, fallback, firstErr
			}
			return nil, fallback, encErr
		}
		return nil, fallback, nil
	}
	// Run a final literal pass over marshaled bytes in case any secret survived in a numeric or escaped form.
	encoded = scrubTextSecrets(encoded, allSecrets)
	// Return scrubbed bytes alongside any strict extraction or ambiguity failure.
	if strict && firstErr != nil {
		return nil, encoded, firstErr
	}
	// Non-strict callers only consume the scrubbed payload bytes.
	if !strict {
		return nil, encoded, nil
	}
	return unique, encoded, nil
}

// parseStrictSecretPath converts JSONPath ($.a.b), JSON Pointer (/a/b), or dot notation (a.b)
// into exact object segments while rejecting ambiguous wildcards, slices, empty segments, and recursive descent.
func parseStrictSecretPath(raw string) ([]string, error) {
	trimmed := strings.TrimSpace(raw)
	// Empty path declarations cannot identify a signing secret deterministically.
	if trimmed == "" {
		return nil, ErrWebhookSecretAmbiguous
	}
	// Wildcards, recursive descent, filters, and array selectors can match multiple secrets ambiguously.
	if strings.ContainsAny(trimmed, "*?@[],") || strings.Contains(trimmed, "..") || strings.Contains(trimmed, "#") {
		return nil, fmt.Errorf("%w: unsupported selector in %q", ErrWebhookSecretAmbiguous, trimmed)
	}
	// Normalize supported selector prefixes (JSONPath, JSON Pointer, or root rejection).
	if strings.HasPrefix(trimmed, "$.") {
		trimmed = strings.TrimPrefix(trimmed, "$.")
	} else if strings.HasPrefix(trimmed, "/") {
		// Split JSON Pointer directly so empty segments like "/a//b" or "/" fail closed instead of being skipped.
		parts := strings.Split(strings.TrimPrefix(trimmed, "/"), "/")
		out := make([]string, 0, len(parts))
		for _, part := range parts {
			// Empty JSON Pointer segments are ambiguous and rejected fail-closed.
			if part == "" {
				return nil, fmt.Errorf("%w: empty segment in %q", ErrWebhookSecretAmbiguous, trimmed)
			}
			// Decode JSON Pointer escapes per RFC 6901 (~1 -> /, ~0 -> ~).
			unescaped := strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
			out = append(out, unescaped)
		}
		// Require at least one non-empty pointer segment so the root document cannot be selected.
		if len(out) == 0 {
			return nil, ErrWebhookSecretAmbiguous
		}
		return out, nil
	} else if trimmed == "$" {
		// Selecting the document root is never a single scalar signing secret.
		return nil, ErrWebhookSecretAmbiguous
	}
	segments := strings.Split(trimmed, ".")
	out := make([]string, 0, len(segments))
	for _, seg := range segments {
		// Reject empty dot-notation segments (e.g. "a..b" or ".secret") as ambiguous.
		if seg == "" {
			return nil, ErrWebhookSecretAmbiguous
		}
		out = append(out, seg)
	}
	// Require at least one path segment after parsing.
	if len(out) == 0 {
		return nil, ErrWebhookSecretAmbiguous
	}
	return out, nil
}

// extractStrictSecretValue walks decoded JSON along exact segments and requires a non-empty scalar
// string or exact int64 JSON integer.
func extractStrictSecretValue(root any, segments []string) (string, error) {
	cur := root
	for _, seg := range segments {
		obj, ok := cur.(map[string]any)
		// Encountering a non-object before reaching the leaf means the path is absent or ambiguous (array).
		if !ok {
			// Arrays encountered along an object path indicate ambiguous multi-element targeting.
			if _, isSlice := cur.([]any); isSlice {
				return "", ErrWebhookSecretAmbiguous
			}
			return "", ErrWebhookSecretMissing
		}
		next, exists := obj[seg]
		// Missing keys or explicit JSON nulls mean the provider omitted the signing secret.
		if !exists || next == nil {
			return "", ErrWebhookSecretMissing
		}
		cur = next
	}
	// Admit only non-empty scalar strings or exact int64 integers as deterministic signing secrets.
	switch typed := cur.(type) {
	case string:
		trimmed := strings.TrimSpace(typed)
		// Reject empty or whitespace-only strings as missing secrets.
		if trimmed == "" {
			return "", ErrWebhookSecretMissing
		}
		return typed, nil
	case json.Number:
		// Accept only exact int64 JSON integers so floats or overflowing numbers never silently coerce to "0".
		if _, err := typed.Int64(); err != nil {
			return "", ErrWebhookSecretAmbiguous
		}
		return typed.String(), nil
	case []any, map[string]any:
		// Containers cannot be stored as a single signing secret unambiguously.
		return "", ErrWebhookSecretAmbiguous
	default:
		// Booleans and unexpected types cannot represent a valid signing secret.
		return "", ErrWebhookSecretAmbiguous
	}
}

// collectSecretRedactionLeaves walks segments in root and appends every scalar string or number
// inside the resolved node to out solely for text redaction (never as an extracted secret).
func collectSecretRedactionLeaves(root any, segments []string, out *[]string) {
	cur := root
	for _, seg := range segments {
		obj, ok := cur.(map[string]any)
		// Stop cleanly if an intermediate container is not an object.
		if !ok {
			return
		}
		next, exists := obj[seg]
		// Stop cleanly when the declared path does not exist or is null.
		if !exists || next == nil {
			return
		}
		cur = next
	}
	appendScalarLeavesForRedaction(cur, out)
}

// appendScalarLeavesForRedaction recursively harvests string and JSON number leaves for redaction.
func appendScalarLeavesForRedaction(val any, out *[]string) {
	// Harvest only string and numeric leaves inside nested arrays or objects.
	switch typed := val.(type) {
	case string:
		// Skip whitespace-only strings so redaction never matches trivial spaces.
		if strings.TrimSpace(typed) != "" {
			*out = append(*out, typed)
		}
	case json.Number:
		// Collect non-empty numeric tokens so echoed numeric secrets are scrubbed.
		if typed.String() != "" {
			*out = append(*out, typed.String())
		}
	case []any:
		for _, item := range typed {
			appendScalarLeavesForRedaction(item, out)
		}
	case map[string]any:
		for _, item := range typed {
			appendScalarLeavesForRedaction(item, out)
		}
	}
}

// redactDecodedJSON clones and scrubs any node matching declared secretPaths or containing known secrets.
func redactDecodedJSON(root any, paths [][]string, secrets []string) any {
	cleanSecrets := dedupeNonEmptyStrings(secrets)
	// First recursively scrub any string values or map keys containing known secret substrings.
	scrubbed := redactJSONValue(root, cleanSecrets)
	// Then explicitly overwrite every declared secretPath slot regardless of its value type.
	for _, segments := range paths {
		redactJSONPathInPlace(scrubbed, segments)
	}
	return scrubbed
}

// redactJSONValue replaces secret substrings inside decoded JSON strings and object keys.
func redactJSONValue(val any, secrets []string) any {
	// Recursively walk containers while leaving primitives other than strings untouched.
	switch typed := val.(type) {
	case string:
		return redactStringSecrets(typed, secrets)
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = redactJSONValue(item, secrets)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(typed))
		for k, item := range typed {
			out[redactStringSecrets(k, secrets)] = redactJSONValue(item, secrets)
		}
		return out
	default:
		return val
	}
}

// redactJSONPathInPlace overwrites the leaf value at segments with RedactedWebhookSecret when present.
func redactJSONPathInPlace(root any, segments []string) {
	// Skip empty paths so root documents are never silently overwritten.
	if len(segments) == 0 {
		return
	}
	cur := root
	for i := 0; i < len(segments)-1; i++ {
		obj, ok := cur.(map[string]any)
		// Abort path walk when an intermediate node is absent or not an object.
		if !ok {
			return
		}
		next, exists := obj[segments[i]]
		// Abort when the declared intermediate key is absent.
		if !exists {
			return
		}
		cur = next
	}
	obj, ok := cur.(map[string]any)
	// Only overwrite leaves inside object containers to match exact key addressing.
	if !ok {
		return
	}
	leaf := segments[len(segments)-1]
	// Preserve object structure by redacting only fields that actually exist.
	if _, exists := obj[leaf]; exists {
		obj[leaf] = RedactedWebhookSecret
	}
}

// decodeWebhookJSONUseNumber parses JSON while preserving numeric precision for non-secret fields.
func decodeWebhookJSONUseNumber(raw []byte) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var decoded any
	// Treat malformed JSON as non-JSON so callers fall back to text scrubbing safely.
	if err := dec.Decode(&decoded); err != nil {
		return nil, false
	}
	return decoded, true
}

// scrubTextSecrets replaces literal occurrences of every non-empty secret inside raw bytes.
func scrubTextSecrets(raw []byte, secrets []string) []byte {
	clean := dedupeNonEmptyStrings(secrets)
	// Avoid string conversion when there are no bytes or no non-empty secrets to scrub.
	if len(raw) == 0 || len(clean) == 0 {
		return append([]byte(nil), raw...)
	}
	return []byte(redactStringSecrets(string(raw), clean))
}

// redactStringSecrets replaces every non-empty secret substring with "[REDACTED]".
func redactStringSecrets(s string, secrets []string) string {
	out := s
	for _, secret := range secrets {
		// Replace only non-empty secret matches so empty strings cannot corrupt output.
		if secret != "" && strings.Contains(out, secret) {
			out = strings.ReplaceAll(out, secret, RedactedWebhookSecret)
		}
	}
	return out
}

// dedupeNonEmptyStrings filters empty entries and preserves first-seen order without duplicates.
func dedupeNonEmptyStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, v := range values {
		// Drop blank entries so empty strings never trigger redaction matches.
		if v == "" {
			continue
		}
		// Keep only the first occurrence of each distinct secret.
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}
