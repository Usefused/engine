export type UnifiedAppTab = "overview" | "analytics" | "requests" | "changes";

/** Returns visible Unified App detail tabs while keeping audit-gated activity tabs behind audit access. */
export function unifiedAppTabs(canReadActivity: boolean): Array<{ value: UnifiedAppTab; label: string }> {
  const tabs: Array<{ value: UnifiedAppTab; label: string }> = [{ value: "overview", label: "Overview" }];
  // Audit access remains independent of app management.
  if (canReadActivity) tabs.push({ value: "analytics", label: "Analytics" }, { value: "requests", label: "Requests" });
  tabs.push({ value: "changes", label: "Versions" });
  return tabs;
}

/** Denied and unknown deep links never mount a protected tab's data loader. */
export function selectedUnifiedAppTab(tabs: Array<{ value: UnifiedAppTab }>, requested: string | null): UnifiedAppTab {
  return tabs.find((tab) => tab.value === requested)?.value ?? "overview";
}
