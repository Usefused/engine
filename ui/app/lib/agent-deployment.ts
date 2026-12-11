import { parseAgentCard, type AgentCardDraft } from "./agent-card-draft.ts";

type Document = Record<string, unknown>;
export type AgentConnection = {
  endpoints: string[];
  requiresSecret: boolean;
  error: string;
};

/** Treat only plain document-shaped values as protocol declarations. */
function object(value: unknown): Document {
  // Scalars and arrays cannot supply named A2A security or interface properties.
  return value && typeof value === "object" && !Array.isArray(value)
    ? (value as Document)
    : {};
}

/** Match the gateway's finite transport contract before validating a declared destination. */
function supportedInterface(item: Document): boolean {
  return (
    item.protocolBinding === "HTTP+JSON" &&
    item.protocolVersion === "1.0" &&
    !item.tenant
  );
}

/** Mirror the gateway's supported interface restrictions without allowing an arbitrary typed destination. */
function endpoint(value: unknown): string {
  const item = object(value);
  // This gateway supports non-tenant HTTP+JSON A2A 1.0 interfaces only.
  if (!supportedInterface(item) || typeof item.url !== "string") return "";
  try {
    const url = new URL(item.url);
    const local = ["localhost", "127.0.0.1", "[::1]"].includes(url.hostname);
    // Embedded credentials, queries, and fragments must not change the reviewed route.
    if (
      !url.hostname ||
      [url.username, url.password, url.search, url.hash].some(Boolean) ||
      (url.protocol !== "https:" && !(url.protocol === "http:" && local))
    )
      return "";
    return item.url.replace(/\/+$/, "");
  } catch {
    return "";
  }
}

/** Recognize only the bearer alternative that the Engine can fulfill using a stored origin credential. */
function bearerAlternative(requirement: unknown, schemes: Document): boolean {
  const alternatives = object(object(requirement).schemes);
  const names = Object.keys(alternatives);
  // Combined authentication schemes cannot be fulfilled by a single bearer secret.
  if (names.length !== 1) return false;
  const scopes = object(alternatives[names[0]]).list;
  const scheme = object(schemes[names[0]]);
  const http = object(scheme.httpAuthSecurityScheme);
  // An omitted list is decoded as empty by the gateway; populated scopes are unsupported.
  const noScopes =
    scopes === undefined || (Array.isArray(scopes) && scopes.length === 0);
  return (
    noScopes &&
    Object.keys(scheme).length === 1 &&
    typeof http.scheme === "string" &&
    http.scheme.toLowerCase() === "bearer"
  );
}

/** Derive connection choices from the visible JSON/YAML draft rather than asking users to retype them. */
export function agentConnection(draft: AgentCardDraft): AgentConnection {
  let card: Document;
  try {
    card = parseAgentCard(draft);
  } catch {
    return {
      endpoints: [],
      requiresSecret: false,
      error: "Attach or enter a valid Agent Card to configure its connection.",
    };
  }
  // Missing interface lists cannot fall back to legacy URLs outside the gateway's supported contract.
  const interfaces = Array.isArray(card.supportedInterfaces)
    ? card.supportedInterfaces
    : [];
  const endpoints = [...new Set(interfaces.map(endpoint).filter(Boolean))];
  // An absent security requirement permits an optional administrator-supplied bearer credential.
  const requirements = Array.isArray(card.securityRequirements)
    ? card.securityRequirements
    : [];
  const anonymous =
    requirements.length === 0 ||
    requirements.some(
      /** Only an explicitly empty schemes object declares anonymous access. */ (
        item
      ) => {
        const schemes = object(item).schemes;
        return Boolean(
          schemes &&
            typeof schemes === "object" &&
            !Array.isArray(schemes) &&
            Object.keys(schemes).length === 0
        );
      }
    );
  const bearer = requirements.some(
    /** Match the same finite bearer alternative as the server. */ (item) =>
      bearerAlternative(item, object(card.securitySchemes))
  );
  // Unsupported authentication needs a card correction, not an unusable credential form.
  if (!anonymous && !bearer)
    return {
      endpoints,
      requiresSecret: true,
      error:
        "This Agent Card needs an authentication method the gateway does not support.",
    };
  return {
    endpoints,
    requiresSecret: !anonymous,
    error: endpoints.length
      ? ""
      : "The Agent Card needs a supported HTTP+JSON A2A 1.0 endpoint.",
  };
}

/** Build an explicit reviewed binding so removing authentication also clears the previous saved credential. */
export function agentUpstream(data: FormData, draft: AgentCardDraft) {
  const connection = agentConnection(draft);
  // UI previews never replace authoritative validation at the request boundary.
  if (connection.error) throw new Error(connection.error);
  const url = String(data.get("endpoint") ?? "");
  const bucket = String(data.get("bucket") ?? "");
  const secret = String(data.get("secret") ?? "");
  // Routing must come from the current card, including after a file replacement.
  if (!connection.endpoints.includes(url))
    throw new Error("Choose an endpoint from the Agent Card.");
  // Selecting a bucket is not sufficient to authorize an origin; its exact secret is also required.
  if (
    Boolean(bucket) !== Boolean(secret) ||
    (connection.requiresSecret && !secret)
  )
    throw new Error("Choose a bucket and bearer token for this agent.");
  // Empty authentication fields deliberately remove an old credential when the card allows anonymous access.
  return { url, ...(bucket ? { bucket_id: bucket, secret_ref: secret } : {}) };
}
