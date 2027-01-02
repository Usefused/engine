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
#define FUSED_MAX_INPUT_BYTES (1u << 20)
#define FUSED_MAX_DATA_BYTES (512u << 10)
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

/* Invocation wrapper matching capabilityInvocationProgram in script.go. */
static const char FUSED_INVOCATION_JS[] =
    "(async () => {\n"
    "  const app = globalThis.FusedUnifiedApp;\n"
    "  if (!app || !app.input || !app.output || typeof app.execute !== \"function\") {\n"
    "    throw new Error(\"capability unavailable\");\n"
    "  }\n"
    "  globalThis.__fusedExecutionPhase = \"input_validation\";\n"
    "  globalThis.__fusedExecutionPhaseTiming(\"input_validation\");\n"
    "  const input = app.input.parse(JSON.parse(fusedInputJSON));\n"
    "  globalThis.__fusedExecutionPhase = \"execute\";\n"
    "  globalThis.__fusedExecutionPhaseTiming(\"execute\");\n"
    "  const output = await app.execute({ input });\n"
    "  globalThis.__fusedExecutionPhase = \"output_validation\";\n"
    "  globalThis.__fusedExecutionPhaseTiming(\"output_validation\");\n"
    "  globalThis.__fusedRawOutput = JSON.stringify(output);\n"
    "  return JSON.stringify(app.output.parse(output));\n"
    "})()";

/* Multi-entry v1 Capability App invocation wrapper delegating Zod validation and dispatch to FusedCapabilityApp.invoke. */
static const char FUSED_CAPABILITY_INVOCATION_JS[] =
    "(async () => {\n"
    "  const app = globalThis.FusedCapabilityApp;\n"
    "  if (!app || app.kind !== \"capability_app\" || typeof app.invoke !== \"function\") {\n"
    "    throw new Error(\"capability unavailable\");\n"
    "  }\n"
    "  const out = await app.invoke(fusedEntryName, fusedInputJSON);\n"
    "  if (typeof out !== \"string\") {\n"
    "    throw new Error(\"capability output is invalid\");\n"
    "  }\n"
    "  return out;\n"
    "})()";

/* Side-effect-free v1 Capability App declaration inspector verifying FusedCapabilityApp and serialized FusedExecutionManifest. */
static const char FUSED_CAPABILITY_INSPECT_JS[] =
    "(() => {\n"
    "  const app = globalThis.FusedCapabilityApp;\n"
    "  if (!app || app.kind !== \"capability_app\" || typeof app.invoke !== \"function\") {\n"
    "    throw new Error(\"capability app declaration is invalid\");\n"
    "  }\n"
    "  const raw = JSON.stringify(globalThis.FusedExecutionManifest);\n"
    "  if (typeof raw !== \"string\" || raw.length === 0) {\n"
    "    throw new Error(\"capability manifest is unavailable\");\n"
    "  }\n"
    "  if (app.entryNames !== undefined) {\n"
    "    const parsed = JSON.parse(raw);\n"
    "    if (\n"
    "      !Array.isArray(app.entryNames) ||\n"
    "      !parsed ||\n"
    "      typeof parsed !== \"object\" ||\n"
    "      Array.isArray(parsed) ||\n"
    "      !parsed.entries ||\n"
    "      typeof parsed.entries !== \"object\" ||\n"
    "      Array.isArray(parsed.entries)\n"
    "    ) {\n"
    "      throw new Error(\"capability app declaration is invalid\");\n"
    "    }\n"
    "    const runtimeEntries = [...app.entryNames].sort();\n"
    "    const manifestEntries = Object.keys(parsed.entries).sort();\n"
    "    if (runtimeEntries.length !== manifestEntries.length || runtimeEntries.some((k, i) => k !== manifestEntries[i])) {\n"
    "      throw new Error(\"capability app entries do not match manifest\");\n"
    "    }\n"
    "  }\n"
    "  return raw;\n"
    "})()";

/* buf_reserve ensures dynamic C output buffers can append without overflowing. */
static int buf_reserve(byte_buf_t *b, size_t extra) {
    size_t need = b->len + extra + 1;
    // Grow geometrically so diagnostic and batch serialization stay linear time.
    if (need <= b->cap) {
        return 1;
    }
    size_t next = b->cap ? b->cap * 2 : 256;
    while (next < need) {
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
    // Cap retained diagnostic fields at 64 KiB to match BoundDiagnostic in Go.
    if (msg_len > FUSED_MAX_DIAGNOSTIC_BYTES) {
        msg_len = FUSED_MAX_DIAGNOSTIC_BYTES;
        truncated = 1;
    }
    size_t stack_len = stack ? strlen(stack) : 0;
    if (stack_len > FUSED_MAX_DIAGNOSTIC_BYTES) {
        stack_len = FUSED_MAX_DIAGNOSTIC_BYTES;
        truncated = 1;
    }
    size_t resp_len = resp ? strlen(resp) : 0;
    if (resp_len > FUSED_MAX_DIAGNOSTIC_BYTES) {
        resp_len = FUSED_MAX_DIAGNOSTIC_BYTES;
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
    // Clear deterministic RNG state so no prior seed lingers across pooled WASM instances.
    g_rng_state = 0;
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
    if (len > FUSED_MAX_DIAGNOSTIC_BYTES) {
        len = FUSED_MAX_DIAGNOSTIC_BYTES;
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

/* set_prop_checked verifies JS value construction and property assignment so OOM failures fail closed cleanly. */
static int set_prop_checked(JSContext *ctx, JSValueConst obj, const char *name, JSValue val) {
    // Value constructors return JS_EXCEPTION on OOM; clear it before returning failure.
    if (JS_IsException(val)) {
        JS_FreeValue(ctx, JS_GetException(ctx));
        return 0;
    }
    // JS_SetPropertyStr consumes val on both success and failure; clear any exception on negative return.
    if (JS_SetPropertyStr(ctx, obj, name, val) < 0) {
        JS_FreeValue(ctx, JS_GetException(ctx));
        return 0;
    }
    return 1;
}

/* install_base_globals binds deterministic Math.random, input JSON, optional entry name, and phase timing without __fusedHost. */
static int install_base_globals(
    JSContext *ctx,
    const char *entry,
    uint32_t entry_len,
    const char *input,
    uint32_t input_len
) {
    JSValue global = JS_GetGlobalObject(ctx);
    // Reject corrupted or OOM global object handles immediately.
    if (JS_IsException(global)) {
        JS_FreeValue(ctx, JS_GetException(ctx));
        return 0;
    }

    JSValue math_obj = JS_GetPropertyStr(ctx, global, "Math");
    // Check property lookup exceptions before overwriting Math.random.
    if (JS_IsException(math_obj)) {
        JS_FreeValue(ctx, JS_GetException(ctx));
        JS_FreeValue(ctx, global);
        return 0;
    }
    // Replace Math.random with Engine's SplitMix64 stream when the standard Math object is present.
    if (JS_IsObject(math_obj)) {
        if (!set_prop_checked(ctx, math_obj, "random", JS_NewCFunction(ctx, js_deterministic_random, "random", 0))) {
            JS_FreeValue(ctx, math_obj);
            JS_FreeValue(ctx, global);
            return 0;
        }
    }
    JS_FreeValue(ctx, math_obj);

    // Expose serialized JSON input text cleanly under strict OOM checking.
    if (!set_prop_checked(ctx, global, "fusedInputJSON", JS_NewStringLen(ctx, input ? input : "", input_len))) {
        JS_FreeValue(ctx, global);
        return 0;
    }
    // Expose the requested entry key only on multi-entry capability invocations.
    if (entry && entry_len > 0) {
        if (!set_prop_checked(ctx, global, "fusedEntryName", JS_NewStringLen(ctx, entry, entry_len))) {
            JS_FreeValue(ctx, global);
            return 0;
        }
    }
    // Bind Engine's stage-timing hook so validation and execution phases record accurately.
    if (!set_prop_checked(ctx, global, "__fusedExecutionPhaseTiming", JS_NewCFunction(ctx, js_phase_timing, "__fusedExecutionPhaseTiming", 1))) {
        JS_FreeValue(ctx, global);
        return 0;
    }

    JS_FreeValue(ctx, global);
    return 1;
}

/* install_host_bridge binds __fusedHost (fetch, dbGet, dbSet) with strict OOM/exception checking. */
static int install_host_bridge(JSContext *ctx) {
    JSValue global = JS_GetGlobalObject(ctx);
    // Bail out cleanly if fetching globalThis hits OOM.
    if (JS_IsException(global)) {
        JS_FreeValue(ctx, JS_GetException(ctx));
        return 0;
    }
    JSValue bridge = JS_NewObject(ctx);
    // Bail out cleanly if allocating the bridge object hits OOM.
    if (JS_IsException(bridge)) {
        JS_FreeValue(ctx, JS_GetException(ctx));
        JS_FreeValue(ctx, global);
        return 0;
    }
    // Attach all three host bridge callbacks before publishing __fusedHost onto globalThis.
    if (!set_prop_checked(ctx, bridge, "fetch", JS_NewCFunction(ctx, js_host_fetch, "fetch", 1))
        || !set_prop_checked(ctx, bridge, "dbGet", JS_NewCFunction(ctx, js_host_db_get, "dbGet", 0))
        || !set_prop_checked(ctx, bridge, "dbSet", JS_NewCFunction(ctx, js_host_db_set, "dbSet", 1))) {
        JS_FreeValue(ctx, bridge);
        JS_FreeValue(ctx, global);
        return 0;
    }
    // Publishing consumes bridge; abort cleanly if assigning __fusedHost fails.
    if (!set_prop_checked(ctx, global, "__fusedHost", bridge)) {
        JS_FreeValue(ctx, global);
        return 0;
    }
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

    // Always yield queued host calls to Go BEFORE checking promise settlement so unawaited forbidden calls cannot hide behind fulfillment or rejection.
    if (g_queue_len > 0) {
        if (!serialize_queued_calls()) {
            return FUSED_STATUS_ERROR;
        }
        return FUSED_STATUS_YIELD;
    }

    JSPromiseStateEnum state = JS_PromiseState(g_ctx, g_root_promise);
    // Fulfilled root promise carries the Zod-validated JSON string output.
    if (state == JS_PROMISE_FULFILLED) {
        JSValue res = JS_PromiseResult(g_ctx, g_root_promise);
        size_t len = 0;
        const char *str = JS_ToCStringLen(g_ctx, &len, res);
        // Clear pending string-conversion exceptions cleanly on OOM or hostile values.
        if (!str) {
            JS_FreeValue(g_ctx, JS_GetException(g_ctx));
            JS_FreeValue(g_ctx, res);
            set_diagnostic_error("output_validation", "capability output is invalid", NULL, NULL, 0);
            return FUSED_STATUS_ERROR;
        }
        // Bound output bytes inside WASM before copying into the shared result buffer.
        if (len == 0 || len > FUSED_MAX_INPUT_BYTES) {
            JS_FreeCString(g_ctx, str);
            JS_FreeValue(g_ctx, res);
            set_diagnostic_error("output_validation", "capability output is invalid", NULL, NULL, 0);
            return FUSED_STATUS_ERROR;
        }
        set_result((const uint8_t *)str, (uint32_t)len);
        JS_FreeCString(g_ctx, str);
        JS_FreeValue(g_ctx, res);
        // Fail closed if copying the output string hit C heap OOM.
        if (!g_result_buf || g_result_len != (uint32_t)len) {
            set_diagnostic_error("output_validation", "out of memory", NULL, NULL, 0);
            return FUSED_STATUS_ERROR;
        }
        return FUSED_STATUS_DONE;
    }
    // Rejected root promise extracts private diagnostics safely without leaking Go objects.
    if (state == JS_PROMISE_REJECTED) {
        JSValue reason = JS_PromiseResult(g_ctx, g_root_promise);
        capture_exception(g_ctx, reason, "execute");
        JS_FreeValue(g_ctx, reason);
        return FUSED_STATUS_ERROR;
    }
    // Root promise is still pending with no newly queued calls; Go waits for an in-flight reply.
    return FUSED_STATUS_WAIT;
}

/* new_bounded_js_runtime_with_limit constructs a QuickJS runtime with strict memory, GC, and call-stack caps. */
static JSRuntime *new_bounded_js_runtime_with_limit(size_t memory_limit) {
    JSRuntime *rt = JS_NewRuntime();
    // Bail out cleanly when linear memory cannot allocate a fresh JS runtime.
    if (!rt) {
        return NULL;
    }
    // Clamp caller-provided memory limits to Engine's hard ceiling; zero uses the default limit.
    if (memory_limit == 0 || memory_limit > FUSED_JS_MEMORY_LIMIT) {
        memory_limit = FUSED_JS_MEMORY_LIMIT;
    }
    JS_SetMemoryLimit(rt, memory_limit);
    // Keep GC threshold below half the memory ceiling so narrower limits reclaim garbage before hitting OOM.
    size_t gc_threshold = FUSED_JS_GC_THRESHOLD;
    if (gc_threshold > memory_limit / 2) {
        gc_threshold = memory_limit / 2;
    }
    JS_SetGCThreshold(rt, gc_threshold);
    JS_SetMaxStackSize(rt, FUSED_JS_STACK_LIMIT);
    return rt;
}

/* new_bounded_js_runtime constructs a QuickJS runtime with Engine's default memory, GC, and call-stack caps. */
static JSRuntime *new_bounded_js_runtime(void) {
    return new_bounded_js_runtime_with_limit(FUSED_JS_MEMORY_LIMIT);
}

/* fused_alloc allocates a guest buffer so the Go host can copy inputs into linear memory. */
__attribute__((export_name("fused_alloc")))
uint32_t fused_alloc(uint32_t size) {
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
    // Reject empty bundles before allocating a JS runtime.
    if (!src_ptr || src_len == 0) {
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

/* inspect_bytecode_with_js evaluates compiled bytecode without a host bridge and runs the supplied manifest reader. */
static int32_t inspect_bytecode_with_js(uint32_t bc_ptr, uint32_t bc_len, const char *inspect_js, size_t inspect_len) {
    teardown_runtime();
    set_result(NULL, 0);
    // Reject empty or null bytecode buffers before allocating a QuickJS runtime.
    if (!bc_ptr || bc_len == 0) {
        set_diagnostic_error("initialization", "capability bundle is invalid", NULL, NULL, 0);
        return FUSED_STATUS_ERROR;
    }
    JSRuntime *rt = new_bounded_js_runtime();
    JSContext *ctx = rt ? JS_NewContext(rt) : NULL;
    // Fail cleanly when runtime or context allocation hits memory bounds.
    if (!ctx) {
        if (rt) JS_FreeRuntime(rt);
        set_diagnostic_error("initialization", "failed to initialize runtime", NULL, NULL, 0);
        return FUSED_STATUS_ERROR;
    }
    JSValue fn = JS_ReadObject(ctx, (const uint8_t *)(uintptr_t)bc_ptr, bc_len, JS_READ_OBJ_BYTECODE);
    // Reject corrupted or incompatible bytecode before top-level evaluation.
    if (JS_IsException(fn)) {
        JSValue exc = JS_GetException(ctx);
        capture_exception(ctx, exc, "initialization");
        JS_FreeValue(ctx, exc);
        JS_FreeContext(ctx);
        JS_FreeRuntime(rt);
        return FUSED_STATUS_ERROR;
    }
    JSValue eval_res = JS_EvalFunction(ctx, fn);
    // Top-level registration exceptions must abort manifest inspection immediately.
    if (JS_IsException(eval_res)) {
        JSValue exc = JS_GetException(ctx);
        capture_exception(ctx, exc, "initialization");
        JS_FreeValue(ctx, exc);
        JS_FreeContext(ctx);
        JS_FreeRuntime(rt);
        return FUSED_STATUS_ERROR;
    }
    JS_FreeValue(ctx, eval_res);

    JSValue manifest = JS_Eval(ctx, inspect_js, inspect_len, "fused-inspect.js", JS_EVAL_TYPE_GLOBAL);
    // Reject missing declarations or throwing manifest getters during side-effect-free inspection.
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
    // Non-string or OOM manifest conversions must clear the pending exception before tearing down the context.
    if (!out_str) {
        JS_FreeValue(ctx, JS_GetException(ctx));
        JS_FreeValue(ctx, manifest);
        JS_FreeContext(ctx);
        JS_FreeRuntime(rt);
        set_diagnostic_error("initialization", "capability manifest is invalid", NULL, NULL, 0);
        return FUSED_STATUS_ERROR;
    }
    // Enforce manifest size ceiling inside WASM before copying into the shared result buffer.
    if (out_len == 0 || out_len > FUSED_MAX_INPUT_BYTES) {
        JS_FreeCString(ctx, out_str);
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
    // Fail closed if copying the manifest out of JS memory hit C heap OOM.
    if (!g_result_buf || g_result_len != (uint32_t)out_len) {
        set_diagnostic_error("initialization", "out of memory", NULL, NULL, 0);
        return FUSED_STATUS_ERROR;
    }
    return FUSED_STATUS_DONE;
}

/* fused_inspect evaluates compiled bytecode with no host bridge and returns the published JSON manifest. */
__attribute__((export_name("fused_inspect")))
int32_t fused_inspect(uint32_t bc_ptr, uint32_t bc_len) {
    static const char inspect_js[] =
        "(() => {\n"
        "  const app = globalThis.FusedUnifiedApp;\n"
        "  if (!app || typeof app.input?.parse !== \"function\" || typeof app.output?.parse !== \"function\" || typeof app.execute !== \"function\") {\n"
        "    throw new Error(\"unified app declaration is invalid\");\n"
        "  }\n"
        "  const raw = JSON.stringify(globalThis.FusedExecutionManifest);\n"
        "  if (typeof raw !== \"string\" || raw.length === 0) {\n"
        "    throw new Error(\"capability manifest is unavailable\");\n"
        "  }\n"
        "  return raw;\n"
        "})()";
    return inspect_bytecode_with_js(bc_ptr, bc_len, inspect_js, sizeof(inspect_js) - 1);
}

/* fused_inspect_capability evaluates compiled v1 Capability App bytecode with no host bridge and returns its manifest. */
__attribute__((export_name("fused_inspect_capability")))
int32_t fused_inspect_capability(uint32_t bc_ptr, uint32_t bc_len) {
    return inspect_bytecode_with_js(bc_ptr, bc_len, FUSED_CAPABILITY_INSPECT_JS, sizeof(FUSED_CAPABILITY_INSPECT_JS) - 1);
}

/* start_bytecode_invocation initializes a fresh JS realm from cached bytecode and starts an invocation script. */
static int32_t start_bytecode_invocation(
    uint32_t bc_ptr,
    uint32_t bc_len,
    uint32_t entry_ptr,
    uint32_t entry_len,
    uint32_t input_ptr,
    uint32_t input_len,
    uint64_t random_seed,
    uint32_t max_memory_bytes,
    int defer_host_bridge,
    const char *invoke_js,
    size_t invoke_len
) {
    teardown_runtime();
    set_result(NULL, 0);
    // Validate guest pointers and buffer ceilings before allocating or dereferencing any memory.
    if (!bc_ptr || bc_len == 0
        || (input_len > 0 && !input_ptr) || input_len > FUSED_MAX_INPUT_BYTES
        || (entry_len > 0 && !entry_ptr) || entry_len > 256u) {
        set_diagnostic_error("initialization", "capability invocation is invalid", NULL, NULL, 0);
        return FUSED_STATUS_ERROR;
    }
    g_rng_state = random_seed;

    g_rt = new_bounded_js_runtime_with_limit((size_t)max_memory_bytes);
    g_ctx = g_rt ? JS_NewContext(g_rt) : NULL;
    // Fail cleanly if runtime or JS context creation hits memory caps.
    if (!g_ctx) {
        teardown_runtime();
        set_diagnostic_error("initialization", "failed to initialize runtime", NULL, NULL, 0);
        return FUSED_STATUS_ERROR;
    }
    // Bind deterministic globals and serialized input under strict OOM/exception checks.
    if (!install_base_globals(
            g_ctx,
            entry_len > 0 ? (const char *)(uintptr_t)entry_ptr : NULL,
            entry_len,
            input_len > 0 ? (const char *)(uintptr_t)input_ptr : "",
            input_len)) {
        teardown_runtime();
        set_diagnostic_error("initialization", "failed to initialize runtime", NULL, NULL, 0);
        return FUSED_STATUS_ERROR;
    }
    // Legacy unified apps expect __fusedHost before module evaluation; capability apps defer it until after init.
    if (!defer_host_bridge && !install_host_bridge(g_ctx)) {
        teardown_runtime();
        set_diagnostic_error("initialization", "failed to initialize runtime", NULL, NULL, 0);
        return FUSED_STATUS_ERROR;
    }

    host_phase_timing("initialization", 14);
    JSValue fn = JS_ReadObject(g_ctx, (const uint8_t *)(uintptr_t)bc_ptr, bc_len, JS_READ_OBJ_BYTECODE);
    // Reject corrupted bytecode before executing module registration code.
    if (JS_IsException(fn)) {
        JSValue exc = JS_GetException(g_ctx);
        capture_exception(g_ctx, exc, "initialization");
        JS_FreeValue(g_ctx, exc);
        return FUSED_STATUS_ERROR;
    }
    JSValue init_res = JS_EvalFunction(g_ctx, fn);
    // Capture initialization failures before any entry invocation or host call can run.
    if (JS_IsException(init_res)) {
        JSValue exc = JS_GetException(g_ctx);
        capture_exception(g_ctx, exc, "initialization");
        JS_FreeValue(g_ctx, exc);
        return FUSED_STATUS_ERROR;
    }
    JS_FreeValue(g_ctx, init_res);

    // For v1 Capability Apps, expose __fusedHost only after side-effect-free module initialization completes.
    if (defer_host_bridge && !install_host_bridge(g_ctx)) {
        teardown_runtime();
        set_diagnostic_error("initialization", "failed to initialize runtime", NULL, NULL, 0);
        return FUSED_STATUS_ERROR;
    }

    g_root_promise = JS_Eval(g_ctx, invoke_js, invoke_len, "fused-invocation.js", JS_EVAL_TYPE_GLOBAL);
    // An invocation wrapper failure terminates before any host call can settle.
    if (JS_IsException(g_root_promise)) {
        JSValue exc = JS_GetException(g_ctx);
        capture_exception(g_ctx, exc, "execute");
        JS_FreeValue(g_ctx, exc);
        g_root_promise = JS_UNDEFINED;
        return FUSED_STATUS_ERROR;
    }
    return drain_and_report();
}

/* fused_start initializes a fresh JS realm from cached bytecode and starts the authored invocation. */
__attribute__((export_name("fused_start")))
int32_t fused_start(uint32_t bc_ptr, uint32_t bc_len, uint32_t input_ptr, uint32_t input_len, uint64_t random_seed) {
    return start_bytecode_invocation(
        bc_ptr,
        bc_len,
        0,
        0,
        input_ptr,
        input_len,
        random_seed,
        FUSED_JS_MEMORY_LIMIT,
        0,
        FUSED_INVOCATION_JS,
        sizeof(FUSED_INVOCATION_JS) - 1
    );
}

/* fused_start_entry initializes a fresh JS realm from cached bytecode and invokes one named v1 Capability App entry. */
__attribute__((export_name("fused_start_entry")))
int32_t fused_start_entry(
    uint32_t bc_ptr,
    uint32_t bc_len,
    uint32_t entry_ptr,
    uint32_t entry_len,
    uint32_t input_ptr,
    uint32_t input_len,
    uint64_t random_seed,
    uint32_t max_memory_bytes
) {
    // Reject missing bytecode, entry names, or empty/oversized input JSON before allocating a JS runtime.
    if (!bc_ptr || bc_len == 0
        || !entry_ptr || entry_len == 0 || entry_len > 256u
        || !input_ptr || input_len == 0 || input_len > FUSED_MAX_INPUT_BYTES) {
        teardown_runtime();
        set_diagnostic_error("initialization", "capability invocation is invalid", NULL, NULL, 0);
        return FUSED_STATUS_ERROR;
    }
    return start_bytecode_invocation(
        bc_ptr,
        bc_len,
        entry_ptr,
        entry_len,
        input_ptr,
        input_len,
        random_seed,
        max_memory_bytes,
        1,
        FUSED_CAPABILITY_INVOCATION_JS,
        sizeof(FUSED_CAPABILITY_INVOCATION_JS) - 1
    );
}

/* fused_settle resolves or rejects one or more host calls by ordinal and resumes the JS microtask queue. */
__attribute__((export_name("fused_settle")))
int32_t fused_settle(uint32_t replies_ptr, uint32_t replies_len) {
    set_result(NULL, 0);
    if (!g_ctx || JS_IsUndefined(g_root_promise)) {
        set_diagnostic_error("runtime", "capability runtime is not active", NULL, NULL, 0);
        return FUSED_STATUS_ERROR;
    }
    // QuickJS JS_ParseJSON requires a NUL-terminated buffer; copy into a bounded buffer.
    char *buf = (char *)malloc((size_t)replies_len + 1);
    if (!buf) {
        set_diagnostic_error("runtime", "out of memory", NULL, NULL, 0);
        return FUSED_STATUS_ERROR;
    }
    memcpy(buf, (const void *)(uintptr_t)replies_ptr, replies_len);
    buf[replies_len] = '\0';
    JSValue parsed = JS_ParseJSON(g_ctx, buf, replies_len, "<replies>");
    free(buf);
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
        int32_t ordinal = 0;
        JSValue ord_val = JS_GetPropertyStr(g_ctx, item, "ordinal");
        JS_ToInt32(g_ctx, &ordinal, ord_val);
        JS_FreeValue(g_ctx, ord_val);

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

        // Typed operation failures reject with a real Error instance; legacy errors reject with a string.
        const char *op_msg = JS_IsString(err_msg) ? JS_ToCString(g_ctx, err_msg) : NULL;
        const char *plain_err = JS_IsString(err_str) ? JS_ToCString(g_ctx, err_str) : NULL;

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
    return drain_and_report();
}
