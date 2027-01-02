/** Resolves the single Fused v1 runtime execution endpoint from an explicitly configured Engine origin. */
export function appExecutionURL(publicURL = ""): string {
  const path = "/v1/execute";
  try {
    const base = new URL(publicURL);
    // Do not propagate credentials or routing parameters into a copied endpoint.
    if (!["https:", "http:"].includes(base.protocol) || base.username || base.password || base.search || base.hash) return path;
    return `${publicURL.replace(/\/+$/, "")}${path}`;
  // Without a usable public origin, copy a path callers can join to their Engine URL.
  } catch { return path; }
}
