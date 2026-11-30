package qjswasm

import (
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/go-sourcemap/sourcemap"
)

const inlineSourceMapPrefix = "data:application/json;base64,"

var (
	sourceMapURLPattern = regexp.MustCompile(`(?m)^\s*//[#@]\s*sourceMappingURL=(\S+)\s*$`)
	qjsFramePattern     = regexp.MustCompile(`\(fused-capability\.js:(\d+)(?::(\d+))?\)`)
)

// parseInlineSourceMap enforces the inline-only source-map policy and parses any embedded map once at compile time.
func parseInlineSourceMap(bundle []byte) (*sourcemap.Consumer, error) {
	matches := sourceMapURLPattern.FindAllSubmatch(bundle, -1)
	// Bundles without a sourceMappingURL directive require no remapping.
	if len(matches) == 0 {
		return nil, nil
	}
	// Match the last directive per the Source Map specification while rejecting any external reference.
	for _, match := range matches {
		url := string(match[1])
		// External source maps could otherwise prompt file or network lookups from untrusted bundles.
		if !strings.HasPrefix(url, inlineSourceMapPrefix) {
			return nil, errors.New("only inline source maps are supported")
		}
	}
	encoded := string(matches[len(matches)-1][1])[len(inlineSourceMapPrefix):]
	raw, err := base64.StdEncoding.DecodeString(encoded)
	// Malformed base64 source maps are rejected rather than silently ignored.
	if err != nil {
		return nil, errors.New("inline source map is invalid")
	}
	consumer, err := sourcemap.Parse("fused-capability.js", raw)
	// Corrupted source maps fail compilation before entering the resident bytecode cache.
	if err != nil {
		return nil, errors.New("inline source map is invalid")
	}
	return consumer, nil
}

// remapStack translates QuickJS frames in fused-capability.js back to authored TypeScript coordinates.
func remapStack(stack string, consumer *sourcemap.Consumer) string {
	// Skip remapping when the bundle had no inline map or the error carried no stack.
	if consumer == nil || stack == "" {
		return stack
	}
	return qjsFramePattern.ReplaceAllStringFunc(stack, func(frame string) string {
		parts := qjsFramePattern.FindStringSubmatch(frame)
		// Preserve unparseable frames verbatim instead of corrupting stack output.
		if len(parts) < 2 {
			return frame
		}
		line, err := strconv.Atoi(parts[1])
		// Source-map lookup is 1-based; leave invalid line numbers untouched.
		if err != nil || line < 1 {
			return frame
		}
		col := 1
		// QuickJS emits :line:col when column tracking is available, or :line alone.
		if len(parts) >= 3 && parts[2] != "" {
			// Accept only positive 1-based column offsets to keep lookup coordinates valid.
			if parsed, convErr := strconv.Atoi(parts[2]); convErr == nil && parsed >= 1 {
				col = parsed
			}
		}
		file, _, origLine, origCol, ok := consumer.Source(line, col)
		// QuickJS column offsets can sit on a token boundary; fall back to column 1 if exact lookup misses.
		if !ok && col > 1 {
			file, _, origLine, origCol, ok = consumer.Source(line, 1)
		}
		// Unmapped frames stay as generated JS locations rather than dropping stack context.
		if !ok || file == "" {
			return frame
		}
		// Omit column numbers when the map records only line-level mappings.
		if origCol > 0 {
			return fmt.Sprintf("(%s:%d:%d)", file, origLine, origCol)
		}
		return fmt.Sprintf("(%s:%d)", file, origLine)
	})
}
