import { GitBranchPlus } from "lucide-react";
import { AppHeaderActionsMenu } from "./AppHeaderActionsMenu";

/** Composes permission-gated Unified App family lifecycle actions in the shared header overflow menu. */
export function UnifiedAppHeaderActions({
  newVersionTo,
  canDelete = false,
  deleting = false,
  onDelete,
}: {
  newVersionTo?: string;
  canDelete?: boolean;
  deleting?: boolean;
  onDelete?: () => void;
}) {
  // Expose the v1 successor-version link only when the caller holds both family manage and app create permissions.
  const links = newVersionTo ? [{ label: "New version", to: newVersionTo, icon: GitBranchPlus }] : [];
  return <AppHeaderActionsMenu links={links} canDelete={canDelete} deleting={deleting} onDelete={onDelete} />;
}
