import type { IntegrationObject } from "~/lib/api";
import {
  detectEndpointOperationSurface,
  formatSurfaceOperationCallId,
} from "./mcp-catalog.ts";

interface CodeExampleSchema {
  type?: string;
  format?: string;
  properties?: Record<string, CodeExampleSchema>;
  required?: string[];
  items?: CodeExampleSchema;
}

/** Normalizes a service slug, canonical ref, or display name into a flat-catalog target identifier. */
export function catalogServiceTarget(serviceRef: string): string {
  const trimmed = serviceRef.trim();
  // Preserve provider-scoped canonical refs (e.g. "@acme/billing") directly.
  if (trimmed.startsWith("@") && /^@[a-z0-9][a-z0-9_-]*\/[a-z0-9][a-z0-9._-]*$/i.test(trimmed)) {
    return trimmed.toLowerCase();
  }
  const slug = trimmed
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "-")
    .replace(/^-+|-+$/g, "");
  return slug || "service";
}

/** Builds the canonical Fused v1 flat-catalog operation or event identifier (`<service>[/mcp|/a2a]:<operation>`). */
export function catalogOperationRef(serviceRef: string, endpoint: IntegrationObject): string {
  const target = catalogServiceTarget(serviceRef);
  // Inbound webhook events always subscribe on the base service namespace; operations carry any detected surface.
  const surface = endpoint.isWebhook ? "" : detectEndpointOperationSurface(endpoint);
  return formatSurfaceOperationCallId(target, surface, endpoint.name);
}

/** Returns a harmless typed placeholder without reading examples that may contain provider or customer data. */
function schemaExampleValue(schema?: CodeExampleSchema): string {
  // Prefer concrete container placeholders for array and nested-object shapes.
  if (schema?.items) return "[]";
  if (schema?.properties) return "{}";
  const examples: Record<string, string> = {
    integer: "123",
    number: "123",
    boolean: "true",
    array: "[]",
    object: "{}",
  };
  return examples[schema?.type ?? ""] ?? '"string"';
}

interface ExampleField {
  name: string;
  value: string;
  optional: boolean;
}

/** Collects declared parameter fields bounded to eight entries for compact example readability. */
function parameterFields(endpoint: IntegrationObject): { fields: ExampleField[]; omitted: number } {
  const all = (endpoint.parameters ?? []).map((parameter) => ({
    name: parameter.name,
    value: schemaExampleValue({ type: parameter.type }),
    optional: !parameter.required,
  }));
  return { fields: all.slice(0, 8), omitted: Math.max(0, all.length - 8) };
}

/** Collects required request-body fields bounded to eight entries without inventing unprojected schemas. */
function bodyFields(requestSchema?: CodeExampleSchema): { fields: ExampleField[]; omitted: number } {
  const required = new Set(requestSchema?.required ?? []);
  const all = Object.entries(requestSchema?.properties ?? {})
    .filter(([name]) => required.has(name))
    .map(([name, schema]) => ({ name, value: schemaExampleValue(schema), optional: false }));
  return { fields: all.slice(0, 8), omitted: Math.max(0, all.length - 8) };
}

/** Reports whether the request contract declares a body without an expanded object property map. */
function hasUnprojectedBody(endpoint: IntegrationObject, requestSchema?: CodeExampleSchema): boolean {
  const declared = Boolean(endpoint.request_content?.representations?.length);
  return declared && !requestSchema?.properties;
}

/** Formats one object property line with optional inline annotation at the requested indentation. */
function renderFieldLine(field: ExampleField, indent: string): string {
  // Mark optional inputs explicitly so callers know which parameters can be omitted.
  const suffix = field.optional ? " // optional" : "";
  return `${indent}${JSON.stringify(field.name)}: ${field.value},${suffix}`;
}

/** Builds the `body:` property block matching Fused v1 `fused.call` payload conventions. */
function renderBodyLines(endpoint: IntegrationObject, requestSchema?: CodeExampleSchema): string[] {
  // Render scalar and array root payloads directly under `body`.
  if (requestSchema && !requestSchema.properties && requestSchema.type && requestSchema.type !== "object") {
    return [`  body: ${schemaExampleValue(requestSchema)},`];
  }
  const { fields, omitted } = bodyFields(requestSchema);
  // Render structured object bodies with their required fields indented inside `body: { ... }`.
  if (fields.length > 0) {
    const inner = fields.map((field) => renderFieldLine(field, "    "));
    if (omitted > 0) inner.push(`    // ${omitted} more required ${omitted === 1 ? "field" : "fields"}`);
    return ["  body: {", ...inner, "  },"];
  }
  // Keep unresolved declared request bodies honest without fabricating field names.
  if (hasUnprojectedBody(endpoint, requestSchema)) {
    return ["  body: {", "    // Add request body fields from the synced catalog types.", "  },"];
  }
  return [];
}

/** Renders the Fused v1 durable event-stream subscription snippet for inbound webhook events. */
function runtimeEventStreamExample(serviceRef: string, endpoint: IntegrationObject): string {
  const eventRef = catalogOperationRef(serviceRef, endpoint);
  return `for await (const event of fused.events.subscribe({
  events: [${JSON.stringify(eventRef)}],
})) {
  // Process event.payload here; it is received, not sent.
  await event.ack();
}`;
}

/** Renders a Fused v1 `@fused/runtime` flat-catalog call or event-stream subscription example. */
export function runtimeCallExample(
  serviceRef: string,
  endpoint: IntegrationObject,
  requestSchema?: CodeExampleSchema
): string {
  // Inbound webhook events are received over the event stream rather than invoked via fused.call.
  if (endpoint.isWebhook) return runtimeEventStreamExample(serviceRef, endpoint);

  const opRef = catalogOperationRef(serviceRef, endpoint);
  const { fields, omitted } = parameterFields(endpoint);
  const lines = fields.map((field) => renderFieldLine(field, "  "));
  // Note omitted parameters honestly when an operation defines more than eight parameters.
  if (omitted > 0) {
    lines.push(`  // ${omitted} more ${omitted === 1 ? "parameter" : "parameters"}`);
  }
  lines.push(...renderBodyLines(endpoint, requestSchema));

  // Keep zero-argument operations concise on one line.
  if (lines.length === 0) {
    return `const result = await fused.call(${JSON.stringify(opRef)}, {});`;
  }
  return `const result = await fused.call(${JSON.stringify(opRef)}, {\n${lines.join("\n")}\n});`;
}
