const TITLES: Record<string, string> = {
  "/": "Fused",
  "/login": "Sign in - Fused",
  "/privacy-policy": "Privacy Policy - Fused",
  "/terms-of-service": "Terms of Service - Fused",
  "/integrations": "Services - Fused",
  "/integrations/sdks": "Apps - Fused",
  "/integrations/unified-apps/templates": "Unified App templates - Fused",
  "/integrations/unified-apps/new": "Create Unified App - Fused",
  "/integrations/access/people": "People - Fused",
  "/integrations/access/teams": "Teams - Fused",
  "/integrations/buckets": "Bucket - Fused",
  "/integrations/grants": "Grants - Fused",
  "/integrations/activity": "Activity - Fused",
  "/integrations/settings": "Settings - Fused",
};

/** Resolves a concise browser title for every primary Engine UI route. */
export function routeTitle(pathname: string): string {
  // Trim trailing slashes except on the root route so static title lookups remain consistent.
  const normalizedPath = pathname.length > 1 ? pathname.replace(/\/$/, "") : pathname;
  // Exact static routes take precedence over parameterized detail patterns.
  if (TITLES[normalizedPath]) return TITLES[normalizedPath];
  // Hosted Fused App details use their own product title.
  if (normalizedPath.startsWith("/integrations/unified-apps/")) return "Unified App details - Fused";
  // Execution Grant detail routes own their identity instead of falling through to provider services.
  if (/^\/integrations\/grants\/[^/]+$/.test(normalizedPath)) return "Grant details - Fused";
  // Single-segment and provider-scoped routes fall back to the shared service details title.
  if (/^\/integrations\/[^/]+(?:\/[^/]+)?$/.test(normalizedPath)) {
    return "Service details - Fused";
  }
  return "Fused";
}
