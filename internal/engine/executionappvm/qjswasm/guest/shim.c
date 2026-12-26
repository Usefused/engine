#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <stdio.h>
#include "quickjs.h"

/* Host imports provided by the Go wazero runtime. */
__attribute__((import_module("fused"), import_name("phase_timing")))
extern void host_phase_timing(const char *ptr, uint32_t len);

/* Execution status codes returned to the Go driver loop. */
enum {
    FUSED_STATUS_ERROR = -1,
    FUSED_STATUS_DONE = 0,
    FUSED_STATUS_YIELD = 1,
    FUSED_STATUS_WAIT = 2
};

/* Execution bounds matching engine-release/internal/engine/executionappvm/script.go. */
#define FUSED_MAX_HOST_CALLS 32
#define FUSED_MAX_BUNDLE_BYTES (2u << 20)
#define FUSED_MAX_INPUT_BYTES (1u << 20)
#define FUSED_MAX_OUTPUT_BYTES (1u << 20)
#define FUSED_MAX_DATA_BYTES (512u << 10)
#define FUSED_MAX_ENTRY_BYTES 256u
/* Bounded reply batch ceiling leaving headroom below QuickJS's 64 MiB heap and 96 MiB WASM linear memory caps. */
#define FUSED_MAX_REPLIES_BYTES (16u << 20)
#define FUSED_MAX_DIAGNOSTIC_BYTES 65536u
#define FUSED_JS_MEMORY_LIMIT (64u * 1024u * 1024u)
#define FUSED_JS_GC_THRESHOLD (16u * 1024u * 1024u)
#define FUSED_JS_STACK_LIMIT (384u * 1024u)

typedef struct {
    int active;
    JSValue resolve;
    JSValue reject;
} pending_promise_t;

typedef struct {
    int ordinal;
    const char *method;
    char *payload;
    size_t payload_len;
} queued_call_t;

typedef struct {
    char *data;
    size_t len;
    size_t cap;
} byte_buf_t;

/* Per-instance state; cleared on every fused_start / fused_reset call. */
static JSRuntime *g_rt = NULL;
static JSContext *g_ctx = NULL;
static JSValue g_root_promise = JS_UNDEFINED;
static uint64_t g_rng_state = 0;
static int g_call_count = 0;
static pending_promise_t g_pending[FUSED_MAX_HOST_CALLS + 1];
static queued_call_t g_queue[FUSED_MAX_HOST_CALLS];
static int g_queue_len = 0;

/* Shared output buffer read by the Go host after each exported call. */
static uint8_t *g_result_buf = NULL;
static uint32_t g_result_len = 0;

/*
 * Shared v2 inspection/invocation bootstrap contract matching
 * engine-release/internal/engine/executionappvm/script.go (capabilityBootstrapProgram).
 * Evaluated BEFORE untrusted bundle top-level code so intrinsics and phase hooks
 * cannot be monkey-patched to bypass validation or switch entry IDs.
 */
static const char FUSED_BOOTSTRAP_JS[] =
    "(() => {\n"
    "  const call = Function.prototype.call;\n"
    "  const hasOwn = call.bind(Object.prototype.hasOwnProperty);\n"
    "  const objectKeys = Object.keys;\n"
    "  const arrayIsArray = Array.isArray;\n"
    "  const jsonParse = JSON.parse;\n"
    "  const jsonStringify = JSON.stringify;\n"
    "  const strTrim = call.bind(String.prototype.trim);\n"
    "  const strIndexOf = call.bind(String.prototype.indexOf);\n"
    "  const strCharCodeAt = call.bind(String.prototype.charCodeAt);\n"
    "  const ErrorCtor = Error;\n"
    "  const phaseTiming = typeof globalThis.__fusedExecutionPhaseTiming === \"function\"\n"
    "    ? globalThis.__fusedExecutionPhaseTiming\n"
    "    : null;\n"
    "  const isValidEntryKey = (key) => {\n"
    "    // Mirror executionappvm.ValidEntryID: non-empty, trimmed, no NUL, no prototype keys, <= 256 UTF-8 bytes.\n"
    "    if (typeof key !== \"string\" || key.length === 0 || key.length > 256) return false;\n"
    "    if (strTrim(key) !== key || strIndexOf(key, \"\\u0000\") !== -1) return false;\n"
    "    if (key === \"__proto__\" || key === \"constructor\" || key === \"prototype\") return false;\n"
    "    let bytes = 0;\n"
    "    for (let i = 0; i < key.length; i++) {\n"
    "      const code = strCharCodeAt(key, i);\n"
    "      if (code < 0x80) bytes += 1;\n"
    "      else if (code < 0x800) bytes += 2;\n"
    "      else if (code >= 0xd800 && code <= 0xdbff && i + 1 < key.length) {\n"
    "        const next = strCharCodeAt(key, i + 1);\n"
    "        if (next >= 0xdc00 && next <= 0xdfff) {\n"
    "          bytes += 4;\n"
    "          i++;\n"
    "        } else {\n"
    "          bytes += 3;\n"
    "        }\n"
    "      } else bytes += 3;\n"
    "      if (bytes > 256) return false;\n"
    "    }\n"
    "    return true;\n"
    "  };\n"
    "  const inspect = () => {\n"
    "    const manifest = globalThis.FusedExecutionManifest;\n"
    "    // Reject v1 or malformed manifests before inspecting authored entries.\n"
    "    if (!manifest || typeof manifest !== \"object\" || arrayIsArray(manifest) || manifest.schemaVersion !== 2) {\n"
    "      throw new ErrorCtor(\"capability manifest is invalid\");\n"
    "    }\n"
    "    const app = globalThis.FusedUnifiedApp;\n"
    "    // Require object registries for both entries and exports.\n"
    "    if (!app || typeof app !== \"object\" || arrayIsArray(app) ||\n"
    "        !app.entries || typeof app.entries !== \"object\" || arrayIsArray(app.entries) ||\n"
    "        !app.exports || typeof app.exports !== \"object\" || arrayIsArray(app.exports)) {\n"
    "      throw new ErrorCtor(\"unified app declaration is invalid\");\n"
    "    }\n"
    "    const entryKeys = objectKeys(app.entries);\n"
    "    for (let i = 0; i < entryKeys.length; i++) {\n"
    "      const key = entryKeys[i];\n"
    "      // Reject prototype-polluting, empty, padded, NUL, or oversized entry keys.\n"
    "      if (!isValidEntryKey(key)) {\n"
    "        throw new ErrorCtor(\"unified app declaration is invalid\");\n"
    "      }\n"
    "      const entry = app.entries[key];\n"
    "      const hasHandlers = entry && typeof entry.input?.parse === \"function\" &&\n"
    "        typeof entry.output?.parse === \"function\" && typeof entry.execute === \"function\";\n"
    "      const hasNativeMeta = entry && entry.kind === \"native\" &&\n"
    "        typeof entry.nativeOperationId === \"string\" && entry.nativeOperationId.length > 0;\n"
    "      // Every registered entry must be executable or bound to native operation metadata.\n"
    "      if (!entry || typeof entry !== \"object\" || arrayIsArray(entry) || (!hasHandlers && !hasNativeMeta)) {\n"
    "        throw new ErrorCtor(\"unified app declaration is invalid\");\n"
    "      }\n"
    "    }\n"
    "    const exportKeys = objectKeys(app.exports);\n"
    "    for (let i = 0; i < exportKeys.length; i++) {\n"
    "      const target = app.exports[exportKeys[i]];\n"
    "      // Every export alias must target an own valid entry declared in app.entries.\n"
    "      if (!isValidEntryKey(target) || !hasOwn(app.entries, target)) {\n"
    "        throw new ErrorCtor(\"unified app declaration is invalid\");\n"
    "      }\n"
    "    }\n"
    "    const raw = jsonStringify(manifest);\n"
    "    // Require non-empty serialized JSON output.\n"
    "    if (typeof raw !== \"string\" || raw.length === 0) {\n"
    "      throw new ErrorCtor(\"capability manifest is unavailable\");\n"
    "    }\n"
    "    return raw;\n"
    "  };\n"
    "  const invoke = async (entryId, inputJSON) => {\n"
    "    const app = globalThis.FusedUnifiedApp;\n"
    "    const entries = app && typeof app === \"object\" && !arrayIsArray(app) ? app.entries : null;\n"
    "    // Verify the Go-supplied entryId against an own property on app.entries using captured intrinsics.\n"
    "    if (!isValidEntryKey(entryId) ||\n"
    "        !entries || typeof entries !== \"object\" || arrayIsArray(entries) ||\n"
    "        !hasOwn(entries, entryId)) {\n"
    "      throw new ErrorCtor(\"capability unavailable\");\n"
    "    }\n"
    "    const entry = entries[entryId];\n"
    "    // Only entries exposing input/output schemas and an execute function may run in the VM.\n"
    "    if (!entry || typeof entry !== \"object\" || arrayIsArray(entry) ||\n"
    "        typeof entry.input?.parse !== \"function\" ||\n"
    "        typeof entry.output?.parse !== \"function\" || typeof entry.execute !== \"function\") {\n"
    "      throw new ErrorCtor(\"capability unavailable\");\n"
    "    }\n"
    "    globalThis.__fusedExecutionPhase = \"input_validation\";\n"
    "    if (phaseTiming) phaseTiming(\"input_validation\");\n"
    "    const input = entry.input.parse(jsonParse(inputJSON));\n"
    "    globalThis.__fusedExecutionPhase = \"execute\";\n"
    "    if (phaseTiming) phaseTiming(\"execute\");\n"
    "    const output = await entry.execute({ input });\n"
    "    globalThis.__fusedExecutionPhase = \"output_validation\";\n"
    "    if (phaseTiming) phaseTiming(\"output_validation\");\n"
    "    globalThis.__fusedRawOutput = jsonStringify(output);\n"
    "    return jsonStringify(entry.output.parse(output));\n"
    "  };\n"
    "  return { inspect, invoke };\n"
    "})()";

/* buf_reserve ensures dynamic C output buffers can append without overflowing. */
static int buf_reserve(byte_buf_t *b, size_t extra) {
    // Reject additions that would wrap size_t before computing required capacity.
    if (extra >= SIZE_MAX || b->len > SIZE_MAX - extra - 1) {
        return 0;
    }
    size_t need = b->len + extra + 1;
    // Grow geometrically so diagnostic and batch serialization stay linear time.
    if (need <= b->cap) {
        return 1;
    }
    size_t next = b->cap ? b->cap : 256;
    while (next < need) {
        // Clamp to need when doubling would overflow size_t.
        if (next > SIZE_MAX / 2) {
            next = need;
            break;
        }
        next *= 2;
    }
    char *mem = (char *)realloc(b->data, next);
    // Allocation failure inside WASM must fail cleanly without corrupting prior state.
    if (!mem) {
        return 0;
    }
    b->data = mem;
    b->cap = next;
    return 1;
}

/* buf_append appends raw bytes into a dynamic buffer. */
static int buf_append(byte_buf_t *b, const char *s, size_t n) {
    if (!buf_reserve(b, n)) {
        return 0;
    }
    memcpy(b->data + b->len, s, n);
    b->len += n;
    b->data[b->len] = '\0';
    return 1;
}

/* buf_append_str appends a NUL-terminated string into a dynamic buffer. */
static int buf_append_str(byte_buf_t *b, const char *s) {
    return buf_append(b, s, strlen(s));
}

/* buf_append_json_str writes a JSON-escaped quoted string safely even after JS OOM. */
static int buf_append_json_str(byte_buf_t *b, const char *s, size_t n) {
    if (!buf_append(b, "\"", 1)) {
        return 0;
    }
    for (size_t i = 0; i < n; i++) {
        unsigned char c = (unsigned char)s[i];
        char esc[8];
        // Escape control characters and JSON delimiters so Go can always unmarshal diagnostics.
        switch (c) {
        case '"':
            if (!buf_append(b, "\\\"", 2)) return 0;
            break;
        case '\\':
            if (!buf_append(b, "\\\\", 2)) return 0;
            break;
        case '\b':
            if (!buf_append(b, "\\b", 2)) return 0;
            break;
        case '\f':
            if (!buf_append(b, "\\f", 2)) return 0;
            break;
        case '\n':
            if (!buf_append(b, "\\n", 2)) return 0;
            break;
        case '\r':
            if (!buf_append(b, "\\r", 2)) return 0;
            break;
        case '\t':
            if (!buf_append(b, "\\t", 2)) return 0;
            break;
        default:
            if (c < 0x20) {
                int k = snprintf(esc, sizeof(esc), "\\u%04x", c);
                if (!buf_append(b, esc, (size_t)k)) return 0;
            } else {
                if (!buf_append(b, (const char *)&c, 1)) return 0;
            }
            break;
        }
    }
    return buf_append(b, "\"", 1);
}

/* set_result replaces the host-readable output buffer with copied bytes. */
static void set_result(const uint8_t *data, uint32_t len) {
    if (g_result_buf) {
        free(g_result_buf);
        g_result_buf = NULL;
        g_result_len = 0;
    }
    // Empty results keep a NULL buffer with length zero.
    if (!data || len == 0) {
        return;
    }
    g_result_buf = (uint8_t *)malloc(len);
    // Leave result empty on OOM so the host sees an empty error payload instead of stale data.
    if (!g_result_buf) {
        return;
    }
    memcpy(g_result_buf, data, len);
    g_result_len = len;
}

/* set_result_take transfers ownership of a malloc-allocated buffer to the shared result slot. */
static void set_result_take(char *data, size_t len) {
    if (g_result_buf) {
        free(g_result_buf);
    }
    g_result_buf = (uint8_t *)data;
    g_result_len = (uint32_t)len;
}

/* truncate_utf8_len caps byte length without splitting a multi-byte UTF-8 sequence. */
static size_t truncate_utf8_len(const char *s, size_t len, size_t max_len) {
    // Leave strings already within the diagnostic byte cap untouched.
    if (len <= max_len) {
        return len;
    }
    size_t n = max_len;
    // Step back over UTF-8 continuation bytes (10xxxxxx) so truncated JSON remains valid UTF-8.
    while (n > 0 && ((unsigned char)s[n] & 0xC0) == 0x80) {
        n--;
    }
    return n;
}

/* set_diagnostic_error serializes a bounded DiagnosticError JSON payload without touching the JS heap. */
static void set_diagnostic_error(const char *phase, const char *msg, const char *stack, const char *resp, int truncated) {
    byte_buf_t b = {0};
    if (!phase || !phase[0]) {
        phase = "runtime";
    }
    if (!msg) {
        msg = "capability execution failed";
    }
    size_t msg_len = strlen(msg);
    // Cap retained diagnostic fields at 64 KiB on UTF-8 boundaries to match BoundDiagnostic in Go.
    if (msg_len > FUSED_MAX_DIAGNOSTIC_BYTES) {
        msg_len = truncate_utf8_len(msg, msg_len, FUSED_MAX_DIAGNOSTIC_BYTES);
        truncated = 1;
    }
    size_t stack_len = stack ? strlen(stack) : 0;
    if (stack_len > FUSED_MAX_DIAGNOSTIC_BYTES) {
        stack_len = truncate_utf8_len(stack, stack_len, FUSED_MAX_DIAGNOSTIC_BYTES);
        truncated = 1;
    }
    size_t resp_len = resp ? strlen(resp) : 0;
    if (resp_len > FUSED_MAX_DIAGNOSTIC_BYTES) {
        resp_len = truncate_utf8_len(resp, resp_len, FUSED_MAX_DIAGNOSTIC_BYTES);
        truncated = 1;
    }

    int ok = buf_append_str(&b, "{\"phase\":")
        && buf_append_json_str(&b, phase, strlen(phase))
        && buf_append_str(&b, ",\"message\":")
        && buf_append_json_str(&b, msg, msg_len);
    if (ok && stack_len > 0) {
        ok = buf_append_str(&b, ",\"stack\":") && buf_append_json_str(&b, stack, stack_len);
    }
    if (ok && resp_len > 0) {
        ok = buf_append_str(&b, ",\"response\":") && buf_append_json_str(&b, resp, resp_len);
    }
    if (ok && truncated) {
        ok = buf_append_str(&b, ",\"truncated\":true");
    }
    ok = ok && buf_append_str(&b, "}");
    // Fall back to a static JSON string if C heap allocation fails during OOM reporting.
    if (!ok) {
        free(b.data);
        static const char fallback[] = "{\"phase\":\"runtime\",\"message\":\"out of memory\"}";
        set_result((const uint8_t *)fallback, (uint32_t)(sizeof(fallback) - 1));
        return;
    }
    set_result_take(b.data, b.len);
}

/* clear_queue frees all queued host call payloads after delivering them to Go. */
static void clear_queue(void) {
    for (int i = 0; i < g_queue_len; i++) {
        free(g_queue[i].payload);
        g_queue[i].payload = NULL;
        g_queue[i].payload_len = 0;
    }
    g_queue_len = 0;
}

/* teardown_runtime releases all QuickJS values and runtime memory between executions. */
static void teardown_runtime(void) {
    clear_queue();
    if (g_ctx) {
        for (int i = 1; i <= FUSED_MAX_HOST_CALLS; i++) {
            // Release any unsettled promise resolvers before tearing down the context.
            if (g_pending[i].active) {
                JS_FreeValue(g_ctx, g_pending[i].resolve);
                JS_FreeValue(g_ctx, g_pending[i].reject);
                g_pending[i].active = 0;
            }
        }
        if (!JS_IsUndefined(g_root_promise)) {
            JS_FreeValue(g_ctx, g_root_promise);
            g_root_promise = JS_UNDEFINED;
        }
        JS_FreeContext(g_ctx);
        g_ctx = NULL;
    }
    if (g_rt) {
        JS_FreeRuntime(g_rt);
        g_rt = NULL;
    }
    g_call_count = 0;
}

/* dup_js_string copies a bounded UTF-8 string from a JSValue without leaving pointers into QuickJS. */
static char *dup_js_string(JSContext *ctx, JSValueConst val, int *truncated) {
    size_t len = 0;
    const char *raw = JS_ToCStringLen(ctx, &len, val);
    // Throwing getters or OOM during string conversion clear the nested exception safely.
    if (!raw) {
        JSValue nested = JS_GetException(ctx);
        JS_FreeValue(ctx, nested);
        return NULL;
    }
    // Cap copied JS strings on UTF-8 boundaries so diagnostics never emit broken codepoints.
    if (len > FUSED_MAX_DIAGNOSTIC_BYTES) {
        len = truncate_utf8_len(raw, len, FUSED_MAX_DIAGNOSTIC_BYTES);
        if (truncated) {
            *truncated = 1;
        }
    }
    char *copy = (char *)malloc(len + 1);
    if (copy) {
        memcpy(copy, raw, len);
        copy[len] = '\0';
    }
    JS_FreeCString(ctx, raw);
    return copy;
}

/* capture_exception extracts bounded diagnostic fields while defending against hostile getters. */
static void capture_exception(JSContext *ctx, JSValueConst exc, const char *default_phase) {
    int truncated = 0;
    char *phase = NULL;
    char *resp = NULL;
    char *msg = NULL;
    char *stack = NULL;

    JSValue global = JS_GetGlobalObject(ctx);
    JSValue phase_val = JS_GetPropertyStr(ctx, global, "__fusedExecutionPhase");
    // Read execution phase before evaluating any caller-controlled exception properties.
    if (!JS_IsException(phase_val) && !JS_IsUndefined(phase_val) && !JS_IsNull(phase_val)) {
        phase = dup_js_string(ctx, phase_val, &truncated);
    } else if (JS_IsException(phase_val)) {
        JS_FreeValue(ctx, JS_GetException(ctx));
    }
    JS_FreeValue(ctx, phase_val);

    JSValue raw_out = JS_GetPropertyStr(ctx, global, "__fusedRawOutput");
    // Preserve output-validation failure payloads before touching potentially throwing error getters.
    if (!JS_IsException(raw_out) && !JS_IsUndefined(raw_out) && !JS_IsNull(raw_out)) {
        resp = dup_js_string(ctx, raw_out, &truncated);
    } else if (JS_IsException(raw_out)) {
        JS_FreeValue(ctx, JS_GetException(ctx));
    }
    JS_FreeValue(ctx, raw_out);
    JS_FreeValue(ctx, global);

    msg = dup_js_string(ctx, exc, &truncated);
    // JavaScript permits throwing primitives and objects with throwing stack getters.
    if (JS_IsObject(exc)) {
        JSValue stack_val = JS_GetPropertyStr(ctx, exc, "stack");
        if (!JS_IsException(stack_val) && !JS_IsUndefined(stack_val) && !JS_IsNull(stack_val)) {
            stack = dup_js_string(ctx, stack_val, &truncated);
        } else if (JS_IsException(stack_val)) {
            JS_FreeValue(ctx, JS_GetException(ctx));
        }
        JS_FreeValue(ctx, stack_val);
    }

    set_diagnostic_error(phase ? phase : default_phase, msg ? msg : "Unhandled exception", stack, resp, truncated);
    free(phase);
    free(resp);
    free(msg);
    free(stack);
}

/* js_deterministic_random matches capabilityRandomSource (SplitMix64) in determinism.go bit-for-bit. */
static JSValue js_deterministic_random(JSContext *ctx, JSValueConst this_val, int argc, JSValueConst *argv) {
    (void)ctx;
    (void)this_val;
    (void)argc;
    (void)argv;
    g_rng_state += 0x9e3779b97f4a7c15ULL;
    uint64_t value = g_rng_state;
    value = (value ^ (value >> 30)) * 0xbf58476d1ce4e5b9ULL;
    value = (value ^ (value >> 27)) * 0x94d049bb133111ebULL;
    value ^= value >> 31;
    double out = (double)(value >> 11) / (double)(1ULL << 53);
    return JS_NewFloat64(ctx, out);
}

/* js_phase_timing forwards fixed Engine stage markers to the Go monotonic phaseClock. */
static JSValue js_phase_timing(JSContext *ctx, JSValueConst this_val, int argc, JSValueConst *argv) {
    (void)this_val;
    // Ignore malformed phase calls rather than letting authored code disrupt execution.
    if (argc < 1) {
        return JS_UNDEFINED;
    }
    size_t len = 0;
    const char *name = JS_ToCStringLen(ctx, &len, argv[0]);
    if (!name) {
        JS_FreeValue(ctx, JS_GetException(ctx));
        return JS_UNDEFINED;
    }
    host_phase_timing(name, (uint32_t)len);
    JS_FreeCString(ctx, name);
    return JS_UNDEFINED;
}

/* reject_immediately returns an already-rejected Promise with a bounded string reason. */
static JSValue reject_immediately(JSContext *ctx, const char *reason) {
    JSValue funcs[2];
    JSValue promise = JS_NewPromiseCapability(ctx, funcs);
    if (JS_IsException(promise)) {
        return promise;
    }
    JSValue err_str = JS_NewString(ctx, reason);
    JSValue ret = JS_Call(ctx, funcs[1], JS_UNDEFINED, 1, &err_str);
    JS_FreeValue(ctx, ret);
    JS_FreeValue(ctx, err_str);
    JS_FreeValue(ctx, funcs[0]);
    JS_FreeValue(ctx, funcs[1]);
    return promise;
}

/* enqueue_host_call assigns a deterministic ordinal and returns a Promise settled by Go. */
static JSValue enqueue_host_call(JSContext *ctx, const char *method, const char *payload, size_t payload_len) {
    // Enforce the per-invocation host call ceiling identically to scheduleCapabilityHostCall.
    if (g_call_count >= FUSED_MAX_HOST_CALLS || g_queue_len >= FUSED_MAX_HOST_CALLS) {
        return reject_immediately(ctx, "capability host call limit exceeded");
    }
    JSValue funcs[2];
    JSValue promise = JS_NewPromiseCapability(ctx, funcs);
    if (JS_IsException(promise)) {
        return promise;
    }
    char *copy = (char *)malloc(payload_len + 1);
    // Reject the promise cleanly if copying the JSON payload exceeds memory bounds.
    if (!copy) {
        JS_FreeValue(ctx, funcs[0]);
        JS_FreeValue(ctx, funcs[1]);
        JS_FreeValue(ctx, promise);
        return reject_immediately(ctx, "capability host call allocation failed");
    }
    memcpy(copy, payload, payload_len);
    copy[payload_len] = '\0';

    int ordinal = ++g_call_count;
    g_pending[ordinal].active = 1;
    g_pending[ordinal].resolve = funcs[0];
    g_pending[ordinal].reject = funcs[1];

    g_queue[g_queue_len].ordinal = ordinal;
    g_queue[g_queue_len].method = method;
    g_queue[g_queue_len].payload = copy;
    g_queue[g_queue_len].payload_len = payload_len;
    g_queue_len++;
    return promise;
}

/* js_host_fetch validates and queues one workspace operation request. */
static JSValue js_host_fetch(JSContext *ctx, JSValueConst this_val, int argc, JSValueConst *argv) {
    (void)this_val;
    if (argc < 1) {
        return reject_immediately(ctx, "workspace operation input is invalid");
    }
    size_t len = 0;
    const char *raw = JS_ToCStringLen(ctx, &len, argv[0]);
    if (!raw) {
        JS_FreeValue(ctx, JS_GetException(ctx));
        return reject_immediately(ctx, "workspace operation input is invalid");
    }
    // Bound input size before crossing the WASM boundary into Go.
    if (len == 0 || len > FUSED_MAX_INPUT_BYTES) {
        JS_FreeCString(ctx, raw);
        return reject_immediately(ctx, "workspace operation input is invalid");
    }
    JSValue promise = enqueue_host_call(ctx, "fetch", raw, len);
    JS_FreeCString(ctx, raw);
    return promise;
}

/* js_host_db_get queues one execution-document read. */
static JSValue js_host_db_get(JSContext *ctx, JSValueConst this_val, int argc, JSValueConst *argv) {
    (void)this_val;
    (void)argc;
    (void)argv;
    return enqueue_host_call(ctx, "dbGet", "null", 4);
}

/* js_host_db_set validates and queues one execution-document write. */
static JSValue js_host_db_set(JSContext *ctx, JSValueConst this_val, int argc, JSValueConst *argv) {
    (void)this_val;
    if (argc < 1) {
        return reject_immediately(ctx, "execution data exceeds its limit or is invalid");
    }
    size_t len = 0;
    const char *raw = JS_ToCStringLen(ctx, &len, argv[0]);
    if (!raw) {
        JS_FreeValue(ctx, JS_GetException(ctx));
        return reject_immediately(ctx, "execution data exceeds its limit or is invalid");
    }
    // Enforce the 512 KiB data cap before queuing the host call.
    if (len == 0 || len > FUSED_MAX_DATA_BYTES) {
        JS_FreeCString(ctx, raw);
        return reject_immediately(ctx, "execution data exceeds its limit or is invalid");
    }
    JSValue promise = enqueue_host_call(ctx, "dbSet", raw, len);
    JS_FreeCString(ctx, raw);
    return promise;
}

/* install_runtime_globals binds deterministic Math.random, __fusedHost, entry ID, raw input JSON, and phase timing. */
static int install_runtime_globals(JSContext *ctx, const char *entry_id, uint32_t entry_len, const char *input, uint32_t input_len) {
    JSValue global = JS_GetGlobalObject(ctx);

    JSValue math_obj = JS_GetPropertyStr(ctx, global, "Math");
    if (JS_IsObject(math_obj)) {
        JS_SetPropertyStr(ctx, math_obj, "random", JS_NewCFunction(ctx, js_deterministic_random, "random", 0));
    }
    JS_FreeValue(ctx, math_obj);

    JSValue bridge = JS_NewObject(ctx);
    JS_SetPropertyStr(ctx, bridge, "fetch", JS_NewCFunction(ctx, js_host_fetch, "fetch", 1));
    JS_SetPropertyStr(ctx, bridge, "dbGet", JS_NewCFunction(ctx, js_host_db_get, "dbGet", 0));
    JS_SetPropertyStr(ctx, bridge, "dbSet", JS_NewCFunction(ctx, js_host_db_set, "dbSet", 1));
    JS_SetPropertyStr(ctx, global, "__fusedHost", bridge);

    // Pass entry ID and raw input payload as non-writable, non-configurable globals so bundle code cannot mutate them.
    JSValue entry_val = JS_NewStringLen(ctx, entry_id, entry_len);
    if (JS_IsException(entry_val)) {
        JS_FreeValue(ctx, JS_GetException(ctx));
        JS_FreeValue(ctx, global);
        return 0;
    }
    // Omitting JS_PROP_WRITABLE and JS_PROP_CONFIGURABLE prevents overwriting or deleting fusedEntryId.
    if (JS_DefinePropertyValueStr(ctx, global, "fusedEntryId", entry_val, JS_PROP_ENUMERABLE) < 0) {
        JS_FreeValue(ctx, JS_GetException(ctx));
        JS_FreeValue(ctx, global);
        return 0;
    }
    JSValue input_val = JS_NewStringLen(ctx, input, input_len);
    if (JS_IsException(input_val)) {
        JS_FreeValue(ctx, JS_GetException(ctx));
        JS_FreeValue(ctx, global);
        return 0;
    }
    // Omitting JS_PROP_WRITABLE and JS_PROP_CONFIGURABLE prevents overwriting or deleting fusedInputJSON.
    if (JS_DefinePropertyValueStr(ctx, global, "fusedInputJSON", input_val, JS_PROP_ENUMERABLE) < 0) {
        JS_FreeValue(ctx, JS_GetException(ctx));
        JS_FreeValue(ctx, global);
        return 0;
    }
    JS_SetPropertyStr(ctx, global, "__fusedExecutionPhaseTiming", JS_NewCFunction(ctx, js_phase_timing, "__fusedExecutionPhaseTiming", 1));

    JS_FreeValue(ctx, global);
    return 1;
}

/* serialize_queued_calls encodes pending host calls into a JSON array for Go to execute concurrently. */
static int serialize_queued_calls(void) {
    byte_buf_t b = {0};
    int ok = buf_append(&b, "[", 1);
    for (int i = 0; ok && i < g_queue_len; i++) {
        char head[64];
        int k = snprintf(head, sizeof(head), "%s{\"ordinal\":%d,\"method\":", i > 0 ? "," : "", g_queue[i].ordinal);
        ok = buf_append(&b, head, (size_t)k)
            && buf_append_json_str(&b, g_queue[i].method, strlen(g_queue[i].method))
            && buf_append_str(&b, ",\"payload\":")
            && buf_append_json_str(&b, g_queue[i].payload, g_queue[i].payload_len)
            && buf_append(&b, "}", 1);
    }
    ok = ok && buf_append(&b, "]", 1);
    clear_queue();
    if (!ok) {
        free(b.data);
        set_diagnostic_error("runtime", "failed to serialize host calls", NULL, NULL, 0);
        return 0;
    }
    set_result_take(b.data, b.len);
    return 1;
}

/* drain_and_report executes pending JS microtasks and returns DONE, YIELD, WAIT, or ERROR to Go. */
static int drain_and_report(void) {
    JSContext *job_ctx = NULL;
    for (;;) {
        int rc = JS_ExecutePendingJob(g_rt, &job_ctx);
        // Propagate uncaught job exceptions cleanly instead of hanging on a pending promise.
        if (rc < 0) {
            JSValue exc = JS_GetException(job_ctx ? job_ctx : g_ctx);
            capture_exception(job_ctx ? job_ctx : g_ctx, exc, "execute");
            JS_FreeValue(job_ctx ? job_ctx : g_ctx, exc);
            return FUSED_STATUS_ERROR;
        }
        if (rc == 0) {
            break;
        }
    }

    JSPromiseStateEnum state = JS_PromiseState(g_ctx, g_root_promise);
    // Fulfilled root promise carries the Zod-validated JSON string output.
    if (state == JS_PROMISE_FULFILLED) {
        JSValue res = JS_PromiseResult(g_ctx, g_root_promise);
        // Only serialized JSON string outputs are valid; reject non-string values before conversion.
        if (!JS_IsString(res)) {
            JS_FreeValue(g_ctx, res);
            set_diagnostic_error("output_validation", "capability output is invalid", NULL, NULL, 0);
            return FUSED_STATUS_ERROR;
        }
        size_t len = 0;
        const char *str = JS_ToCStringLen(g_ctx, &len, res);
        // Clear pending QuickJS conversion exceptions (e.g., OOM) before returning an output error.
        if (!str) {
            JS_FreeValue(g_ctx, JS_GetException(g_ctx));
            JS_FreeValue(g_ctx, res);
            set_diagnostic_error("output_validation", "capability output is invalid", NULL, NULL, 0);
            return FUSED_STATUS_ERROR;
        }
        // Enforce the 1 MiB output ceiling before copying serialized results out of QuickJS.
        if (len == 0 || len > FUSED_MAX_OUTPUT_BYTES) {
            JS_FreeCString(g_ctx, str);
            JS_FreeValue(g_ctx, res);
            set_diagnostic_error("output_validation", "capability output is invalid", NULL, NULL, 0);
            return FUSED_STATUS_ERROR;
        }
        set_result((const uint8_t *)str, (uint32_t)len);
        JS_FreeCString(g_ctx, str);
        JS_FreeValue(g_ctx, res);
        return FUSED_STATUS_DONE;
    }
    // Rejected root promise extracts private diagnostics safely without leaking Go objects.
    if (state == JS_PROMISE_REJECTED) {
        JSValue reason = JS_PromiseResult(g_ctx, g_root_promise);
        capture_exception(g_ctx, reason, "execute");
        JS_FreeValue(g_ctx, reason);
        return FUSED_STATUS_ERROR;
    }
    // Queued host calls yield back to Go for concurrent execution.
    if (g_queue_len > 0) {
        if (!serialize_queued_calls()) {
            return FUSED_STATUS_ERROR;
        }
        return FUSED_STATUS_YIELD;
    }
    // Root promise is still pending with no newly queued calls; Go waits for an in-flight reply.
    return FUSED_STATUS_WAIT;
}

/* new_bounded_js_runtime constructs a QuickJS runtime with strict memory, GC, and call-stack caps. */
static JSRuntime *new_bounded_js_runtime(void) {
    JSRuntime *rt = JS_NewRuntime();
    if (!rt) {
        return NULL;
    }
    JS_SetMemoryLimit(rt, FUSED_JS_MEMORY_LIMIT);
    // Raise GC threshold above the 256 KiB default so short runs avoid wasted GC passes while loops still collect under 64 MiB.
    JS_SetGCThreshold(rt, FUSED_JS_GC_THRESHOLD);
    JS_SetMaxStackSize(rt, FUSED_JS_STACK_LIMIT);
    return rt;
}

/* fused_alloc allocates a guest buffer so the Go host can copy inputs into linear memory. */
__attribute__((export_name("fused_alloc")))
uint32_t fused_alloc(uint32_t size) {
    // Allocate at least one byte so zero-length guest staging calls return a valid non-NULL pointer.
    if (size == 0) {
        size = 1;
    }
    return (uint32_t)(uintptr_t)malloc(size);
}

/* fused_free releases a guest buffer previously allocated with fused_alloc. */
__attribute__((export_name("fused_free")))
void fused_free(uint32_t ptr) {
    free((void *)(uintptr_t)ptr);
}

/* fused_result_ptr returns the linear-memory pointer of the last call result. */
__attribute__((export_name("fused_result_ptr")))
uint32_t fused_result_ptr(void) {
    return (uint32_t)(uintptr_t)g_result_buf;
}

/* fused_result_len returns the byte length of the last call result. */
__attribute__((export_name("fused_result_len")))
uint32_t fused_result_len(void) {
    return g_result_len;
}

/* fused_reset tears down any active JS runtime and clears output buffers before returning an instance to a pool. */
__attribute__((export_name("fused_reset")))
void fused_reset(void) {
    teardown_runtime();
    set_result(NULL, 0);
}

/* fused_compile parses JavaScript source into immutable QuickJS bytecode without executing top-level code. */
__attribute__((export_name("fused_compile")))
int32_t fused_compile(uint32_t src_ptr, uint32_t src_len) {
    teardown_runtime();
    set_result(NULL, 0);
    // Reject empty, null, oversized, or size_t-wrapping bundle buffers before allocating a JS runtime.
    if (!src_ptr || src_len == 0 || src_len > FUSED_MAX_BUNDLE_BYTES || (size_t)src_len >= SIZE_MAX) {
        set_diagnostic_error("compilation", "capability bundle is invalid", NULL, NULL, 0);
        return FUSED_STATUS_ERROR;
    }
    JSRuntime *rt = new_bounded_js_runtime();
    JSContext *ctx = rt ? JS_NewContext(rt) : NULL;
    if (!ctx) {
        if (rt) JS_FreeRuntime(rt);
        set_diagnostic_error("compilation", "failed to initialize runtime", NULL, NULL, 0);
        return FUSED_STATUS_ERROR;
    }
    // QuickJS JS_Eval requires a NUL-terminated buffer; copy into a bounded buffer.
    char *src = (char *)malloc((size_t)src_len + 1);
    if (!src) {
        JS_FreeContext(ctx);
        JS_FreeRuntime(rt);
        set_diagnostic_error("compilation", "out of memory", NULL, NULL, 0);
        return FUSED_STATUS_ERROR;
    }
    memcpy(src, (const void *)(uintptr_t)src_ptr, src_len);
    src[src_len] = '\0';

    JSValue fn = JS_Eval(ctx, src, src_len, "fused-capability.js", JS_EVAL_TYPE_GLOBAL | JS_EVAL_FLAG_COMPILE_ONLY | JS_EVAL_FLAG_STRICT);
    free(src);
    // Syntax errors stay isolated to the compilation phase without reaching top-level evaluation.
    if (JS_IsException(fn)) {
        JSValue exc = JS_GetException(ctx);
        capture_exception(ctx, exc, "compilation");
        JS_FreeValue(ctx, exc);
        JS_FreeContext(ctx);
        JS_FreeRuntime(rt);
        return FUSED_STATUS_ERROR;
    }

    size_t bc_len = 0;
    uint8_t *bc = JS_WriteObject(ctx, &bc_len, fn, JS_WRITE_OBJ_BYTECODE);
    JS_FreeValue(ctx, fn);
    if (!bc || bc_len == 0) {
        JS_FreeContext(ctx);
        JS_FreeRuntime(rt);
        set_diagnostic_error("compilation", "failed to serialize bytecode", NULL, NULL, 0);
        return FUSED_STATUS_ERROR;
    }
    set_result(bc, (uint32_t)bc_len);
    js_free(ctx, bc);
    JS_FreeContext(ctx);
    JS_FreeRuntime(rt);
    return FUSED_STATUS_DONE;
}

/* fused_inspect evaluates compiled bytecode with no host bridge and returns the published JSON manifest. */
__attribute__((export_name("fused_inspect")))
int32_t fused_inspect(uint32_t bc_ptr, uint32_t bc_len) {
    teardown_runtime();
    set_result(NULL, 0);
    // Reject null or empty bytecode buffers before initializing QuickJS.
    if (!bc_ptr || bc_len == 0) {
        set_diagnostic_error("initialization", "capability bundle is invalid", NULL, NULL, 0);
        return FUSED_STATUS_ERROR;
    }
    JSRuntime *rt = new_bounded_js_runtime();
    JSContext *ctx = rt ? JS_NewContext(rt) : NULL;
    // Fail cleanly when QuickJS cannot allocate the isolated inspection realm.
    if (!ctx) {
        if (rt) JS_FreeRuntime(rt);
        set_diagnostic_error("initialization", "failed to initialize runtime", NULL, NULL, 0);
        return FUSED_STATUS_ERROR;
    }
    // Capture pristine JS intrinsics before evaluating untrusted bundle top-level code.
    JSValue helpers = JS_Eval(ctx, FUSED_BOOTSTRAP_JS, sizeof(FUSED_BOOTSTRAP_JS) - 1, "fused-bootstrap.js", JS_EVAL_TYPE_GLOBAL);
    if (JS_IsException(helpers)) {
        JSValue exc = JS_GetException(ctx);
        capture_exception(ctx, exc, "initialization");
        JS_FreeValue(ctx, exc);
        JS_FreeContext(ctx);
        JS_FreeRuntime(rt);
        return FUSED_STATUS_ERROR;
    }
    JSValue inspect_fn = JS_GetPropertyStr(ctx, helpers, "inspect");
    JS_FreeValue(ctx, helpers);
    // Bail out if bootstrap did not return a callable inspector function.
    if (!JS_IsFunction(ctx, inspect_fn)) {
        JS_FreeValue(ctx, inspect_fn);
        JS_FreeContext(ctx);
        JS_FreeRuntime(rt);
        set_diagnostic_error("initialization", "failed to initialize runtime", NULL, NULL, 0);
        return FUSED_STATUS_ERROR;
    }
    JSValue fn = JS_ReadObject(ctx, (const uint8_t *)(uintptr_t)bc_ptr, bc_len, JS_READ_OBJ_BYTECODE);
    // Deserialization failures isolate corrupted bytecode to initialization.
    if (JS_IsException(fn)) {
        JSValue exc = JS_GetException(ctx);
        capture_exception(ctx, exc, "initialization");
        JS_FreeValue(ctx, exc);
        JS_FreeValue(ctx, inspect_fn);
        JS_FreeContext(ctx);
        JS_FreeRuntime(rt);
        return FUSED_STATUS_ERROR;
    }
    JSValue eval_res = JS_EvalFunction(ctx, fn);
    // Top-level evaluation errors must reject inspection without publishing partial globals.
    if (JS_IsException(eval_res)) {
        JSValue exc = JS_GetException(ctx);
        capture_exception(ctx, exc, "initialization");
        JS_FreeValue(ctx, exc);
        JS_FreeValue(ctx, inspect_fn);
        JS_FreeContext(ctx);
        JS_FreeRuntime(rt);
        return FUSED_STATUS_ERROR;
    }
    JS_FreeValue(ctx, eval_res);

    // Call the pre-captured inspector so bundle overrides of Object/Array/JSON cannot weaken validation.
    JSValue manifest = JS_Call(ctx, inspect_fn, JS_UNDEFINED, 0, NULL);
    JS_FreeValue(ctx, inspect_fn);
    if (JS_IsException(manifest)) {
        JSValue exc = JS_GetException(ctx);
        capture_exception(ctx, exc, "initialization");
        JS_FreeValue(ctx, exc);
        JS_FreeContext(ctx);
        JS_FreeRuntime(rt);
        return FUSED_STATUS_ERROR;
    }
    size_t out_len = 0;
    const char *out_str = JS_ToCStringLen(ctx, &out_len, manifest);
    // Enforce the 1 MiB manifest bound inside the guest before copying bytes to Go.
    if (!out_str || out_len == 0 || out_len > FUSED_MAX_OUTPUT_BYTES) {
        if (out_str) JS_FreeCString(ctx, out_str);
        JS_FreeValue(ctx, manifest);
        JS_FreeContext(ctx);
        JS_FreeRuntime(rt);
        set_diagnostic_error("initialization", "capability manifest is invalid", NULL, NULL, 0);
        return FUSED_STATUS_ERROR;
    }
    set_result((const uint8_t *)out_str, (uint32_t)out_len);
    JS_FreeCString(ctx, out_str);
    JS_FreeValue(ctx, manifest);
    JS_FreeContext(ctx);
    JS_FreeRuntime(rt);
    return FUSED_STATUS_DONE;
}

/* fused_start initializes a fresh JS realm from cached bytecode and dispatches the selected v2 entry ID. */
__attribute__((export_name("fused_start")))
int32_t fused_start(uint32_t bc_ptr, uint32_t bc_len, uint32_t entry_ptr, uint32_t entry_len, uint32_t input_ptr, uint32_t input_len, uint64_t random_seed) {
    teardown_runtime();
    set_result(NULL, 0);
    // Reject missing bytecode or invalid/oversized entry ID buffers before allocating a QuickJS realm.
    if (!bc_ptr || bc_len == 0 || !entry_ptr || entry_len == 0 || entry_len > FUSED_MAX_ENTRY_BYTES) {
        set_diagnostic_error("initialization", "capability invocation is invalid", NULL, NULL, 0);
        return FUSED_STATUS_ERROR;
    }
    // Reject NULL input pointers with non-zero length and enforce the 1 MiB input bound.
    if ((!input_ptr && input_len > 0) || input_len > FUSED_MAX_INPUT_BYTES) {
        set_diagnostic_error("initialization", "capability invocation is invalid", NULL, NULL, 0);
        return FUSED_STATUS_ERROR;
    }
    const char *safe_entry = (const char *)(uintptr_t)entry_ptr;
    // Pass a static empty literal when input_len is zero so JS_NewStringLen never receives NULL.
    const char *safe_input = input_len == 0 ? "" : (const char *)(uintptr_t)input_ptr;
    g_rng_state = random_seed;

    g_rt = new_bounded_js_runtime();
    g_ctx = g_rt ? JS_NewContext(g_rt) : NULL;
    // Fail cleanly when QuickJS cannot initialize the execution realm.
    if (!g_ctx) {
        teardown_runtime();
        set_diagnostic_error("initialization", "failed to initialize runtime", NULL, NULL, 0);
        return FUSED_STATUS_ERROR;
    }
    // Fail before executing authored code if immutable invocation globals cannot be installed.
    if (!install_runtime_globals(g_ctx, safe_entry, entry_len, safe_input, input_len)) {
        teardown_runtime();
        set_diagnostic_error("initialization", "failed to initialize runtime", NULL, NULL, 0);
        return FUSED_STATUS_ERROR;
    }

    // Capture pristine intrinsics and phaseTiming before untrusted bundle top-level code executes.
    JSValue helpers = JS_Eval(g_ctx, FUSED_BOOTSTRAP_JS, sizeof(FUSED_BOOTSTRAP_JS) - 1, "fused-bootstrap.js", JS_EVAL_TYPE_GLOBAL);
    if (JS_IsException(helpers)) {
        JSValue exc = JS_GetException(g_ctx);
        capture_exception(g_ctx, exc, "initialization");
        JS_FreeValue(g_ctx, exc);
        teardown_runtime();
        return FUSED_STATUS_ERROR;
    }
    JSValue invoke_fn = JS_GetPropertyStr(g_ctx, helpers, "invoke");
    JS_FreeValue(g_ctx, helpers);
    // Reject unexpected bootstrap shape before reading untrusted bytecode.
    if (!JS_IsFunction(g_ctx, invoke_fn)) {
        JS_FreeValue(g_ctx, invoke_fn);
        teardown_runtime();
        set_diagnostic_error("initialization", "failed to initialize runtime", NULL, NULL, 0);
        return FUSED_STATUS_ERROR;
    }

    host_phase_timing("initialization", 14);
    JSValue fn = JS_ReadObject(g_ctx, (const uint8_t *)(uintptr_t)bc_ptr, bc_len, JS_READ_OBJ_BYTECODE);
    // Corrupted bytecode fails during initialization without executing any entry.
    if (JS_IsException(fn)) {
        JSValue exc = JS_GetException(g_ctx);
        capture_exception(g_ctx, exc, "initialization");
        JS_FreeValue(g_ctx, exc);
        JS_FreeValue(g_ctx, invoke_fn);
        teardown_runtime();
        return FUSED_STATUS_ERROR;
    }
    JSValue init_res = JS_EvalFunction(g_ctx, fn);
    // Top-level bundle exceptions abort invocation before entering the selected entry handler.
    if (JS_IsException(init_res)) {
        JSValue exc = JS_GetException(g_ctx);
        capture_exception(g_ctx, exc, "initialization");
        JS_FreeValue(g_ctx, exc);
        JS_FreeValue(g_ctx, invoke_fn);
        teardown_runtime();
        return FUSED_STATUS_ERROR;
    }
    JS_FreeValue(g_ctx, init_res);

    // Pass C-owned entry ID and input strings directly as arguments so globals can never steer dispatch.
    JSValue args[2];
    args[0] = JS_NewStringLen(g_ctx, safe_entry, entry_len);
    args[1] = JS_NewStringLen(g_ctx, safe_input, input_len);
    if (JS_IsException(args[0]) || JS_IsException(args[1])) {
        if (JS_IsException(args[0])) JS_FreeValue(g_ctx, JS_GetException(g_ctx));
        if (JS_IsException(args[1])) JS_FreeValue(g_ctx, JS_GetException(g_ctx));
        JS_FreeValue(g_ctx, args[0]);
        JS_FreeValue(g_ctx, args[1]);
        JS_FreeValue(g_ctx, invoke_fn);
        teardown_runtime();
        set_diagnostic_error("initialization", "failed to initialize invocation", NULL, NULL, 0);
        return FUSED_STATUS_ERROR;
    }
    g_root_promise = JS_Call(g_ctx, invoke_fn, JS_UNDEFINED, 2, args);
    JS_FreeValue(g_ctx, args[0]);
    JS_FreeValue(g_ctx, args[1]);
    JS_FreeValue(g_ctx, invoke_fn);
    // An invocation wrapper failure terminates and frees runtime memory before any host call can settle.
    if (JS_IsException(g_root_promise)) {
        JSValue exc = JS_GetException(g_ctx);
        capture_exception(g_ctx, exc, "execute");
        JS_FreeValue(g_ctx, exc);
        g_root_promise = JS_UNDEFINED;
        teardown_runtime();
        return FUSED_STATUS_ERROR;
    }
    int32_t status = drain_and_report();
    // Tear down QuickJS immediately on terminal errors instead of leaving state until fused_reset.
    if (status == FUSED_STATUS_ERROR) {
        teardown_runtime();
    }
    return status;
}

/* fused_settle resolves or rejects one or more host calls by ordinal and resumes the JS microtask queue. */
__attribute__((export_name("fused_settle")))
int32_t fused_settle(uint32_t replies_ptr, uint32_t replies_len) {
    set_result(NULL, 0);
    // Reject settle calls when no root promise is active.
    if (!g_ctx || JS_IsUndefined(g_root_promise)) {
        set_diagnostic_error("runtime", "capability runtime is not active", NULL, NULL, 0);
        return FUSED_STATUS_ERROR;
    }
    // Reject null non-empty buffers, oversized reply batches, and size_t wraps on len + 1.
    if ((!replies_ptr && replies_len > 0) || replies_len > FUSED_MAX_REPLIES_BYTES || (size_t)replies_len >= SIZE_MAX) {
        set_diagnostic_error("runtime", "invalid host reply batch", NULL, NULL, 0);
        return FUSED_STATUS_ERROR;
    }
    // QuickJS JS_ParseJSON requires a NUL-terminated buffer; copy into a bounded buffer.
    char *buf = (char *)malloc((size_t)replies_len + 1);
    if (!buf) {
        set_diagnostic_error("runtime", "out of memory", NULL, NULL, 0);
        return FUSED_STATUS_ERROR;
    }
    if (replies_len > 0) {
        memcpy(buf, (const void *)(uintptr_t)replies_ptr, replies_len);
    }
    buf[replies_len] = '\0';
    JSValue parsed = JS_ParseJSON(g_ctx, buf, replies_len, "<replies>");
    free(buf);
    // Host reply batches must decode to a JSON array before resolving pending promises.
    if (JS_IsException(parsed) || !JS_IsArray(parsed)) {
        if (JS_IsException(parsed)) {
            JS_FreeValue(g_ctx, JS_GetException(g_ctx));
        }
        JS_FreeValue(g_ctx, parsed);
        set_diagnostic_error("runtime", "invalid host reply batch", NULL, NULL, 0);
        return FUSED_STATUS_ERROR;
    }

    int64_t count = 0;
    JS_GetLength(g_ctx, parsed, &count);
    for (int64_t i = 0; i < count; i++) {
        JSValue item = JS_GetPropertyUint32(g_ctx, parsed, (uint32_t)i);
        // Clear pending QuickJS exceptions if indexed reply lookup fails.
        if (JS_IsException(item)) {
            JS_FreeValue(g_ctx, JS_GetException(g_ctx));
            continue;
        }
        // Skip non-object entries (such as null or primitives) before reading reply fields.
        if (!JS_IsObject(item)) {
            JS_FreeValue(g_ctx, item);
            continue;
        }
        int32_t ordinal = 0;
        JSValue ord_val = JS_GetPropertyStr(g_ctx, item, "ordinal");
        // Clear pending QuickJS exceptions if reading the ordinal property fails.
        if (JS_IsException(ord_val)) {
            JS_FreeValue(g_ctx, JS_GetException(g_ctx));
            JS_FreeValue(g_ctx, item);
            continue;
        }
        int ord_rc = JS_ToInt32(g_ctx, &ordinal, ord_val);
        JS_FreeValue(g_ctx, ord_val);
        // Clear pending QuickJS exceptions if ordinal conversion fails.
        if (ord_rc < 0) {
            JS_FreeValue(g_ctx, JS_GetException(g_ctx));
            JS_FreeValue(g_ctx, item);
            continue;
        }

        // Ignore out-of-range or duplicate ordinals so late replies cannot corrupt unrelated promises.
        if (ordinal < 1 || ordinal > FUSED_MAX_HOST_CALLS || !g_pending[ordinal].active) {
            JS_FreeValue(g_ctx, item);
            continue;
        }
        JSValue resolve_fn = g_pending[ordinal].resolve;
        JSValue reject_fn = g_pending[ordinal].reject;
        g_pending[ordinal].active = 0;
        g_pending[ordinal].resolve = JS_UNDEFINED;
        g_pending[ordinal].reject = JS_UNDEFINED;

        JSValue err_msg = JS_GetPropertyStr(g_ctx, item, "errorMessage");
        JSValue err_str = JS_GetPropertyStr(g_ctx, item, "error");
        JSValue val = JS_GetPropertyStr(g_ctx, item, "value");

        // Clear pending QuickJS exceptions from optional field reads so JS_Call never sees JS_EXCEPTION.
        if (JS_IsException(err_msg)) {
            JS_FreeValue(g_ctx, JS_GetException(g_ctx));
            err_msg = JS_UNDEFINED;
        }
        if (JS_IsException(err_str)) {
            JS_FreeValue(g_ctx, JS_GetException(g_ctx));
            err_str = JS_UNDEFINED;
        }
        if (JS_IsException(val)) {
            JS_FreeValue(g_ctx, JS_GetException(g_ctx));
            val = JS_UNDEFINED;
        }

        // Typed operation failures reject with a real Error instance; legacy errors reject with a string.
        const char *op_msg = JS_IsString(err_msg) ? JS_ToCString(g_ctx, err_msg) : NULL;
        // Clear pending QuickJS exception if string conversion fails (e.g., OOM).
        if (JS_IsString(err_msg) && !op_msg) {
            JS_FreeValue(g_ctx, JS_GetException(g_ctx));
        }
        const char *plain_err = JS_IsString(err_str) ? JS_ToCString(g_ctx, err_str) : NULL;
        // Clear pending QuickJS exception if string conversion fails (e.g., OOM).
        if (JS_IsString(err_str) && !plain_err) {
            JS_FreeValue(g_ctx, JS_GetException(g_ctx));
        }

        if (op_msg && op_msg[0] != '\0') {
            JSValue err_obj = JS_NewError(g_ctx);
            JS_SetPropertyStr(g_ctx, err_obj, "message", JS_NewString(g_ctx, op_msg));
            JSValue ret = JS_Call(g_ctx, reject_fn, JS_UNDEFINED, 1, &err_obj);
            JS_FreeValue(g_ctx, ret);
            JS_FreeValue(g_ctx, err_obj);
        } else if (plain_err && plain_err[0] != '\0') {
            JSValue ret = JS_Call(g_ctx, reject_fn, JS_UNDEFINED, 1, &err_str);
            JS_FreeValue(g_ctx, ret);
        } else {
            JSValue ret = JS_Call(g_ctx, resolve_fn, JS_UNDEFINED, 1, &val);
            JS_FreeValue(g_ctx, ret);
        }

        if (op_msg) JS_FreeCString(g_ctx, op_msg);
        if (plain_err) JS_FreeCString(g_ctx, plain_err);
        JS_FreeValue(g_ctx, err_msg);
        JS_FreeValue(g_ctx, err_str);
        JS_FreeValue(g_ctx, val);
        JS_FreeValue(g_ctx, resolve_fn);
        JS_FreeValue(g_ctx, reject_fn);
        JS_FreeValue(g_ctx, item);
    }

    JS_FreeValue(g_ctx, parsed);
    int32_t status = drain_and_report();
    // Tear down QuickJS immediately on terminal errors instead of leaving state until fused_reset.
    if (status == FUSED_STATUS_ERROR) {
        teardown_runtime();
    }
    return status;
}
