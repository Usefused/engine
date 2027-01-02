import { useEffect, useId, useRef, useState, type KeyboardEvent } from "react";
import { ChevronDown, Loader2, X } from "lucide-react";
import { listAppOwningTeams } from "~/lib/app-builder";
import type { AppOwningTeam } from "~/lib/app-builder-contract";

interface OwnerTeamAutocompleteProps {
  value: string;
  disabled?: boolean;
  inputClassName: string;
  onChange: (value: string) => void;
}

/** Filter loaded teams locally by slug or display name so results respond immediately while debounced search runs. */
function filterOwningTeams(teams: AppOwningTeam[], query: string): AppOwningTeam[] {
  const needle = query.trim().toLowerCase();
  // Return all loaded eligible teams when the input is blank so users can browse immediately on focus.
  if (!needle) return teams;
  return teams.filter((team) => team.slug.toLowerCase().includes(needle) || team.name.toLowerCase().includes(needle));
}

/** Step the active option index forward or backward with wrap-around when options are present. */
function moveOptionIndex(current: number, delta: number, count: number): number {
  // Preserve index zero when the filtered list has no options to highlight.
  if (count <= 0) return 0;
  return (current + delta + count) % count;
}

/** Choose a clear empty-state message distinguishing an unmatched search from having no eligible teams yet. */
function emptyTeamsMessage(selectedSlug: string): string {
  // Explain why the list is empty when blank so admins know teams need an app-creating workspace role.
  return selectedSlug.trim() ? "No matching teams" : "No eligible teams yet (assign Builder+ role on Teams)";
}

/** Render the searchable dropdown menu showing eligible owning teams with their display name and slug. */
function OwnerTeamDropdown({
  listboxId,
  teams,
  loading,
  activeIndex,
  selectedSlug,
  onHover,
  onSelect,
}: {
  listboxId: string;
  teams: AppOwningTeam[];
  loading: boolean;
  activeIndex: number;
  selectedSlug: string;
  onHover: (index: number) => void;
  onSelect: (slug: string) => void;
}) {
  return (
    <div
      id={listboxId}
      role="listbox"
      aria-label="Owner team options"
      className="absolute left-0 right-0 top-full z-30 mt-1 max-h-52 overflow-y-auto rounded-lg border border-slate-200 bg-white py-1 shadow-lg"
    >
      {loading && teams.length === 0 ? (
        <div className="flex items-center gap-2 px-3 py-2 text-xs text-slate-400">
          <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
          <span>Loading teams…</span>
        </div>
      ) : teams.length === 0 ? (
        <div className="px-3 py-2 text-xs text-slate-400">{emptyTeamsMessage(selectedSlug)}</div>
      ) : (
        teams.map((team, index) => {
          const highlighted = index === activeIndex;
          const selected = team.slug === selectedSlug.trim();
          return (
            <button
              key={team.id}
              type="button"
              role="option"
              aria-selected={selected}
              onMouseEnter={() => onHover(index)}
              onMouseDown={/** Prevent input blur from closing the list before the clicked team commits. */ (event) => {
                event.preventDefault();
                onSelect(team.slug);
              }}
              className={`flex w-full items-center justify-between gap-2 px-3 py-2 text-left text-xs transition-colors ${highlighted ? "bg-violet-50 text-slate-950" : "text-slate-700 hover:bg-slate-50"}`}
            >
              <span className="min-w-0 truncate font-medium">{team.name}</span>
              <span className="shrink-0 font-mono text-[11px] text-slate-400">{team.slug}</span>
            </button>
          );
        })
      )}
    </div>
  );
}

/** Searchable owner-team combobox backed by Engine's appOwningTeams GraphQL query with keyboard navigation and clear control. */
export function OwnerTeamAutocomplete({ value, disabled = false, inputClassName, onChange }: OwnerTeamAutocompleteProps) {
  const listboxId = useId();
  const [open, setOpen] = useState(false);
  const [teams, setTeams] = useState<AppOwningTeam[]>([]);
  const [loading, setLoading] = useState(false);
  const [activeIndex, setActiveIndex] = useState(0);
  const requestSeq = useRef(0);
  const hasLoadedOnce = useRef(false);

  // Query eligible owning teams whenever the dropdown opens or the user types a new filter.
  useEffect(() => {
    // Avoid background network work while the combobox is closed or locked on a successor version.
    if (!open || disabled) return;
    let active = true;
    const seq = ++requestSeq.current;
    const query = value.trim();
    /** Fetch matching eligible owning teams while discarding superseded responses. */
    const runSearch = () => {
      setLoading(true);
      void listAppOwningTeams(query, 50, 0)
        .then((page) => {
          // Ignore superseded responses so older searches cannot overwrite newer typing.
          if (active && seq === requestSeq.current) {
            hasLoadedOnce.current = true;
            setTeams(page.items ?? []);
            setActiveIndex(0);
          }
        })
        .catch(() => {
          // Keep any previously loaded options usable if a transient search fails.
        })
        .finally(() => {
          if (active && seq === requestSeq.current) setLoading(false);
        });
    };
    // Fetch immediately on first open, then debounce subsequent typing to avoid redundant GraphQL calls.
    if (!hasLoadedOnce.current) {
      runSearch();
      return () => { active = false; };
    }
    const timer = window.setTimeout(runSearch, 150);
    return () => { active = false; window.clearTimeout(timer); };
  }, [open, disabled, value]);

  const filtered = filterOwningTeams(teams, value);

  /** Commit a chosen team slug and close the suggestion list cleanly. */
  function selectTeam(slug: string) {
    onChange(slug);
    setOpen(false);
  }

  /** Advance highlight on arrow navigation and open the suggestion list on ArrowDown when closed. */
  function handleArrowKey(event: KeyboardEvent<HTMLInputElement>, delta: number) {
    event.preventDefault();
    // Opening on ArrowDown lets keyboard users browse eligible teams without typing first.
    if (!open) {
      if (delta > 0) setOpen(true);
      return;
    }
    setActiveIndex((prev) => moveOptionIndex(prev, delta, filtered.length));
  }

  /** Support keyboard navigation, Enter selection, and Escape dismissal without trapping ordinary typing. */
  function handleKeyDown(event: KeyboardEvent<HTMLInputElement>) {
    // Route combobox navigation keys while leaving standard text editing untouched.
    switch (event.key) {
      case "Escape":
        setOpen(false);
        return;
      case "ArrowDown":
        handleArrowKey(event, 1);
        return;
      case "ArrowUp":
        handleArrowKey(event, -1);
        return;
      case "Enter": {
        const chosen = open ? filtered[activeIndex] : undefined;
        // Commit the highlighted option only while the suggestion list is open.
        if (chosen) {
          event.preventDefault();
          selectTeam(chosen.slug);
        }
        return;
      }
      default:
        return;
    }
  }

  return (
    <div className="relative min-w-0">
      <input
        role="combobox"
        aria-expanded={open && !disabled}
        aria-autocomplete="list"
        aria-controls={open && !disabled ? listboxId : undefined}
        disabled={disabled}
        value={value}
        placeholder="Search or choose team"
        onFocus={() => setOpen(true)}
        onBlur={() => setOpen(false)}
        onKeyDown={handleKeyDown}
        onChange={(event) => {
          onChange(event.target.value);
          // Re-open suggestions whenever the user edits the team filter.
          if (!open) setOpen(true);
        }}
        className={`${inputClassName} pr-8`}
      />
      {/* Offer a one-click clear button when an optional team is selected and the field is editable. */}
      {value && !disabled ? (
        <button
          type="button"
          aria-label="Clear owner team"
          onMouseDown={/** Clear without blurring before the click fires. */ (event) => {
            event.preventDefault();
            onChange("");
          }}
          className="absolute right-2 top-1/2 -translate-y-1/2 rounded p-0.5 text-slate-400 hover:bg-slate-100 hover:text-slate-600"
        >
          <X className="h-3.5 w-3.5" aria-hidden="true" />
        </button>
      ) : (
        <ChevronDown className="pointer-events-none absolute right-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-slate-400" aria-hidden="true" />
      )}
      {open && !disabled && (
        <OwnerTeamDropdown
          listboxId={listboxId}
          teams={filtered}
          loading={loading}
          activeIndex={activeIndex}
          selectedSlug={value}
          onHover={setActiveIndex}
          onSelect={selectTeam}
        />
      )}
    </div>
  );
}
