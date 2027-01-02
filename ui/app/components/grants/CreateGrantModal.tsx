import { useEffect, useId, useMemo, useState, type FormEvent, type KeyboardEvent } from "react";
import { createPortal } from "react-dom";
import { Loader2, Plus, X } from "lucide-react";
import { SearchableSelectField } from "~/components/forms/DiscoveryAuthFields";
import { FieldLabel } from "~/components/forms/FieldLabel";
import { Select } from "~/components/forms/Select";
import { useCurrentActorAccess } from "~/components/access/CurrentActorAccess";
import {
  api,
  type ActivatedService,
  type BucketSummary,
  type CreateExecutionGrantRequest,
  type ExecutionGrant,
  type ExecutionGrantActorMode,
} from "~/lib/api";
import { fetchServiceVersionContract } from "~/lib/app-describe-selection";
import { errorMessage, preferredBucketID, readBuckets, readWorkspaceServices } from "~/lib/buckets";
import {
  hasAnyPermission,
  hasWorkspacePermission,
} from "~/lib/current-actor-access";
import { formatBucketOptionLabel, type SearchableOptionGroup } from "~/lib/discovery-auth";
import { canonicalCallServiceSlug } from "~/lib/fused-call-autocomplete";
import {
  detectEndpointOperationSurface,
  formatGrantOperationEntry,
  parseAllowOperationEntry,
  synthesizeMcpCatalogOperationNames,
  type OperationSurface,
} from "~/lib/mcp-catalog";
import { listTeams, type Team } from "~/lib/teams";
import { workspaceDialogHost } from "~/lib/workspace-dialog-host";

const TRANSPORT_OPTIONS: ReadonlyArray<{
  value: "runtime" | "mcp" | "webhooks";
  label: string;
}> = [
  { value: "runtime", label: "Runtime API" },
  { value: "mcp", label: "Hosted MCP" },
  { value: "webhooks", label: "Webhooks" },
];

interface CreateGrantFormState {
  name: string;
  ownerTeamId: string;
  defaultBucketId: string;
  allow: string[];
  events: string[];
  transports: string[];
  actorMode: ExecutionGrantActorMode;
  defaultTtlSec: string;
  maxTtlSec: string;
  rateLimitRpm: string;
  concurrencyLimit: string;
  allowStaticTokens: boolean;
  allowDeveloperMint: boolean;
  canDelegate: boolean;
  maxChildTtlSec: string;
}

/** Formats an optional positive numeric grant field as a form string, falling back to fallbackValue. */
function formatOptionalGrantNumber(value: number | undefined, fallbackValue: string): string {
  return value ? String(value) : fallbackValue;
}

/** Hydrates CreateGrantFormState from an existing Execution Grant including surface-qualified MCP/A2A allow entries. */
function formStateFromGrant(grant: ExecutionGrant): CreateGrantFormState {
  const transports = grant.allowed_transports?.length ? [...grant.allowed_transports] : ["runtime", "mcp"];
  return {
    name: grant.name || "",
    ownerTeamId: grant.owner_team_id || "",
    defaultBucketId: grant.default_bucket_id || "",
    allow: [...(grant.allowed_operations ?? [])],
    events: [...(grant.allowed_events ?? [])],
    transports,
    actorMode: grant.actor_mode || "none",
    defaultTtlSec: formatOptionalGrantNumber(grant.default_ttl_sec, "600"),
    maxTtlSec: formatOptionalGrantNumber(grant.max_ttl_sec, "900"),
    rateLimitRpm: formatOptionalGrantNumber(grant.rate_limit_rpm, ""),
    concurrencyLimit: formatOptionalGrantNumber(grant.concurrency_limit, ""),
    allowStaticTokens: Boolean(grant.allow_static_tokens),
    allowDeveloperMint: Boolean(grant.allow_developer_mint),
    canDelegate: Boolean(grant.can_delegate),
    maxChildTtlSec: formatOptionalGrantNumber(grant.max_child_ttl_sec, ""),
  };
}

/** Returns clean default form values aligned with Engine's fail-closed Execution Grant defaults, or hydrates from an existing Grant. */
function initialFormState(initialGrant?: ExecutionGrant | null): CreateGrantFormState {
  // Hydrate existing Grant scopes (including `<slug>/mcp:<op>`, `<slug>/a2a:<action>`, and surface wildcards) when editing/cloning.
  if (initialGrant) return formStateFromGrant(initialGrant);
  return {
    name: "",
    ownerTeamId: "",
    defaultBucketId: "",
    allow: [],
    events: [],
    transports: ["runtime", "mcp"],
    actorMode: "none",
    defaultTtlSec: "600",
    maxTtlSec: "900",
    rateLimitRpm: "",
    concurrencyLimit: "",
    allowStaticTokens: false,
    allowDeveloperMint: false,
    canDelegate: false,
    maxChildTtlSec: "",
  };
}

/** Parses an optional positive whole-number string field, throwing a clear error on invalid input. */
function parseOptionalPositiveInt(
  raw: string,
  label: string
): number | undefined {
  const trimmed = raw.trim();
  // Blank optional numeric fields are omitted so Engine applies its defaults.
  if (!trimmed) return undefined;
  const parsed = Number(trimmed);
  if (!Number.isInteger(parsed) || parsed <= 0) {
    throw new Error(`${label} must be a positive whole number.`);
  }
  return parsed;
}

/** Appends unique trimmed comma- or whitespace-delimited scope chips without duplicates. */
function appendUniqueTokens(existing: string[], rawInput: string): string[] {
  const additions = rawInput
    .split(/[\s,]+/)
    .map((item) => item.trim())
    .filter(Boolean);
  // Skip updates when input contains no non-blank entries.
  if (additions.length === 0) return existing;
  const seen = new Set(existing);
  const next = [...existing];
  for (const token of additions) {
    if (!seen.has(token)) {
      seen.add(token);
      next.push(token);
    }
  }
  return next;
}

/** Builds and validates the POST /v1/grants JSON body from form state. */
function buildCreateGrantPayload(
  form: CreateGrantFormState
): CreateExecutionGrantRequest {
  const name = form.name.trim();
  // Require a non-empty grant name before contacting Engine.
  if (!name) throw new Error("Grant name is required.");
  // Require at least one allowed operation or webhook event to avoid empty no-op grants.
  if (form.allow.length === 0 && form.events.length === 0) {
    throw new Error("Add at least one allowed operation or webhook event.");
  }
  // Require at least one runtime transport.
  if (form.transports.length === 0) {
    throw new Error("Select at least one transport.");
  }
  const defaultTtlSec = parseOptionalPositiveInt(form.defaultTtlSec, "Default TTL");
  const maxTtlSec = parseOptionalPositiveInt(form.maxTtlSec, "Max TTL");
  // Catch inverted TTL bounds locally before submitting.
  if (defaultTtlSec && maxTtlSec && defaultTtlSec > maxTtlSec) {
    throw new Error("Default TTL cannot exceed Max TTL.");
  }
  const actorRequired = form.actorMode === "required";
  const payload: CreateExecutionGrantRequest = {
    name,
    allow: form.allow,
    events: form.events,
    transports: form.transports,
    actor_mode: form.actorMode,
    default_ttl_sec: defaultTtlSec,
    max_ttl_sec: maxTtlSec,
    // Enforce Engine invariant: actor-less static or developer-minted tokens are disabled when actor_mode=required.
    allow_static_tokens: actorRequired ? false : form.allowStaticTokens,
    allow_developer_mint: actorRequired ? false : form.allowDeveloperMint,
    can_delegate: form.canDelegate,
  };
  return attachOptionalGrantFields(payload, form);
}

/** Attaches optional bucket, team, quota, and child-TTL fields only when configured. */
function attachOptionalGrantFields(
  payload: CreateExecutionGrantRequest,
  form: CreateGrantFormState
): CreateExecutionGrantRequest {
  const next = { ...payload };
  // Forward optional bucket and owning-team references only when explicitly selected.
  if (form.defaultBucketId) next.default_bucket_id = form.defaultBucketId;
  if (form.ownerTeamId) next.owner_team_id = form.ownerTeamId;
  const rateLimitRpm = parseOptionalPositiveInt(form.rateLimitRpm, "Rate limit RPM");
  const concurrencyLimit = parseOptionalPositiveInt(form.concurrencyLimit, "Concurrency limit");
  if (rateLimitRpm) next.rate_limit_rpm = rateLimitRpm;
  if (concurrencyLimit) next.concurrency_limit = concurrencyLimit;
  // Only forward max_child_ttl_sec when delegation is enabled.
  if (form.canDelegate) {
    const maxChildTtl = parseOptionalPositiveInt(form.maxChildTtlSec, "Max child TTL");
    if (maxChildTtl) next.max_child_ttl_sec = maxChildTtl;
  }
  return next;
}

/** Loads authorized bucket, service, and team selector options when the dialog opens. */
function useCreateGrantSelectors(open: boolean) {
  const { access } = useCurrentActorAccess();
  const [buckets, setBuckets] = useState<BucketSummary[]>([]);
  const [services, setServices] = useState<ActivatedService[]>([]);
  const [teams, setTeams] = useState<Team[]>([]);

  const canReadBuckets = hasAnyPermission(access, "bucket.read");
  const canReadServices = hasAnyPermission(access, "service.read");
  const canReadTeams = hasWorkspacePermission(access, "access.read");

  useEffect(() => {
    // Avoid background fetches while the create modal is closed.
    if (!open) return;
    let active = true;
    // Load each selector list strictly behind its own permission boundary.
    if (canReadBuckets) {
      readBuckets(100, 0)
        .then((res) => {
          if (active) setBuckets(res.bucketSummaries);
        })
        .catch(() => {
          if (active) setBuckets([]);
        });
    }
    if (canReadServices) {
      readWorkspaceServices()
        .then((list) => {
          if (active) setServices(list);
        })
        .catch(() => {
          if (active) setServices([]);
        });
    }
    if (canReadTeams) {
      listTeams("", false)
        .then((page) => {
          if (active) setTeams(page.items.filter((t) => t.status === "active"));
        })
        .catch(() => {
          if (active) setTeams([]);
        });
    }
    return () => {
      active = false;
    };
  }, [open, canReadBuckets, canReadServices, canReadTeams]);

  return { buckets, services, teams, canReadBuckets, canReadServices, canReadTeams };
}

/** Renders removable scope chips for operations or webhook events. */
function ScopeChipList({
  items,
  onRemove,
  emptyHint,
}: {
  items: string[];
  onRemove: (item: string) => void;
  emptyHint: string;
}) {
  // Show a quiet helper hint when no scope items have been added yet.
  if (items.length === 0) {
    return <p className="text-xs text-slate-400">{emptyHint}</p>;
  }
  return (
    <div className="flex flex-wrap gap-1.5">
      {items.map((item) => {
        const parsed = parseAllowOperationEntry(item);
        const surfaceBadge =
          parsed?.surface === "mcp"
            ? { label: "MCP", cls: "bg-indigo-100 text-indigo-700" }
            : parsed?.surface === "a2a"
              ? { label: "A2A", cls: "bg-purple-100 text-purple-700" }
              : null;
        return (
          <span
            key={item}
            className="inline-flex items-center gap-1 rounded-md border border-slate-200 bg-slate-100 px-2 py-0.5 font-mono text-xs text-slate-800"
          >
            {/* Surface-qualified chips display an inline MCP or A2A pill for immediate visual scanning. */}
            {surfaceBadge && (
              <span className={`rounded px-1 py-0.25 font-sans text-[10px] font-semibold ${surfaceBadge.cls}`}>
                {surfaceBadge.label}
              </span>
            )}
            {item}
            <button
              type="button"
              onClick={() => onRemove(item)}
              aria-label={`Remove ${item}`}
              className="rounded text-slate-400 hover:text-slate-700 cursor-pointer"
            >
              <X className="h-3 w-3" />
            </button>
          </span>
        );
      })}
    </div>
  );
}

const WILDCARD_OP_VALUE = "*";
const WILDCARD_MCP_VALUE = "mcp:*";
const WILDCARD_A2A_VALUE = "a2a:*";
const MANUAL_OP_VALUE = "__manual_op__";

interface DiscoveredGrantOperation {
  choiceValue: string;
  name: string;
  surface: OperationSurface;
  badge: string;
  description?: string;
}

const SURFACE_ORDER: Record<OperationSurface, number> = { "": 0, mcp: 1, a2a: 2 };

/** Builds a DiscoveredGrantOperation row from one Registry serviceOperations entry with its surface badge. */
function toDiscoveredContractOperation(op: {
  name: string;
  method?: string;
  description?: string;
  path?: string;
  resource_name?: string;
  provider_protocol?: string;
}): DiscoveredGrantOperation {
  const surface = detectEndpointOperationSurface(op);
  const badge = surface === "mcp" ? "MCP" : surface === "a2a" ? "A2A" : (op.method || "OP").toUpperCase();
  return {
    choiceValue: surface ? `${surface}:${op.name}` : `:${op.name}`,
    name: op.name,
    surface,
    badge,
    description: op.description,
  };
}

/** Merges primary contract operations with any bucket-synced MCP catalog operations for the Grant scope picker. */
function mergeDiscoveredGrantOperations(
  primaryOps: Array<{ name: string; method?: string; description?: string; path?: string; resource_name?: string; provider_protocol?: string }>,
  bucketMcpRes: { source?: string; catalog?: { catalog: Parameters<typeof synthesizeMcpCatalogOperationNames>[0] } | null } | null,
): DiscoveredGrantOperation[] {
  const hasBucketMcpOverride = bucketMcpRes?.source === "bucket" && Boolean(bucketMcpRes.catalog);
  const keptPrimary = primaryOps.filter((op) =>
    // Replace baseline MCP rows when the selected bucket has its own synced MCP catalog snapshot.
    hasBucketMcpOverride ? detectEndpointOperationSurface(op) !== "mcp" : true,
  );
  const merged = keptPrimary.map(toDiscoveredContractOperation);
  // Synthesize and append the exact MCP operations unlocked by the selected credential bucket (zero cross-surface mcp_ prefixing).
  if (hasBucketMcpOverride && bucketMcpRes?.catalog) {
    for (const mcpOp of synthesizeMcpCatalogOperationNames(bucketMcpRes.catalog.catalog)) {
      merged.push({
        choiceValue: `mcp:${mcpOp.name}`,
        name: mcpOp.name,
        surface: "mcp",
        badge: "Bucket MCP",
        description: mcpOp.description,
      });
    }
  }
  return merged.sort((a, b) => SURFACE_ORDER[a.surface] - SURFACE_ORDER[b.surface] || a.name.localeCompare(b.name));
}

/** Maps a service's active version name and UUID cleanly for Grant scope contract + bucket MCP lookups. */
function resolveSelectedServiceVersion(service: ActivatedService): { versionName: string; versionID: string } {
  const activeVer =
    service.enabled_versions?.find((v) => v.status === "active") ??
    service.enabled_versions?.[0];
  return {
    versionName: activeVer?.version || service.version || "",
    versionID: activeVer?.service_version_id || service.service_version_id || "",
  };
}

/** Renders the bucket-aware searchable service & operation picker plus free-form allowlist and event inputs. */
function GrantScopeSection({
  form,
  services,
  buckets,
  onChange,
}: {
  form: CreateGrantFormState;
  services: ActivatedService[];
  buckets: BucketSummary[];
  onChange: (updater: (prev: CreateGrantFormState) => CreateGrantFormState) => void;
}) {
  const serviceSelectID = useId();
  const operationSelectID = useId();
  const [selectedServiceID, setSelectedServiceID] = useState("");
  const [selectedOpChoice, setSelectedOpChoice] = useState(WILDCARD_OP_VALUE);
  const [manualOpInput, setManualOpInput] = useState("");
  const [availableOps, setAvailableOps] = useState<DiscoveredGrantOperation[]>([]);
  const [loadingOps, setLoadingOps] = useState(false);
  const [freeformOpInput, setFreeformOpInput] = useState("");
  const [eventInput, setEventInput] = useState("");

  const selectedService = useMemo(
    () => services.find((svc) => svc.service_id === selectedServiceID),
    [services, selectedServiceID],
  );

  const effectiveBucket = useMemo(() => {
    // Prefer the Grant's explicitly chosen default credential bucket when present.
    if (form.defaultBucketId) {
      return buckets.find((b) => b.id === form.defaultBucketId);
    }
    const fallbackID = preferredBucketID(buckets);
    return buckets.find((b) => b.id === fallbackID);
  }, [buckets, form.defaultBucketId]);

  // Load primary contract operations and overlay any MCP tools synced for the selected credential bucket.
  useEffect(() => {
    // Clear operation options when no workspace service is chosen.
    if (!selectedService) {
      setAvailableOps([]);
      setSelectedOpChoice(WILDCARD_OP_VALUE);
      return;
    }
    const controller = new AbortController();
    let active = true;
    setLoadingOps(true);

    const { versionName, versionID } = resolveSelectedServiceVersion(selectedService);

    Promise.all([
      versionName
        ? fetchServiceVersionContract(selectedService.service_id, versionName).catch(() => null)
        : Promise.resolve(null),
      versionID && effectiveBucket?.name
        ? api.mcpCatalog
            .get(selectedService.service_id, versionID, effectiveBucket.name, controller.signal)
            .catch(() => null)
        : Promise.resolve(null),
    ])
      .then(([contractRes, bucketMcpRes]) => {
        // Ignore superseded responses after switching services or buckets.
        if (!active || controller.signal.aborted) return;
        const merged = mergeDiscoveredGrantOperations(contractRes?.serviceOperations ?? [], bucketMcpRes);
        setAvailableOps(merged);
        setSelectedOpChoice(merged.length > 0 ? merged[0].choiceValue : WILDCARD_OP_VALUE);
      })
      .finally(() => {
        // Clear loading indicator once both contract and bucket MCP lookups settle.
        if (active && !controller.signal.aborted) setLoadingOps(false);
      });

    return () => {
      active = false;
      controller.abort();
    };
  }, [selectedService, effectiveBucket?.name]);

  const serviceGroups = useMemo<SearchableOptionGroup[]>(
    () => [
      {
        items: services.map((svc) => {
          const targetSlug = canonicalCallServiceSlug(svc.service_slug);
          return {
            value: svc.service_id,
            label: `${svc.service_name} (${targetSlug})`,
            keywords: `${svc.service_name} ${svc.service_slug} ${targetSlug}`,
          };
        }),
      },
    ],
    [services],
  );

  const operationGroups = useMemo<SearchableOptionGroup[]>(() => {
    const groups: SearchableOptionGroup[] = [
      {
        label: "Wildcards",
        items: [
          { value: WILDCARD_OP_VALUE, label: "* (All operations across all surfaces)", keywords: "all wildcard *" },
          { value: WILDCARD_MCP_VALUE, label: "mcp:* (All MCP operations on this service)", badge: "MCP", keywords: "mcp wildcard /mcp:*" },
          { value: WILDCARD_A2A_VALUE, label: "a2a:* (All A2A actions on this service)", badge: "A2A", keywords: "a2a agent wildcard /a2a:*" },
        ],
      },
    ];
    const primaryOps = availableOps.filter((op) => op.surface === "");
    const mcpOps = availableOps.filter((op) => op.surface === "mcp");
    const a2aOps = availableOps.filter((op) => op.surface === "a2a");
    // Group primary contract operations separately from secondary MCP and A2A surfaces so colliding names stay clear.
    if (primaryOps.length > 0) {
      groups.push({
        label: "Primary operations",
        items: primaryOps.map((op) => ({
          value: op.choiceValue,
          label: op.name,
          badge: op.badge,
          keywords: `${op.name} ${op.description ?? ""} ${op.badge}`,
        })),
      });
    }
    if (mcpOps.length > 0) {
      groups.push({
        label: effectiveBucket ? `MCP operations (${effectiveBucket.name} bucket)` : "MCP operations",
        items: mcpOps.map((op) => ({
          value: op.choiceValue,
          label: `/mcp:${op.name}`,
          badge: op.badge,
          keywords: `${op.name} /mcp:${op.name} mcp ${op.description ?? ""} ${op.badge}`,
        })),
      });
    }
    if (a2aOps.length > 0) {
      groups.push({
        label: "A2A agent actions",
        items: a2aOps.map((op) => ({
          value: op.choiceValue,
          label: `/a2a:${op.name}`,
          badge: op.badge,
          keywords: `${op.name} /a2a:${op.name} a2a agent ${op.description ?? ""} ${op.badge}`,
        })),
      });
    }
    return groups;
  }, [availableOps, effectiveBucket]);

  const selectedOpLabel = useMemo(() => {
    // Indicate active loading while fetching operations for the selected service and bucket.
    if (loadingOps) return "Loading operations…";
    // Format manual entry mode clearly.
    if (selectedOpChoice === MANUAL_OP_VALUE) return "Enter operation name manually…";
    // Format full and surface-specific wildcard shortcuts clearly.
    if (selectedOpChoice === WILDCARD_OP_VALUE) return "* (All operations)";
    if (selectedOpChoice === WILDCARD_MCP_VALUE) return "mcp:* (All MCP operations)";
    if (selectedOpChoice === WILDCARD_A2A_VALUE) return "a2a:* (All A2A actions)";
    // Display surface-qualified MCP and A2A selections with their exact `/mcp:` or `/a2a:` prefix.
    if (selectedOpChoice.startsWith("mcp:")) return `/mcp:${selectedOpChoice.slice(4)}`;
    if (selectedOpChoice.startsWith("a2a:")) return `/a2a:${selectedOpChoice.slice(4)}`;
    // Strip the internal `:` sentinel used by primary operation choices.
    return selectedOpChoice.startsWith(":") ? selectedOpChoice.slice(1) : selectedOpChoice;
  }, [loadingOps, selectedOpChoice]);

  /** Combines the canonical service slug and selected/typed operation into a surface-qualified allowlist chip. */
  function addServiceOperation() {
    // Require a selected workspace service before adding a scoped operation chip.
    if (!selectedService) return;
    const targetSlug = canonicalCallServiceSlug(selectedService.service_slug);
    const formatted = formatGrantOperationEntry(
      targetSlug,
      selectedOpChoice,
      selectedOpChoice === MANUAL_OP_VALUE ? manualOpInput : undefined,
    );
    // Do not add an empty operation token when manual entry is blank.
    if (!formatted) return;
    onChange((prev) => ({
      ...prev,
      allow: appendUniqueTokens(prev.allow, formatted),
    }));
    // Clear manual operation text after adding so consecutive additions start clean.
    if (selectedOpChoice === MANUAL_OP_VALUE) setManualOpInput("");
  }

  /** Commits typed free-form operation chips on button click or Enter key. */
  function commitFreeformOp() {
    if (!freeformOpInput.trim()) return;
    onChange((prev) => ({
      ...prev,
      allow: appendUniqueTokens(prev.allow, freeformOpInput),
    }));
    setFreeformOpInput("");
  }

  /** Commits typed webhook event chips on button click or Enter key. */
  function commitEvents() {
    if (!eventInput.trim()) return;
    onChange((prev) => ({
      ...prev,
      events: appendUniqueTokens(prev.events, eventInput),
    }));
    setEventInput("");
  }

  /** Prevents Enter inside chip inputs from prematurely submitting the outer modal form. */
  function handleChipKeyDown(
    event: KeyboardEvent<HTMLInputElement>,
    commit: () => void
  ) {
    if (event.key === "Enter" || event.key === ",") {
      event.preventDefault();
      commit();
    }
  }

  return (
    <div className="space-y-4 rounded-lg border border-slate-200 bg-slate-50/50 p-4">
      <div className="space-y-2">
        <label className="block text-sm font-medium text-slate-700">
          <FieldLabel required>Allowed operations</FieldLabel>
        </label>
        {/* Offer searchable bucket-aware workspace service and operation pickers when services are readable. */}
        {services.length > 0 && (
          <div className="space-y-2">
            <div className="grid grid-cols-1 items-end gap-2 sm:grid-cols-[1fr_1fr_auto] text-xs">
              <SearchableSelectField
                id={serviceSelectID}
                label="Workspace service"
                ariaLabel="Workspace service"
                value={selectedServiceID}
                displayLabel={
                  selectedService
                    ? `${selectedService.service_name} (${canonicalCallServiceSlug(selectedService.service_slug)})`
                    : "Pick a workspace service…"
                }
                searchPlaceholder="Search workspace services…"
                emptyLabel="No matching workspace services"
                groups={serviceGroups}
                onSelect={setSelectedServiceID}
              />
              <SearchableSelectField
                id={operationSelectID}
                label="Operation"
                ariaLabel="Service operation"
                value={selectedOpChoice}
                displayLabel={selectedOpLabel}
                searchPlaceholder="Search operations or bucket MCP tools…"
                emptyLabel="No operations synced for this bucket yet"
                disabled={!selectedService || loadingOps}
                groups={operationGroups}
                footerOption={{ value: MANUAL_OP_VALUE, label: "Enter operation name manually…" }}
                onSelect={setSelectedOpChoice}
              />
              <button
                type="button"
                onClick={addServiceOperation}
                disabled={
                  !selectedService ||
                  (selectedOpChoice === MANUAL_OP_VALUE && !manualOpInput.trim())
                }
                className="inline-flex h-[38px] items-center justify-center gap-1 rounded-lg border border-slate-300 bg-white px-3 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-50 cursor-pointer"
              >
                <Plus className="h-3.5 w-3.5" />
                Add
              </button>
            </div>
            {selectedOpChoice === MANUAL_OP_VALUE && selectedService && (
              <input
                type="text"
                value={manualOpInput}
                onChange={(e) => setManualOpInput(e.target.value)}
                onKeyDown={(e) => handleChipKeyDown(e, addServiceOperation)}
                placeholder="Type operation, mcp:<tool>, a2a:<action>, or mcp:* (press Enter)"
                className="w-full rounded-lg border border-slate-200 bg-white px-3 py-2 text-sm font-mono focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
              />
            )}
          </div>
        )}
        <div className="flex gap-2">
          <input
            type="text"
            value={freeformOpInput}
            onChange={(e) => setFreeformOpInput(e.target.value)}
            onKeyDown={(e) => handleChipKeyDown(e, commitFreeformOp)}
            placeholder="Free-form service:op, service/mcp:tool, or service/a2a:sendMessage (press Enter)"
            className="min-w-0 flex-1 rounded-lg border border-slate-200 bg-white px-3 py-2 text-sm font-mono focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
          />
          <button
            type="button"
            onClick={commitFreeformOp}
            disabled={!freeformOpInput.trim()}
            className="inline-flex items-center gap-1 rounded-lg border border-slate-300 bg-white px-3 py-2 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-50 cursor-pointer"
          >
            Add
          </button>
        </div>
        <ScopeChipList
          items={form.allow}
          onRemove={(item) =>
            onChange((prev) => ({
              ...prev,
              allow: prev.allow.filter((entry) => entry !== item),
            }))
          }
          emptyHint="No operations added yet (for example stripe:GetPaymentLinks, github-mcp/mcp:get_me, or dispute-agent/a2a:sendMessage)."
        />
      </div>

      <div className="space-y-2">
        <label className="block text-sm font-medium text-slate-700">
          <FieldLabel>Allowed webhook events</FieldLabel>
        </label>
        <div className="flex gap-2">
          <input
            type="text"
            value={eventInput}
            onChange={(e) => setEventInput(e.target.value)}
            onKeyDown={(e) => handleChipKeyDown(e, commitEvents)}
            placeholder="Optional service:event or service/hook:event (press Enter)"
            className="min-w-0 flex-1 rounded-lg border border-slate-200 bg-white px-3 py-2 text-sm font-mono focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
          />
          <button
            type="button"
            onClick={commitEvents}
            disabled={!eventInput.trim()}
            className="inline-flex items-center gap-1 rounded-lg border border-slate-300 bg-white px-3 py-2 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-50 cursor-pointer"
          >
            Add
          </button>
        </div>
        <ScopeChipList
          items={form.events}
          onRemove={(item) =>
            onChange((prev) => ({
              ...prev,
              events: prev.events.filter((entry) => entry !== item),
            }))
          }
          emptyHint="Optional. Leave empty if this Grant does not subscribe to webhook events."
        />
      </div>
    </div>
  );
}

/** Renders transport checkboxes, actor mode, TTLs, quotas, and capability policy toggles. */
function GrantPolicySection({
  form,
  onChange,
}: {
  form: CreateGrantFormState;
  onChange: (updater: (prev: CreateGrantFormState) => CreateGrantFormState) => void;
}) {
  const actorRequired = form.actorMode === "required";

  /** Toggles one runtime transport in or out of the Grant's allowed transport set. */
  function toggleTransport(transport: string) {
    onChange((prev) => {
      const exists = prev.transports.includes(transport);
      const transports = exists
        ? prev.transports.filter((t) => t !== transport)
        : [...prev.transports, transport];
      return { ...prev, transports };
    });
  }

  /** Updates actor_mode and automatically clears incompatible actor-less token flags when required. */
  function handleActorModeChange(nextMode: ExecutionGrantActorMode) {
    onChange((prev) => ({
      ...prev,
      actorMode: nextMode,
      // Fail closed in UI immediately when actor_mode=required disables static/developer-minted tokens.
      allowStaticTokens: nextMode === "required" ? false : prev.allowStaticTokens,
      allowDeveloperMint:
        nextMode === "required" ? false : prev.allowDeveloperMint,
    }));
  }

  return (
    <div className="space-y-4">
      <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
        <div>
          <span className="block text-sm font-medium text-slate-700">
            <FieldLabel required>Transports</FieldLabel>
          </span>
          <div className="mt-1.5 flex flex-wrap gap-3">
            {TRANSPORT_OPTIONS.map((opt) => (
              <label
                key={opt.value}
                className="inline-flex items-center gap-2 text-sm text-slate-700 cursor-pointer"
              >
                <input
                  type="checkbox"
                  checked={form.transports.includes(opt.value)}
                  onChange={() => toggleTransport(opt.value)}
                  className="h-4 w-4 rounded border-slate-300 text-slate-900 focus:ring-slate-900"
                />
                {opt.label}
              </label>
            ))}
          </div>
        </div>

        <div>
          <label
            htmlFor="grant-actor-mode"
            className="block text-sm font-medium text-slate-700"
          >
            <FieldLabel>End-user actor mode</FieldLabel>
          </label>
          <Select
            id="grant-actor-mode"
            className="mt-1 w-full"
            value={form.actorMode}
            onChange={(e) =>
              handleActorModeChange(e.target.value as ExecutionGrantActorMode)
            }
          >
            <option value="none">None (workload identity only)</option>
            <option value="optional">Optional (accept verified actor token)</option>
            <option value="required">Required (verified end-user actor mandatory)</option>
          </Select>
        </div>
      </div>

      <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
        <div>
          <label
            htmlFor="grant-default-ttl"
            className="block text-xs font-medium text-slate-700"
          >
            <FieldLabel>Default TTL (sec)</FieldLabel>
          </label>
          <input
            id="grant-default-ttl"
            type="number"
            min={60}
            max={3600}
            value={form.defaultTtlSec}
            onChange={(e) =>
              onChange((prev) => ({ ...prev, defaultTtlSec: e.target.value }))
            }
            className="mt-1 w-full rounded-lg border border-slate-200 px-3 py-1.5 text-sm focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
          />
        </div>
        <div>
          <label
            htmlFor="grant-max-ttl"
            className="block text-xs font-medium text-slate-700"
          >
            <FieldLabel>Max TTL (sec)</FieldLabel>
          </label>
          <input
            id="grant-max-ttl"
            type="number"
            min={60}
            max={3600}
            value={form.maxTtlSec}
            onChange={(e) =>
              onChange((prev) => ({ ...prev, maxTtlSec: e.target.value }))
            }
            className="mt-1 w-full rounded-lg border border-slate-200 px-3 py-1.5 text-sm focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
          />
        </div>
        <div>
          <label
            htmlFor="grant-rpm"
            className="block text-xs font-medium text-slate-700"
          >
            <FieldLabel>Rate limit (RPM)</FieldLabel>
          </label>
          <input
            id="grant-rpm"
            type="number"
            min={1}
            placeholder="Unlimited"
            value={form.rateLimitRpm}
            onChange={(e) =>
              onChange((prev) => ({ ...prev, rateLimitRpm: e.target.value }))
            }
            className="mt-1 w-full rounded-lg border border-slate-200 px-3 py-1.5 text-sm focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
          />
        </div>
        <div>
          <label
            htmlFor="grant-concurrency"
            className="block text-xs font-medium text-slate-700"
          >
            <FieldLabel>Max concurrency</FieldLabel>
          </label>
          <input
            id="grant-concurrency"
            type="number"
            min={1}
            placeholder="Unlimited"
            value={form.concurrencyLimit}
            onChange={(e) =>
              onChange((prev) => ({ ...prev, concurrencyLimit: e.target.value }))
            }
            className="mt-1 w-full rounded-lg border border-slate-200 px-3 py-1.5 text-sm focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
          />
        </div>
      </div>

      <div className="space-y-2.5 rounded-lg border border-slate-200 p-3.5">
        <label
          className={`flex items-start gap-2.5 text-sm ${
            actorRequired ? "text-slate-400 cursor-not-allowed" : "text-slate-800 cursor-pointer"
          }`}
        >
          <input
            type="checkbox"
            checked={form.allowStaticTokens}
            disabled={actorRequired}
            onChange={(e) =>
              onChange((prev) => ({
                ...prev,
                allowStaticTokens: e.target.checked,
              }))
            }
            className="mt-0.5 h-4 w-4 rounded border-slate-300 text-slate-900 focus:ring-slate-900 disabled:opacity-50"
          />
          <span>
            <span className="font-medium">Allow static tokens</span>
            <span className="block text-xs text-slate-500">
              {/* Explain Engine's actor_mode=required guardrail right next to the disabled toggle. */}
              {actorRequired
                ? "Disabled because actor_mode is set to required. Static tokens do not carry a verified end-user actor_token."
                : "Permit issuing break-glass static tokens (fused-tok-...) under this Grant once approved."}
            </span>
          </span>
        </label>

        <label
          className={`flex items-start gap-2.5 text-sm ${
            actorRequired ? "text-slate-400 cursor-not-allowed" : "text-slate-800 cursor-pointer"
          }`}
        >
          <input
            type="checkbox"
            checked={form.allowDeveloperMint}
            disabled={actorRequired}
            onChange={(e) =>
              onChange((prev) => ({
                ...prev,
                allowDeveloperMint: e.target.checked,
              }))
            }
            className="mt-0.5 h-4 w-4 rounded border-slate-300 text-slate-900 focus:ring-slate-900 disabled:opacity-50"
          />
          <span>
            <span className="font-medium">Allow developer mint</span>
            <span className="block text-xs text-slate-500">
              {actorRequired
                ? "Disabled when actor_mode is required because local developer minting issues actor-less JWTs."
                : "Let eligible developers mint short-lived local JWTs via fused-cli grant mint."}
            </span>
          </span>
        </label>

        <label className="flex items-start gap-2.5 text-sm text-slate-800 cursor-pointer">
          <input
            type="checkbox"
            checked={form.canDelegate}
            onChange={(e) =>
              onChange((prev) => ({ ...prev, canDelegate: e.target.checked }))
            }
            className="mt-0.5 h-4 w-4 rounded border-slate-300 text-slate-900 focus:ring-slate-900"
          />
          <span>
            <span className="font-medium">Can delegate</span>
            <span className="block text-xs text-slate-500">
              Allow root minted JWTs and delegable static tokens to derive depth-1 narrowed substitute tokens.
            </span>
          </span>
        </label>

        {/* Show optional child TTL ceiling only when delegation is turned on. */}
        {form.canDelegate && (
          <div className="pl-6 pt-1">
            <label
              htmlFor="grant-max-child-ttl"
              className="block text-xs font-medium text-slate-700"
            >
              <FieldLabel>Max delegated child TTL (sec)</FieldLabel>
            </label>
            <input
              id="grant-max-child-ttl"
              type="number"
              min={1}
              max={3600}
              placeholder="Inherit max TTL"
              value={form.maxChildTtlSec}
              onChange={(e) =>
                onChange((prev) => ({ ...prev, maxChildTtlSec: e.target.value }))
              }
              className="mt-1 w-48 rounded-lg border border-slate-200 px-3 py-1.5 text-sm focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
            />
          </div>
        )}
      </div>
    </div>
  );
}

/** Portaled modal for creating (or cloning from an existing Grant) an Execution Grant. */
export function CreateGrantModal({
  open,
  initialGrant,
  onClose,
  onCreated,
}: {
  open: boolean;
  initialGrant?: ExecutionGrant | null;
  onClose: () => void;
  onCreated: (grant: ExecutionGrant) => void;
}) {
  const [form, setForm] = useState<CreateGrantFormState>(() => initialFormState(initialGrant));
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  const { buckets, services, teams, canReadBuckets, canReadTeams } =
    useCreateGrantSelectors(open);

  // Sync or reset form state cleanly every time the dialog opens/closes or initialGrant changes.
  useEffect(() => {
    setForm(initialFormState(open ? initialGrant : null));
    setError("");
    setSaving(false);
  }, [open, initialGrant]);

  // Do not mount portal markup when the dialog is closed.
  if (!open) return null;

  /** Validates fields, submits POST /v1/grants, and forwards the created Grant to the caller. */
  async function handleSubmit(event: FormEvent) {
    event.preventDefault();
    if (saving) return;
    setError("");
    let payload: CreateExecutionGrantRequest;
    try {
      payload = buildCreateGrantPayload(form);
    } catch (err) {
      setError(errorMessage(err, "Please check the Grant configuration."));
      return;
    }
    setSaving(true);
    try {
      const { grant } = await api.grants.create(payload);
      onCreated(grant);
    } catch (err) {
      setError(errorMessage(err, "Failed to create Execution Grant."));
    } finally {
      setSaving(false);
    }
  }

  return createPortal(
    <div
      data-fused-workspace-dialog
      className="fixed inset-0 z-50 flex items-center justify-center p-4"
    >
      <div
        className="absolute inset-0 bg-slate-900/40 backdrop-blur-sm"
        onClick={saving ? undefined : onClose}
      />
      <form
        onSubmit={handleSubmit}
        role="dialog"
        aria-modal="true"
        aria-labelledby="create-grant-title"
        className="relative flex max-h-[90vh] w-full max-w-2xl flex-col overflow-hidden rounded-xl border border-slate-200 bg-white shadow-xl"
      >
        <div className="flex items-center justify-between border-b border-slate-100 px-6 py-4">
          <div>
            <h2
              id="create-grant-title"
              className="text-lg font-semibold text-slate-900"
            >
              Create execution grant
            </h2>
            <p className="text-xs text-slate-500">
              Define an execution scope backed by OIDC trust or break-glass static tokens.
            </p>
          </div>
          <button
            type="button"
            onClick={onClose}
            disabled={saving}
            aria-label="Close"
            className="rounded-md p-1.5 text-slate-400 hover:bg-slate-100 hover:text-slate-600 disabled:opacity-50 cursor-pointer"
          >
            <X className="h-4 w-4" />
          </button>
        </div>

        <div className="flex-1 space-y-5 overflow-y-auto px-6 py-5">
          <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
            <div className="sm:col-span-2">
              <label
                htmlFor="grant-name"
                className="block text-sm font-medium text-slate-700"
              >
                <FieldLabel required>Grant name</FieldLabel>
              </label>
              <input
                id="grant-name"
                required
                autoFocus
                value={form.name}
                onChange={(e) =>
                  setForm((prev) => ({ ...prev, name: e.target.value }))
                }
                placeholder="e.g. billing-agent-prod"
                className="mt-1 w-full rounded-lg border border-slate-200 px-3 py-2 text-sm font-mono focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
              />
            </div>

            {canReadBuckets && (
              <div>
                <label
                  htmlFor="grant-bucket"
                  className="block text-sm font-medium text-slate-700"
                >
                  <FieldLabel>Default credential bucket</FieldLabel>
                </label>
                <Select
                  id="grant-bucket"
                  className="mt-1 w-full"
                  value={form.defaultBucketId}
                  onChange={(e) =>
                    setForm((prev) => ({
                      ...prev,
                      defaultBucketId: e.target.value,
                    }))
                  }
                >
                  <option value="">Workspace default / none</option>
                  {buckets.map((bucket) => (
                    <option key={bucket.id} value={bucket.id}>
                      {formatBucketOptionLabel(bucket)}
                    </option>
                  ))}
                </Select>
              </div>
            )}

            {canReadTeams && teams.length > 0 && (
              <div>
                <label
                  htmlFor="grant-owner-team"
                  className="block text-sm font-medium text-slate-700"
                >
                  <FieldLabel>Owning team</FieldLabel>
                </label>
                <Select
                  id="grant-owner-team"
                  className="mt-1 w-full"
                  value={form.ownerTeamId}
                  onChange={(e) =>
                    setForm((prev) => ({
                      ...prev,
                      ownerTeamId: e.target.value,
                    }))
                  }
                >
                  <option value="">Personal / creator ownership</option>
                  {teams.map((team) => (
                    <option key={team.id} value={team.id}>
                      {team.name} ({team.slug})
                    </option>
                  ))}
                </Select>
              </div>
            )}
          </div>

          <GrantScopeSection form={form} services={services} buckets={buckets} onChange={setForm} />
          <GrantPolicySection form={form} onChange={setForm} />

          {error && (
            <p
              role="alert"
              className="rounded-lg border border-red-200 bg-red-50 px-3.5 py-2.5 text-sm text-red-700"
            >
              {error}
            </p>
          )}
        </div>

        <div className="flex items-center justify-end gap-2 border-t border-slate-100 px-6 py-4">
          <button
            type="button"
            onClick={onClose}
            disabled={saving}
            className="rounded-lg border border-slate-200 px-4 py-2 text-sm font-medium text-slate-600 hover:bg-slate-50 disabled:opacity-50 cursor-pointer"
          >
            Cancel
          </button>
          <button
            type="submit"
            disabled={saving || !form.name.trim()}
            className="inline-flex items-center gap-2 rounded-lg bg-slate-950 px-4 py-2 text-sm font-medium text-white shadow-sm hover:bg-slate-800 disabled:opacity-50 cursor-pointer"
          >
            {saving ? (
              <Loader2 className="h-4 w-4 animate-spin" />
            ) : (
              <Plus className="h-4 w-4" />
            )}
            {saving ? "Creating…" : "Create grant"}
          </button>
        </div>
      </form>
    </div>,
    workspaceDialogHost()
  );
}
