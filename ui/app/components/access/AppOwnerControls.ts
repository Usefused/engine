import { CreateCredentialButton } from "../buckets/CreateCredentialButton.ts";
import { FieldLabel } from "../forms/FieldLabel.ts";
import { Select } from "../forms/Select.ts";
import { createElement, type ChangeEvent, type ReactElement } from "react";
import type { AppBuildSelector, AppOwningTeam } from "../../lib/app-builder-contract";

interface AppOwnerControlsProps {
  needsBucket: boolean;
  ownerTeams: AppOwningTeam[];
  ownerTeamId: string;
  buckets: AppBuildSelector[];
  bucketId: string;
  onOwnerTeamChange: (teamId: string) => void;
  onBucketChange: (bucketId: string) => void;
  onCreateCredential?: () => void;
}

/** Keeps ownership and credential choices compact while explaining team-scoped access when relevant. */
export function AppOwnerControls(props: AppOwnerControlsProps): ReactElement {
  return createElement(
    "div",
    // Without a provider binding, the owner selector uses the full form width.
    { className: props.needsBucket ? "grid min-w-0 gap-3 @min-[17.5rem]:grid-cols-[minmax(0,1fr)_minmax(9.5rem,1.15fr)]" : "min-w-0", "data-component": "app-owner-controls" },
    // Personal ownership is already explicit in the selector; team ownership needs its access warning.
    props.needsBucket && props.ownerTeamId ? createElement(
      "div",
      { className: "col-span-full rounded-lg border border-blue-100 bg-blue-50/60 p-2 text-xs leading-4 text-blue-900" },
      "Fused checks both your access and the owning team's access. Only services and buckets available to both are shown."
    ) : null,
    ownerTeamControl(props),
    // No credential selector or create action belongs to an attachment-only app.
    props.needsBucket ? bucketControl(props) : null
  );
}

/** Renders the ownership selector without repeating its personal default below the field. */
function ownerTeamControl(props: AppOwnerControlsProps): ReactElement {
  return createElement(
    "div",
    { className: "min-w-0" },
    createElement("label", { htmlFor: "app-owner-team", className: "mb-1 block text-sm font-medium text-slate-700" }, createElement(FieldLabel, null, "Owning team")),
    createElement(
      Select,
      {
        id: "app-owner-team",
        value: props.ownerTeamId,
        onChange: /** Pass only the chosen identifier to the owner-scoped builder. */ (event: ChangeEvent<HTMLSelectElement>) => props.onOwnerTeamChange(event.target.value),
        className: "h-10 w-full truncate rounded-lg border border-slate-300 bg-white px-3 text-sm",
        "data-track": "select_app_owner_team",
      },
      createElement("option", { value: "" }, "Personal"),
      ...props.ownerTeams.map(/** Preserve the authorized team identity behind its display name. */ (team) => createElement("option", { key: team.id, value: team.id }, team.name))
    )
  );
}

/** Keeps the credential selector and its empty-state guidance close to the create action. */
function bucketControl(props: AppOwnerControlsProps): ReactElement {
  return createElement(
    "div",
    { className: "min-w-0" },
    createElement(
      "div",
      { className: "mb-1 flex flex-wrap items-center justify-between gap-1" },
      createElement("label", { htmlFor: "app-credential-bucket", className: "block text-sm font-medium text-slate-700" }, createElement(FieldLabel, { required: true }, "Bucket")),
      // Only actors allowed to create buckets receive the creation action.
      props.onCreateCredential
        ? createElement(CreateCredentialButton, { onClick: props.onCreateCredential }, createElement("span", { className: "text-xs font-medium text-[var(--brand-violet-hover)]" }, "Create bucket"))
        : null
    ),
    createElement(
      Select,
      {
        required: true,
        id: "app-credential-bucket",
        value: props.bucketId,
        disabled: props.buckets.length === 0,
        onChange: /** Pass only the chosen identifier to the owner-scoped builder. */ (event: ChangeEvent<HTMLSelectElement>) => props.onBucketChange(event.target.value),
        className: "h-10 w-full truncate rounded-lg border border-slate-300 bg-white px-3 text-sm disabled:bg-slate-100",
        "data-track": "select_app_bucket",
      },
      createElement("option", { value: "" }, "Choose a bucket"),
      ...props.buckets.map(/** Keep the stable bucket identifier separate from the visible name. */ (bucket) => createElement("option", { key: bucket.resource_id, value: bucket.resource_id }, bucket.display_name))
    ),
    // Empty choices explain access without forcing users to abandon the form.
    props.buckets.length === 0
      ? createElement("p", { className: "mt-1.5 text-xs text-amber-700" }, props.ownerTeamId ? "You and this team do not share access to a bucket." : "You do not have access to a bucket.")
      : null,
    // Once a credential is available, the adjacent create link explains how to add another.
    props.onCreateCredential && props.buckets.length === 0
      ? createElement(
          "p",
          { className: "mt-1 text-xs text-slate-500" },
          props.ownerTeamId
            ? "Create a bucket here. It must also be shared with the owning team before it can be selected."
            : "Create a bucket here to select it without leaving this form."
        )
      : null
  );
}
