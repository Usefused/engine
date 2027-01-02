package sandbox

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"unicode/utf8"
)

const maxPhysicalJSONResponseBytes = 1 << 20

var (
	ErrPhysicalResponseTooLarge = errors.New("physical response exceeded JSON body limit")
	ErrPhysicalResponseNotJSON  = errors.New("physical response is not one JSON document")
	ErrPhysicalResponseStatus   = errors.New("physical response status is not successful")
)

// PhysicalResponseStatusError carries only the provider's bounded numeric
// status so public adapters can offer safe retry guidance without response data.
type PhysicalResponseStatusError struct {
	StatusCode int
}

// Error returns a stable diagnostic containing no provider-controlled body.
func (err *PhysicalResponseStatusError) Error() string {
	return fmt.Sprintf("%s: HTTP %d", ErrPhysicalResponseStatus, err.StatusCode)
}

// Unwrap preserves sentinel classification for existing execution policies.
func (err *PhysicalResponseStatusError) Unwrap() error {
	return ErrPhysicalResponseStatus
}

// PhysicalExecutionResult carries only the bounded canonical provider body
// consumed by the Unified interpreter.
type PhysicalExecutionResult struct {
	Body       []byte
	StatusCode int
}

// statusCapture tracks one immutable provider HTTP status and any sticky
// collection error shared across response collectors.
type statusCapture struct {
	status int
	err    error
}

// captureStatus ignores empty status frames and rejects conflicting nonzero statuses.
func (capture *statusCapture) captureStatus(status int) error {
	// Stream frames without an HTTP status leave the recorded status unchanged.
	if status <= 0 {
		return nil
	}
	// Once observed, the response status must remain immutable across frames.
	if capture.status != 0 && capture.status != status {
		capture.err = errors.New("physical response status changed during collection")
		return capture.err
	}
	capture.status = status
	return nil
}

// boundedJSONResponseCollector deliberately implements only the dispatcher's
// response stream contracts. It never records or logs captured provider data.
type boundedJSONResponseCollector struct {
	statusCapture
	body        bytes.Buffer
	mediaFamily string
}

// successfulResponseCollector discards compensation response bodies while
// retaining the provider status required to prove rollback success.
type successfulResponseCollector struct {
	statusCapture
}

// Send deliberately discards rollback bodies because they are neither public
// output nor dependency input.
func (collector *successfulResponseCollector) Send([]byte) error {
	return collector.err
}

// SendStatus records the provider status without allowing later stream frames to change it.
func (collector *successfulResponseCollector) SendStatus(status int) error {
	return collector.captureStatus(status)
}

// SendResponseContract keeps only status because compensation bodies and media
// metadata are deliberately unobservable.
func (collector *successfulResponseCollector) SendResponseContract(status int, _ string) error {
	return collector.captureStatus(status)
}

// Result accepts any 2xx compensation, including bodyless delete responses.
func (collector *successfulResponseCollector) Result() error {
	if collector.err != nil {
		return collector.err
	}
	if collector.status < 200 || collector.status >= 300 {
		return &PhysicalResponseStatusError{StatusCode: collector.status}
	}
	return nil
}

// newBoundedJSONResponseCollector creates a fresh one-megabyte collector with sticky validation failures.
func newBoundedJSONResponseCollector() *boundedJSONResponseCollector {
	return &boundedJSONResponseCollector{}
}

// Send appends provider bytes only while the fixed response budget remains.
func (collector *boundedJSONResponseCollector) Send(chunk []byte) error {
	if collector.err != nil {
		return collector.err
	}
	if len(chunk) > maxPhysicalJSONResponseBytes-collector.body.Len() {
		collector.body.Reset()
		collector.err = ErrPhysicalResponseTooLarge
		return collector.err
	}
	_, err := collector.body.Write(chunk)
	return err
}

// SendStatus records the provider status without allowing later stream frames to change it.
func (collector *boundedJSONResponseCollector) SendStatus(status int) error {
	return collector.captureStatus(status)
}

// SendResponseContract captures both status and media family for final JSON validation.
func (collector *boundedJSONResponseCollector) SendResponseContract(status int, mediaFamily string) error {
	if err := collector.captureStatus(status); err != nil {
		return err
	}
	collector.mediaFamily = mediaFamily
	return nil
}

// Result accepts one successful UTF-8 JSON document and returns a defensive compacted body copy
// without rewriting integer literals into scientific notation.
func (collector *boundedJSONResponseCollector) Result() (PhysicalExecutionResult, error) {
	// Surface sticky size or status-conflict errors first.
	if collector.err != nil {
		return PhysicalExecutionResult{}, collector.err
	}
	// Reject non-2xx upstream HTTP statuses without leaking provider response bodies.
	if collector.status < 200 || collector.status >= 300 {
		return PhysicalExecutionResult{}, &PhysicalResponseStatusError{StatusCode: collector.status}
	}
	// Require an explicit JSON response media classification before parsing.
	if collector.mediaFamily != "json" {
		return PhysicalExecutionResult{}, ErrPhysicalResponseNotJSON
	}
	compacted, err := compactSingleJSONDocument(collector.body.Bytes())
	// Fail closed when a provider returns invalid UTF-8, malformed JSON, or trailing tokens.
	if err != nil {
		return PhysicalExecutionResult{}, ErrPhysicalResponseNotJSON
	}
	return PhysicalExecutionResult{Body: compacted, StatusCode: collector.status}, nil
}

const maxPhysicalJSONDepth = 128

// compactSingleJSONDocument validates that raw is valid UTF-8 containing exactly one well-formed
// JSON value with no duplicate object keys or trailing tokens, then compacts whitespace while
// preserving exact JSON number literals (preventing RFC 8785 scientific-notation rewrites like 7500 -> 7.5e3).
func compactSingleJSONDocument(raw []byte) ([]byte, error) {
	// Reject invalid UTF-8 byte sequences fail-closed before decoding JSON.
	if !utf8.Valid(raw) {
		return nil, ErrPhysicalResponseNotJSON
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	// Walk the single JSON document without float64 coercion so duplicate keys fail closed while integers stay exact.
	if err := validateSingleJSONValue(decoder, 0); err != nil {
		return nil, ErrPhysicalResponseNotJSON
	}
	// Reject concatenated or trailing tokens after the first JSON document.
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, ErrPhysicalResponseNotJSON
	}
	var compacted bytes.Buffer
	compacted.Grow(len(raw))
	// Compact whitespace without altering numeric lexemes or escaping semantics.
	if err := json.Compact(&compacted, raw); err != nil {
		return nil, ErrPhysicalResponseNotJSON
	}
	return bytes.Clone(compacted.Bytes()), nil
}

// validateSingleJSONValue walks one JSON value token-by-token, rejecting duplicate object keys,
// excessive nesting depth, and malformed syntax without coercing integer literals into float64.
func validateSingleJSONValue(dec *json.Decoder, depth int) error {
	// Bound nesting depth so hostile provider payloads cannot exhaust the goroutine stack.
	if depth > maxPhysicalJSONDepth {
		return ErrPhysicalResponseNotJSON
	}
	tok, err := dec.Token()
	// Every JSON value must start with a valid JSON token.
	if err != nil {
		return ErrPhysicalResponseNotJSON
	}
	delim, isDelim := tok.(json.Delim)
	// Scalar primitives (strings, json.Number, booleans, null) require no recursive descent.
	if !isDelim {
		return nil
	}
	// Dispatch container delimiters to enforce duplicate-key and matching-delimiter invariants.
	switch delim {
	case '{':
		return validateJSONObject(dec, depth+1)
	case '[':
		return validateJSONArray(dec, depth+1)
	default:
		return ErrPhysicalResponseNotJSON
	}
}

// validateJSONObject validates every key/value member of a JSON object and rejects duplicate keys.
func validateJSONObject(dec *json.Decoder, depth int) error {
	seen := make(map[string]struct{})
	for dec.More() {
		keyTok, err := dec.Token()
		// Every object member must begin with a valid string key token.
		if err != nil {
			return ErrPhysicalResponseNotJSON
		}
		key, ok := keyTok.(string)
		// Reject non-string keys fail-closed.
		if !ok {
			return ErrPhysicalResponseNotJSON
		}
		// Reject duplicate object keys to prevent downstream JSON parser differentials.
		if _, dup := seen[key]; dup {
			return ErrPhysicalResponseNotJSON
		}
		seen[key] = struct{}{}
		// Recursively validate the member value under the incremented nesting bound.
		if err := validateSingleJSONValue(dec, depth); err != nil {
			return err
		}
	}
	endTok, err := dec.Token()
	// Require a matching closing brace for the object container.
	if err != nil || endTok != json.Delim('}') {
		return ErrPhysicalResponseNotJSON
	}
	return nil
}

// validateJSONArray validates every element of a JSON array under the nesting bound.
func validateJSONArray(dec *json.Decoder, depth int) error {
	for dec.More() {
		// Recursively validate each array element under the incremented nesting bound.
		if err := validateSingleJSONValue(dec, depth); err != nil {
			return err
		}
	}
	endTok, err := dec.Token()
	// Require a matching closing bracket for the array container.
	if err != nil || endTok != json.Delim(']') {
		return ErrPhysicalResponseNotJSON
	}
	return nil
}
