import { useEffect, useId, useMemo, useRef, useState, type KeyboardEvent as ReactKeyboardEvent } from "react";
import { Check, ChevronDown, KeyRound, Search, X } from "lucide-react";
import type { BucketSummary, SecretMeta, SpecImportDiscoveryAuth } from "~/lib/api";
import { preferredBucketID, readBucketContents, readBuckets } from "~/lib/buckets";
import {
  buildDiscoveryAuthPayload,
  filterSearchableGroups,
  formatBucketOptionLabel,
  isDiscoveryAuthError,
  listEligibleDiscoveryCredentials,
  type SearchableOptionGroup,
} from "~/lib/discovery-auth";

const MANUAL_OPTION_KEY = "__manual__";
const inputClass =
  "w-full rounded-lg border border-slate-300 bg-white px-3 py-2 text-sm text-slate-900 focus:border-blue-500 focus:outline-none focus:ring-2 focus:ring-blue-100 disabled:bg-slate-50 disabled:text-slate-500";

const EMPTY_BUCKET_PAGES = {
  secrets: { limit: 100, offset: 0 },
  values: { limit: 1, offset: 0 },
  connections: { limit: 1, offset: 0 },
  services: { limit: 1, offset: 0 },
  connectionServices: { limit: 1, offset: 0 },
};

const SECRETS_ONLY_ACCESS = {
  values: false,
  secrets: true,
  connections: false,
  services: false,
};

export interface DiscoveryAuthFieldsProps {
  serviceID?: string;
  error?: string;
  disabled?: boolean;
  value: SpecImportDiscoveryAuth | undefined;
  onChange: (next: SpecImportDiscoveryAuth | undefined) => void;
}

export interface SearchableSelectFieldProps {
  id: string;
  label: string;
  ariaLabel: string;
  value: string;
  displayLabel: string;
  searchPlaceholder: string;
  emptyLabel: string;
  disabled?: boolean;
  groups: SearchableOptionGroup[];
  footerOption?: { value: string; label: string };
  onSelect: (value: string) => void;
}

/** Accessible searchable dropdown with grouped sections, keyboard navigation, and drawer-safe Escape handling. */
export function SearchableSelectField({
  id,
  label,
  ariaLabel,
  value,
  displayLabel,
  searchPlaceholder,
  emptyLabel,
  disabled,
  groups,
  footerOption,
  onSelect,
}: SearchableSelectFieldProps) {
  const [open, setOpen] = useState(false);
  const [search, setSearch] = useState("");
  const [activeIndex, setActiveIndex] = useState(-1);
  const containerRef = useRef<HTMLDivElement>(null);
  const triggerRef = useRef<HTMLButtonElement>(null);
  const searchInputRef = useRef<HTMLInputElement>(null);

  const visibleGroups = useMemo(
    () => filterSearchableGroups(groups, search),
    [groups, search],
  );

  // Flatten visible selectable values (including optional manual-entry footer) for keyboard traversal.
  const flatItems = useMemo(() => {
    const list = visibleGroups.flatMap((group) => group.items);
    // Keep the manual-entry fallback selectable via keyboard regardless of the active search filter.
    if (footerOption) {
      list.push({ value: footerOption.value, label: footerOption.label });
    }
    return list;
  }, [visibleGroups, footerOption]);

  // Focus the inner search box automatically whenever the popover expands and clear prior filter text.
  useEffect(() => {
    if (!open) {
      setSearch("");
      setActiveIndex(-1);
      return;
    }
    const currentIdx = flatItems.findIndex((item) => item.value === value);
    setActiveIndex(currentIdx >= 0 ? currentIdx : flatItems.length > 0 ? 0 : -1);
    searchInputRef.current?.focus();
  }, [open]);

  // Reset active highlight to the first matching row whenever the filter narrows the visible list.
  useEffect(() => {
    if (!open) return;
    setActiveIndex(flatItems.length > 0 ? 0 : -1);
  }, [search]);

  // Close the popover when clicking outside its container without leaking listeners while closed.
  useEffect(() => {
    if (!open) return;
    /** Dismisses the menu when a pointer interaction lands outside this combobox. */
    const handlePointerDown = (event: PointerEvent) => {
      // Preserve open state while interacting with the trigger, search box, or option rows.
      if (!containerRef.current?.contains(event.target as Node)) {
        setOpen(false);
      }
    };
    document.addEventListener("pointerdown", handlePointerDown);
    return () => document.removeEventListener("pointerdown", handlePointerDown);
  }, [open]);

  /** Commits an option selection, closes the dropdown, and returns keyboard focus to the trigger button. */
  function commitSelection(nextValue: string) {
    onSelect(nextValue);
    setOpen(false);
    triggerRef.current?.focus();
  }

  /** Handles Arrow, Enter, and Escape keys inside the popover without submitting or closing the parent drawer. */
  function handleMenuKeyDown(event: ReactKeyboardEvent<HTMLDivElement>) {
    // Stop Escape propagation so dismissing the dropdown never accidentally closes the surrounding slide-over drawer.
    if (event.key === "Escape") {
      event.preventDefault();
      event.stopPropagation();
      setOpen(false);
      triggerRef.current?.focus();
      return;
    }
    // Move keyboard highlight forward through visible options with wraparound.
    if (event.key === "ArrowDown") {
      event.preventDefault();
      if (flatItems.length === 0) return;
      setActiveIndex((prev) => (prev + 1) % flatItems.length);
      return;
    }
    // Move keyboard highlight backward through visible options with wraparound.
    if (event.key === "ArrowUp") {
      event.preventDefault();
      if (flatItems.length === 0) return;
      setActiveIndex((prev) => (prev <= 0 ? flatItems.length - 1 : prev - 1));
      return;
    }
    // Commit the active option on Enter while preventing the enclosing form from submitting prematurely.
    if (event.key === "Enter") {
      event.preventDefault();
      event.stopPropagation();
      const target = activeIndex >= 0 ? flatItems[activeIndex] : flatItems[0];
      if (target) {
        commitSelection(target.value);
      }
    }
  }

  let runningIndex = 0;

  return (
    <div ref={containerRef} className="relative space-y-1">
      <span id={`${id}-label`} className="block font-medium text-slate-700">
        {label}
      </span>
      <button
        ref={triggerRef}
        id={id}
        type="button"
        disabled={disabled}
        aria-label={ariaLabel}
        aria-haspopup="listbox"
        aria-expanded={open}
        aria-controls={`${id}-listbox`}
        onClick={() => {
          // Ignore trigger clicks when the parent form is busy or disabled.
          if (disabled) return;
          setOpen((prev) => !prev);
        }}
        className="flex h-[38px] w-full items-center justify-between gap-2 rounded-lg border border-slate-300 bg-white px-3 text-left text-sm text-slate-900 transition-colors hover:border-slate-400 focus:border-blue-500 focus:outline-none focus:ring-2 focus:ring-blue-100 disabled:cursor-not-allowed disabled:bg-slate-50 disabled:text-slate-500 cursor-pointer"
      >
        <span className="min-w-0 truncate">{displayLabel}</span>
        <ChevronDown
          aria-hidden="true"
          className={`h-4 w-4 shrink-0 text-slate-400 transition-transform ${open ? "rotate-180" : ""}`}
        />
      </button>

      {open && (
        <div
          onKeyDown={handleMenuKeyDown}
          className="absolute left-0 right-0 z-[70] mt-1.5 min-w-[240px] overflow-hidden rounded-lg border border-slate-200 bg-white shadow-xl"
        >
          <div className="relative border-b border-slate-100 p-2">
            <Search
              aria-hidden="true"
              className="pointer-events-none absolute left-4 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-slate-400"
            />
            <input
              ref={searchInputRef}
              type="text"
              value={search}
              onChange={(event) => setSearch(event.target.value)}
              placeholder={searchPlaceholder}
              aria-label={searchPlaceholder}
              className="w-full rounded-md border border-slate-200 bg-slate-50/70 py-1.5 pl-7 pr-7 text-xs text-slate-900 placeholder:text-slate-400 focus:border-slate-400 focus:bg-white focus:outline-none"
            />
            {search && (
              <button
                type="button"
                aria-label="Clear search"
                onClick={() => {
                  setSearch("");
                  searchInputRef.current?.focus();
                }}
                className="absolute right-3.5 top-1/2 -translate-y-1/2 rounded p-0.5 text-slate-400 hover:text-slate-600 cursor-pointer"
              >
                <X className="h-3.5 w-3.5" aria-hidden="true" />
              </button>
            )}
          </div>

          <div
            id={`${id}-listbox`}
            role="listbox"
            aria-labelledby={`${id}-label`}
            className="max-h-56 overflow-y-auto p-1"
          >
            {visibleGroups.length === 0 ? (
              <p className="px-3 py-2.5 text-center text-xs text-slate-400">{emptyLabel}</p>
            ) : (
              visibleGroups.map((group, groupIndex) => (
                <div key={group.label ?? `group-${groupIndex}`} className={groupIndex > 0 ? "mt-1 border-t border-slate-100 pt-1" : ""}>
                  {group.label && (
                    <div className="px-2.5 py-1 text-[10px] font-semibold uppercase tracking-wider text-slate-400">
                      {group.label}
                    </div>
                  )}
                  {group.items.map((item) => {
                    const itemIndex = runningIndex++;
                    const isSelected = item.value === value;
                    const isHighlighted = itemIndex === activeIndex;
                    return (
                      <button
                        key={item.value}
                        type="button"
                        role="option"
                        aria-selected={isSelected}
                        onMouseEnter={() => setActiveIndex(itemIndex)}
                        onClick={() => commitSelection(item.value)}
                        className={`flex w-full items-center justify-between gap-2 rounded-md px-2.5 py-2 text-left text-xs transition-colors cursor-pointer ${
                          isHighlighted
                            ? "bg-slate-100 text-slate-950"
                            : isSelected
                              ? "bg-slate-50 text-slate-900"
                              : "text-slate-700 hover:bg-slate-50"
                        }`}
                      >
                        <span className="min-w-0 flex-1 truncate font-medium">{item.label}</span>
                        <span className="flex shrink-0 items-center gap-1.5">
                          {item.badge && (
                            <span className="rounded bg-slate-100 px-1.5 py-0.5 text-[10px] font-medium text-slate-500">
                              {item.badge}
                            </span>
                          )}
                          {isSelected && <Check className="h-3.5 w-3.5 text-slate-900" aria-hidden="true" />}
                        </span>
                      </button>
                    );
                  })}
                </div>
              ))
            )}

            {footerOption && (() => {
              const footerIndex = runningIndex++;
              const isSelected = footerOption.value === value;
              const isHighlighted = footerIndex === activeIndex;
              return (
                <div className="mt-1 border-t border-slate-100 pt-1">
                  <button
                    type="button"
                    role="option"
                    aria-selected={isSelected}
                    onMouseEnter={() => setActiveIndex(footerIndex)}
                    onClick={() => commitSelection(footerOption.value)}
                    className={`flex w-full items-center justify-between gap-2 rounded-md px-2.5 py-2 text-left text-xs transition-colors cursor-pointer ${
                      isHighlighted
                        ? "bg-slate-100 text-slate-950"
                        : isSelected
                          ? "bg-slate-50 text-slate-900"
                          : "text-slate-600 hover:bg-slate-50"
                    }`}
                  >
                    <span className="truncate">{footerOption.label}</span>
                    {isSelected && <Check className="h-3.5 w-3.5 shrink-0 text-slate-900" aria-hidden="true" />}
                  </button>
                </div>
              );
            })()}
          </div>
        </div>
      )}
    </div>
  );
}

/** Collapsible credential-bucket picker for authenticated MCP, A2A Agent Card, OpenAPI, and GraphQL URL discovery. */
export function DiscoveryAuthFields({
  serviceID,
  error,
  disabled,
  value,
  onChange,
}: DiscoveryAuthFieldsProps) {
  const baseId = useId();
  const [expanded, setExpanded] = useState(Boolean(value));
  const [buckets, setBuckets] = useState<BucketSummary[]>([]);
  const [selectedBucketID, setSelectedBucketID] = useState("");
  const [secrets, setSecrets] = useState<SecretMeta[]>([]);
  const [loadingBuckets, setLoadingBuckets] = useState(false);
  const [loadingSecrets, setLoadingSecrets] = useState(false);
  const [selectedOptionKey, setSelectedOptionKey] = useState("");
  const [manualSecretName, setManualSecretName] = useState("");
  const [headerOverride, setHeaderOverride] = useState(value?.header ?? "");

  // Automatically expand the authentication section whenever an upstream discovery probe returns an auth-required error.
  useEffect(() => {
    if (isDiscoveryAuthError(error)) {
      setExpanded(true);
    }
  }, [error]);

  // Load authorized workspace buckets the first time the discovery authentication section is opened.
  useEffect(() => {
    if (!expanded || buckets.length > 0) return;
    let cancelled = false;
    setLoadingBuckets(true);
    readBuckets(100, 0)
      .then(({ bucketSummaries }) => {
        // Ignore late responses after unmount.
        if (cancelled) return;
        setBuckets(bucketSummaries);
        // Default to the workspace's canonical default bucket when available.
        setSelectedBucketID((prev) => prev || preferredBucketID(bucketSummaries));
      })
      .catch(() => {
        // Degrade gracefully to manual bucket/secret entry if bucket listing is unauthorized.
        if (!cancelled) setBuckets([]);
      })
      .finally(() => {
        // Clear loading indicator once bucket discovery settles.
        if (!cancelled) setLoadingBuckets(false);
      });
    return () => {
      cancelled = true;
    };
  }, [expanded, buckets.length]);

  // Load secret metadata for the selected bucket without ever fetching or exposing plaintext secret values.
  useEffect(() => {
    if (!expanded || !selectedBucketID) {
      setSecrets([]);
      return;
    }
    let cancelled = false;
    setLoadingSecrets(true);
    readBucketContents(selectedBucketID, EMPTY_BUCKET_PAGES, SECRETS_ONLY_ACCESS, "secrets")
      .then((state) => {
        // Ignore superseded bucket reads when switching buckets quickly.
        if (cancelled) return;
        setSecrets(state.secretMetas ?? []);
      })
      .catch(() => {
        // Actors with bucket.use but without credentials.metadata.read fall back cleanly to manual secret naming.
        if (!cancelled) setSecrets([]);
      })
      .finally(() => {
        // Settle secret-list loading state for the active bucket.
        if (!cancelled) setLoadingSecrets(false);
      });
    return () => {
      cancelled = true;
    };
  }, [expanded, selectedBucketID]);

  const options = useMemo(
    () => listEligibleDiscoveryCredentials(secrets, serviceID),
    [secrets, serviceID],
  );

  // Preselect the first eligible credential (preferring the current service's own credential) when opening or switching buckets.
  useEffect(() => {
    if (!expanded) return;
    // Keep any still-valid option or deliberate manual mode selection untouched.
    if (
      selectedOptionKey === MANUAL_OPTION_KEY ||
      (selectedOptionKey && options.some((opt) => opt.optionKey === selectedOptionKey))
    ) {
      return;
    }
    // Select the highest-priority credential automatically when available, otherwise expose manual name input.
    if (options.length > 0) {
      setSelectedOptionKey(options[0].optionKey);
    } else if (!loadingSecrets && selectedBucketID) {
      setSelectedOptionKey(MANUAL_OPTION_KEY);
    }
  }, [expanded, options, selectedOptionKey, loadingSecrets, selectedBucketID]);

  const selectedBucket = buckets.find((bucket) => bucket.id === selectedBucketID);
  const selectedOption = options.find((opt) => opt.optionKey === selectedOptionKey);
  const isManual = selectedOptionKey === MANUAL_OPTION_KEY || (options.length === 0 && !loadingSecrets);

  // Synchronize the resolved wire discovery_auth payload upward whenever selection or collapse state changes.
  useEffect(() => {
    const bucketName = selectedBucket?.name || "default";
    const payload = buildDiscoveryAuthPayload({
      enabled: expanded,
      bucketName,
      secret: isManual ? manualSecretName : selectedOption?.secret,
      serviceID: isManual ? undefined : selectedOption?.serviceID,
      header: headerOverride,
    });
    onChange(payload);
  }, [
    expanded,
    selectedBucket?.name,
    isManual,
    manualSecretName,
    selectedOption?.secret,
    selectedOption?.serviceID,
    headerOverride,
  ]);

  const bucketGroups = useMemo<SearchableOptionGroup[]>(() => {
    // Provide an empty list while loading or when bucket listing is unavailable.
    if (buckets.length === 0) return [];
    return [
      {
        items: buckets.map((bucket) => ({
          value: bucket.id,
          label: formatBucketOptionLabel(bucket),
          badge: bucket.is_default ? "Default" : undefined,
          searchText: bucket.name,
        })),
      },
    ];
  }, [buckets]);

  const credentialGroups = useMemo<SearchableOptionGroup[]>(() => {
    const currentService = options.filter((opt) => opt.group === "current_service");
    const bucketSecrets = options.filter((opt) => opt.group === "bucket_secret");
    const otherServices = options.filter((opt) => opt.group === "other_service");
    const next: SearchableOptionGroup[] = [];
    // Show the current service's credentials at the top so one-click selection works immediately.
    if (currentService.length > 0) {
      next.push({
        label: "This service",
        items: currentService.map((opt) => ({
          value: opt.optionKey,
          label: opt.label,
          searchText: opt.secret,
        })),
      });
    }
    // Group generic bucket secrets separately from service-bound credentials.
    if (bucketSecrets.length > 0) {
      next.push({
        label: "Bucket secrets",
        items: bucketSecrets.map((opt) => ({
          value: opt.optionKey,
          label: opt.label,
          searchText: opt.secret,
        })),
      });
    }
    // Keep other services' single-token credentials searchable below the primary groups.
    if (otherServices.length > 0) {
      next.push({
        label: "Other service credentials",
        items: otherServices.map((opt) => ({
          value: opt.optionKey,
          label: opt.label,
          searchText: opt.secret,
        })),
      });
    }
    return next;
  }, [options]);

  const bucketDisplayLabel = selectedBucket
    ? formatBucketOptionLabel(selectedBucket)
    : loadingBuckets
      ? "Loading buckets…"
      : "default";

  const credentialDisplayLabel = loadingSecrets
    ? "Loading credentials…"
    : isManual
      ? "Enter bucket secret name manually…"
      : selectedOption?.label ?? "Select a credential…";

  const activeBadge = expanded && value
    ? `${value.bucket || "default"} · ${selectedOption ? selectedOption.secret : value.secret}`
    : "Anonymous";

  /** Toggles authenticated discovery on or off, clearing any outbound discovery_auth when collapsed. */
  function toggleExpanded() {
    // Respect parent busy states so credentials cannot change mid-request.
    if (disabled) return;
    setExpanded((prev) => !prev);
  }

  return (
    <div className="rounded-xl border border-slate-200 bg-slate-50/60">
      <button
        type="button"
        aria-expanded={expanded}
        disabled={disabled}
        onClick={toggleExpanded}
        className="flex w-full items-center justify-between gap-3 px-3.5 py-2.5 text-left text-xs cursor-pointer disabled:cursor-not-allowed disabled:opacity-60"
      >
        <span className="flex items-center gap-2 font-medium text-slate-800">
          <KeyRound className="h-3.5 w-3.5 text-slate-500" aria-hidden="true" />
          <span>Discovery authentication</span>
          <span className="font-normal text-slate-400">(optional)</span>
        </span>
        <span className="flex items-center gap-2">
          <span
            className={`rounded-full px-2 py-0.5 text-[11px] font-medium ${
              expanded && value
                ? "bg-emerald-100 text-emerald-800"
                : "bg-slate-200/70 text-slate-600"
            }`}
          >
            {activeBadge}
          </span>
          <ChevronDown
            aria-hidden="true"
            className={`h-3.5 w-3.5 text-slate-400 transition-transform ${expanded ? "rotate-180" : ""}`}
          />
        </span>
      </button>

      {expanded && (
        <div className="space-y-3 border-t border-slate-200/80 px-3.5 py-3 text-xs">
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <SearchableSelectField
              id={`${baseId}-bucket`}
              label="Credential bucket"
              ariaLabel="Discovery credential bucket"
              value={selectedBucketID}
              displayLabel={bucketDisplayLabel}
              searchPlaceholder="Search buckets…"
              emptyLabel="No matching buckets."
              disabled={disabled || loadingBuckets || buckets.length === 0}
              groups={bucketGroups}
              onSelect={(nextBucketID) => {
                setSelectedBucketID(nextBucketID);
                setSelectedOptionKey("");
              }}
            />

            <SearchableSelectField
              id={`${baseId}-credential`}
              label="Credential"
              ariaLabel="Discovery credential"
              value={isManual ? MANUAL_OPTION_KEY : selectedOptionKey}
              displayLabel={credentialDisplayLabel}
              searchPlaceholder="Search credentials…"
              emptyLabel="No matching credentials."
              disabled={disabled || loadingSecrets}
              groups={credentialGroups}
              footerOption={{
                value: MANUAL_OPTION_KEY,
                label: "Enter bucket secret name manually…",
              }}
              onSelect={(nextKey) => setSelectedOptionKey(nextKey)}
            />
          </div>

          {isManual && (
            <label className="block space-y-1 font-medium text-slate-700">
              <span>Bucket secret name</span>
              <input
                type="text"
                value={manualSecretName}
                disabled={disabled}
                onChange={(event) => setManualSecretName(event.target.value)}
                placeholder="STRIPE_MCP_TOKEN"
                className={inputClass}
              />
            </label>
          )}

          <label className="block space-y-1 font-medium text-slate-700">
            <span>
              HTTP header override <span className="font-normal text-slate-400">(optional)</span>
            </span>
            <input
              type="text"
              value={headerOverride}
              disabled={disabled}
              onChange={(event) => setHeaderOverride(event.target.value)}
              placeholder={selectedOption?.defaultHeaderHint ?? "Authorization (Bearer <secret>)"}
              className={inputClass}
            />
          </label>

          <div className="flex flex-wrap items-center justify-between gap-2 text-[11px] text-slate-500">
            <span>Used once by your Local Engine during discovery; never stored in snapshots or plans.</span>
            <a
              href={selectedBucketID ? `/integrations/buckets?bucket=${encodeURIComponent(selectedBucketID)}` : "/integrations/buckets"}
              target="_blank"
              rel="noreferrer"
              className="font-medium text-slate-700 underline underline-offset-2 hover:text-slate-950"
            >
              Manage bucket credentials
            </a>
          </div>
        </div>
      )}
    </div>
  );
}
