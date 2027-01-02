import { api } from "./api";
import {
  APP_BUILDER_OPERATIONS,
  appApplyInput,
  appPlanInput,
  type AppBuildSelectorPage,
  type AppKind,
  type AppOwningTeamPage,
  type AppPlanResponse,
  type AppPlanReviewer,
  type AppSelectorResourceType,
} from "./app-builder-contract";

/** Lists teams the authenticated caller can assign as Fused App owners. */
export async function listAppOwningTeams(search = "", limit = 50, offset = 0): Promise<AppOwningTeamPage> {
  const data = await api.mcpGraphql<{ appOwningTeams: AppOwningTeamPage }>(APP_BUILDER_OPERATIONS.owningTeams, { search, limit, offset });
  return data.appOwningTeams;
}

/** Lists owner-scoped services or buckets authorized for app configuration. */
export async function listAppBuildSelectors(
  ownerTeamId: string,
  resourceType: AppSelectorResourceType,
  search = "",
  limit = 100,
  offset = 0,
): Promise<AppBuildSelectorPage> {
  const data = await api.mcpGraphql<{ appBuildSelectors: AppBuildSelectorPage }>(APP_BUILDER_OPERATIONS.selectors, {
    ownerTeamId: ownerTeamId || null,
    resourceType,
    search,
    limit,
    offset,
  });
  return data.appBuildSelectors;
}

/** Validates an immutable Fused App config plan without activating a version. */
export async function planApp(
  kind: AppKind,
  ownerTeamSlug: string,
  config: Record<string, unknown>,
): Promise<AppPlanResponse> {
  return api.appConfig.plan<AppPlanResponse>(kind, appPlanInput(kind, ownerTeamSlug, config));
}

/** Applies the exact reviewed plan revision and Engine-computed source hash. */
export async function applyApp<T>(kind: AppKind, plan: AppPlanResponse): Promise<T> {
  return api.appConfig.apply<T>(kind, appApplyInput(plan));
}

/** Defers publication until credential readiness has been reviewed, preserving cancellation and fresh plan receipts. */
export async function planAndApplyApp<T>(kind: AppKind, ownerTeamSlug: string, config: Record<string, unknown>, review: AppPlanReviewer): Promise<T | null> {
  const plan = await planApp(kind, ownerTeamSlug, config);
  const approved = await review(plan, () => planApp(kind, ownerTeamSlug, config));
  // Cancelling credential setup leaves the reviewed config editable and creates no app.
  if (!approved) return null;
  return applyApp<T>(kind, approved);
}
