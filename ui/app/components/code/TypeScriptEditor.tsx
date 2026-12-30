import { RequiredIndicator } from "~/components/forms/FieldLabel";
import { useEffect, useLayoutEffect, useMemo, useRef, useState, type CSSProperties, type UIEvent, type KeyboardEvent, type RefObject, type MutableRefObject, type ReactNode, type ClipboardEvent } from "react";
import { Loader2, Redo2, Undo2 } from "lucide-react";
import { diffCode, codeDiffContext } from "~/lib/code-diff";
import { classifyCodeEditKind, codeHistoryShortcut, createCodeHistory, recordCodeEdit, redoCodeHistory, syncExternalCodeValue, undoCodeHistory, type CodeEditKind, type CodeSelection } from "~/lib/code-history";
import { indentCode } from "~/lib/code-indentation";
import { applyFusedCallCompletion, detectFusedCallContext, filterFusedCallSuggestions, insertFusedCallSnippetAtCursor, type FusedCallContext, type FusedCallSuggestion } from "~/lib/fused-call-autocomplete";
import SyntaxHighlighter from "react-syntax-highlighter/dist/esm/prism-light.js";
import yaml from "react-syntax-highlighter/dist/esm/languages/prism/yaml.js";
import json from "react-syntax-highlighter/dist/esm/languages/prism/json.js";
import typescript from "react-syntax-highlighter/dist/esm/languages/prism/typescript.js";

// Register only the authoring languages used by Fused instead of the complete syntax bundle.
SyntaxHighlighter.registerLanguage("yaml", yaml);
SyntaxHighlighter.registerLanguage("typescript", typescript);
SyntaxHighlighter.registerLanguage("json", json);

const tokenStyles: Record<string, CSSProperties> = {
  comment: { color: "#64748b" },
  prolog: { color: "#64748b" },
  keyword: { color: "#7c3aed" },
  string: { color: "#047857" },
  number: { color: "#b45309" },
  boolean: { color: "#b45309" },
  function: { color: "#2563eb" },
  "class-name": { color: "#0e7490" },
  operator: { color: "#475569" },
  punctuation: { color: "#64748b" },
  property: { color: "#334155" },
};
const textMetrics: CSSProperties = {
  fontFamily: 'ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, "Liberation Mono", monospace',
  fontSize: 12,
  lineHeight: "22px",
  letterSpacing: "normal",
  tabSize: 2,
  whiteSpace: "pre",
  overflowWrap: "normal",
  wordBreak: "normal",
};

export interface TypeScriptEditorHandle {
  /** Inserts or completes a `fused.call("<service>:<operation>", ...)` at the active caret as one undoable edit. */
  insertCall: (item: FusedCallSuggestion) => void;
}

interface TypeScriptEditorProps {
  id: string;
  value: string;
  baseline?: string;
  onChange: (value: string) => void;
  disabled?: boolean;
  required?: boolean;
  language?: "typescript" | "yaml" | "json";
  validationMessage?: string;
  describedBy?: string;
  label?: string;
  filename?: string;
  placeholder?: string;
  compact?: boolean;
  headerActions?: ReactNode;
  formatPastedSource?: (source: string) => string;
  callCompletions?: FusedCallSuggestion[];
  onSearchCallCompletions?: (query: string) => void;
  loadingCompletions?: boolean;
  editorHandleRef?: MutableRefObject<TypeScriptEditorHandle | null>;
}

/** Resolves language-specific display chrome without branching across the main editor render body. */
function editorPresentation(options: {
  language: "typescript" | "yaml" | "json";
  label?: string;
  filename?: string;
  placeholder?: string;
  compact?: boolean;
}) {
  const byLanguage = {
    typescript: { label: "TypeScript source", filename: "app.ts", placeholder: "Generated TypeScript will appear here…", badge: "TS", langLabel: "TypeScript", compactDefault: false },
    yaml: { label: "YAML configuration", filename: "app.yaml", placeholder: "App configuration…", badge: "YML", langLabel: "YAML", compactDefault: false },
    json: { label: "Input JSON", filename: "input.json", placeholder: "Enter the app input as JSON…", badge: "{}", langLabel: "JSON", compactDefault: true },
  }[options.language];
  return {
    label: options.label ?? byLanguage.label,
    filename: options.filename ?? byLanguage.filename,
    placeholder: options.placeholder ?? byLanguage.placeholder,
    badge: byLanguage.badge,
    langLabel: byLanguage.langLabel,
    heightClassName: options.compact || byLanguage.compactDefault ? "h-64" : "h-96",
  };
}

/** Maps HTTP method labels to compact semantic badge styles inside operation autocomplete rows. */
function methodBadgeClass(method?: string): string {
  switch ((method ?? "").toUpperCase()) {
    case "GET":
      return "bg-emerald-50 text-emerald-700";
    case "POST":
      return "bg-blue-50 text-blue-700";
    case "PUT":
    case "PATCH":
      return "bg-amber-50 text-amber-700";
    case "DELETE":
      return "bg-red-50 text-red-700";
    default:
      return "bg-slate-100 text-slate-600";
  }
}

/** Computes a clamped vertical pixel offset inside the editor viewport for the floating completion popover. */
function popoverTopOffset(source: string, tokenStart: number, scrollTop: number): number {
  const lineIndex = source.slice(0, tokenStart).split("\n").length - 1;
  // Anchor just beneath the active 22px line while staying inside the visible editor frame.
  const rawTop = 16 + (lineIndex + 1) * 22 - scrollTop + 4;
  return Math.max(8, Math.min(rawTop, 168));
}

/** Detects an unmodified Tab/Shift+Tab press intended to adjust code indentation rather than move focus. */
function isTabIndentKey(event: KeyboardEvent<HTMLTextAreaElement>, releaseTab: boolean): boolean {
  // Preserve platform shortcuts and focus navigation immediately after Escape.
  return event.key === "Tab" && !releaseTab && !event.ctrlKey && !event.metaKey && !event.altKey;
}

/** Detects an unmodified Enter or Tab key intended to accept the highlighted inline completion. */
function isCompletionAcceptKey(event: KeyboardEvent<HTMLTextAreaElement>): boolean {
  return (event.key === "Enter" || event.key === "Tab") && !event.shiftKey && !event.ctrlKey && !event.metaKey && !event.altKey;
}

/** Detects explicit Ctrl+Space activation for inline `fused.call(...)` completions. */
function isCtrlSpaceKey(event: KeyboardEvent<HTMLTextAreaElement>): boolean {
  return event.ctrlKey && !event.metaKey && !event.altKey && (event.key === " " || event.code === "Space");
}

/** Captures the active caret or selection range when the target exposes DOM selection indices. */
function readTextareaSelection(element: HTMLTextAreaElement): CodeSelection | null {
  // Synthetic change targets in tests may omit selection fields; fall back gracefully without dropping the edit.
  if (typeof element.selectionStart !== "number" || typeof element.selectionEnd !== "number") return null;
  return { start: element.selectionStart, end: element.selectionEnd, direction: element.selectionDirection ?? "none" };
}

/** Manages controlled undo/redo history so Tab indentation, typing, and external sync edits remain reversible. */
function useCodeHistory(
  value: string,
  disabled: boolean | undefined,
  onChange: (value: string) => void,
  textarea: RefObject<HTMLTextAreaElement | null>,
  pendingSelection: { current: CodeSelection | null },
) {
  const [history, setHistory] = useState(() => createCodeHistory(value));
  const historyRef = useRef(history);
  const lastSelection = useRef<CodeSelection | null>(null);

  // Capture external updates (such as Config tab sync or assistant revisions) as discrete undoable snapshots.
  useEffect(() => {
    if (value === historyRef.current.present.value) return;
    const next = syncExternalCodeValue(historyRef.current, value);
    historyRef.current = next;
    setHistory(next);
  }, [value]);

  /** Records a direct editor mutation onto the undo stack while tracking its before/after selection. */
  function record(nextValue: string, kind: CodeEditKind, beforeSelection: CodeSelection | null, afterSelection: CodeSelection | null) {
    const next = recordCodeEdit(historyRef.current, nextValue, { kind, now: Date.now(), beforeSelection, afterSelection });
    historyRef.current = next;
    lastSelection.current = afterSelection;
    setHistory(next);
  }

  /** Applies one undo or redo transition, restoring caret selection and optionally returning focus to the editor. */
  function apply(direction: "undo" | "redo", restoreFocus = false) {
    // Locked editors cannot mutate code through toolbar clicks or keyboard shortcuts.
    if (disabled) return;
    const result = direction === "undo" ? undoCodeHistory(historyRef.current) : redoCodeHistory(historyRef.current);
    // Avoid emitting redundant onChange calls when already at the end of the stack.
    if (!result.changed) return;
    historyRef.current = result.history;
    setHistory(result.history);
    // Restore the saved caret/selection range once React commits the controlled text.
    if (result.history.present.selection) {
      pendingSelection.current = result.history.present.selection;
      lastSelection.current = result.history.present.selection;
    }
    onChange(result.history.present.value);
    // Return focus to the textarea after toolbar clicks so typing can continue immediately.
    if (restoreFocus) textarea.current?.focus();
  }

  /** Tracks the latest textarea selection so typing edits capture the pre-edit caret for accurate undo. */
  function trackSelection(element: HTMLTextAreaElement) {
    lastSelection.current = readTextareaSelection(element);
  }

  return {
    canUndo: history.past.length > 0,
    canRedo: history.future.length > 0,
    currentValue: () => historyRef.current.present.value,
    lastSelection: () => lastSelection.current,
    record,
    apply,
    trackSelection,
  };
}

/** Manages inline `fused.call("` autocomplete state, keyboard selection, and imperative click-to-insert edits. */
function useCallCompletionController(options: {
  enabled: boolean;
  value: string;
  disabled?: boolean;
  reviewing: boolean;
  setReview: (review: boolean) => void;
  callCompletions?: FusedCallSuggestion[];
  onSearchCallCompletions?: (query: string) => void;
  onChange: (value: string) => void;
  textarea: RefObject<HTMLTextAreaElement | null>;
  pendingSelection: { current: CodeSelection | null };
  history: ReturnType<typeof useCodeHistory>;
  editorHandleRef?: MutableRefObject<TypeScriptEditorHandle | null>;
}) {
  const { enabled, value, disabled, reviewing, setReview, callCompletions, onSearchCallCompletions, onChange, textarea, pendingSelection, history, editorHandleRef } = options;
  const [callContext, setCallContext] = useState<FusedCallContext | null>(null);
  const [dismissedTokenStart, setDismissedTokenStart] = useState<number | null>(null);
  const [activeIndex, setActiveIndex] = useState(0);
  const lastSearchedQuery = useRef<string | null>(null);

  const popoverOpen = enabled && !disabled && !reviewing && Boolean(callContext) && dismissedTokenStart !== callContext?.tokenStart;
  const suggestions = useMemo(
    () => (popoverOpen && callContext ? filterFusedCallSuggestions(callCompletions ?? [], callContext.query, 10) : []),
    [popoverOpen, callContext, callCompletions],
  );

  // Notify the parent search provider whenever the inline `fused.call("` query text changes.
  useEffect(() => {
    if (!popoverOpen || !callContext || !onSearchCallCompletions) {
      lastSearchedQuery.current = null;
      return;
    }
    if (lastSearchedQuery.current === callContext.query) return;
    lastSearchedQuery.current = callContext.query;
    onSearchCallCompletions(callContext.query);
  }, [popoverOpen, callContext?.query, onSearchCallCompletions]);

  // Reset highlighted option to the top-ranked match whenever results change.
  useEffect(() => { setActiveIndex(0); }, [callContext?.query, suggestions.length]);

  /** Commits one completion or snippet insertion onto the undo stack and moves focus back to the editor. */
  function commitCallEdit(beforeSelection: CodeSelection | null, nextValue: string, nextSelection: CodeSelection) {
    pendingSelection.current = nextSelection;
    history.record(nextValue, "discrete", beforeSelection, nextSelection);
    setCallContext(null);
    setDismissedTokenStart(null);
    onChange(nextValue);
    textarea.current?.focus();
  }

  /** Refreshes inline `fused.call("` detection from the active buffer and caret offset. */
  function syncContext(sourceText: string, cursor: number | null, forceOpen = false) {
    if (!enabled || disabled || cursor === null) {
      setCallContext(null);
      return;
    }
    const detected = detectFusedCallContext(sourceText, cursor, forceOpen);
    if (!detected) {
      setCallContext(null);
      setDismissedTokenStart(null);
      return;
    }
    if (forceOpen) setDismissedTokenStart(null);
    setCallContext(detected);
  }

  /** Applies one inline completion as a single discrete undoable edit. */
  function applySuggestion(item: FusedCallSuggestion) {
    if (disabled || !callContext) return;
    const before = textarea.current ? readTextareaSelection(textarea.current) : history.lastSelection();
    const edit = applyFusedCallCompletion(value, callContext, item);
    commitCallEdit(before, edit.nextValue, edit.nextSelection);
  }

  /** Reopens or opens inline completions when the author presses Ctrl+Space inside `fused.call(...)`. */
  function tryOpenWithCtrlSpace(event: KeyboardEvent<HTMLTextAreaElement>): boolean {
    if (!enabled || disabled || reviewing || !isCtrlSpaceKey(event)) return false;
    const sel = readTextareaSelection(event.currentTarget);
    const detected = sel ? detectFusedCallContext(value, sel.start, true) : null;
    if (!detected) return false;
    event.preventDefault();
    setDismissedTokenStart(null);
    setCallContext(detected);
    return true;
  }

  /** Handles Ctrl+Space and popover navigation keys, returning true when the event was consumed. */
  function handleKeyDown(event: KeyboardEvent<HTMLTextAreaElement>): boolean {
    if (tryOpenWithCtrlSpace(event)) return true;
    if (!popoverOpen || !callContext) return false;
    if (event.key === "Escape") {
      event.preventDefault();
      setDismissedTokenStart(callContext.tokenStart);
      return true;
    }
    if (suggestions.length === 0) return false;
    if (event.key === "ArrowDown" || event.key === "ArrowUp") {
      event.preventDefault();
      setActiveIndex((index) => (index + (event.key === "ArrowDown" ? 1 : -1) + suggestions.length) % suggestions.length);
      return true;
    }
    if (!isCompletionAcceptKey(event)) return false;
    event.preventDefault();
    applySuggestion(suggestions[Math.min(activeIndex, suggestions.length - 1)]);
    return true;
  }

  // Expose imperative click-to-insert on the shared handle so external quick-search bars share undo history.
  if (editorHandleRef) {
    editorHandleRef.current = {
      /** Inserts a call snippet at the caret, or completes in place when caret already sits inside `fused.call("`. */
      insertCall(item: FusedCallSuggestion) {
        if (disabled) return;
        const currentSel = (textarea.current ? readTextareaSelection(textarea.current) : null)
          ?? history.lastSelection()
          ?? { start: value.length, end: value.length, direction: "none" as const };
        if (reviewing) setReview(false);
        const activeCtx = currentSel.start === currentSel.end ? detectFusedCallContext(value, currentSel.start) : null;
        const edit = activeCtx
          ? applyFusedCallCompletion(value, activeCtx, item)
          : insertFusedCallSnippetAtCursor(value, currentSel.start, currentSel.end, item);
        commitCallEdit(currentSel, edit.nextValue, edit.nextSelection);
      },
    };
  }

  return { popoverOpen, callContext, suggestions, activeIndex, setActiveIndex, syncContext, applySuggestion, handleKeyDown };
}

/** Renders compact Undo/Redo controls beside the change-review action in the editor header. */
function HistoryButtons({ canUndo, canRedo, disabled, onUndo, onRedo }: {
  canUndo: boolean; canRedo: boolean; disabled?: boolean; onUndo: () => void; onRedo: () => void;
}) {
  const buttonStyle = "inline-flex items-center justify-center rounded-md p-1 text-slate-600 hover:bg-slate-200 focus-visible:outline-slate-950 disabled:cursor-not-allowed disabled:opacity-35 disabled:hover:bg-transparent";
  return <div className="flex items-center gap-0.5" role="group" aria-label="Edit history">
    <button type="button" aria-label="Undo" title="Undo (⌘Z / Ctrl+Z)" disabled={Boolean(disabled) || !canUndo} onClick={onUndo} className={buttonStyle}><Undo2 className="h-3.5 w-3.5" aria-hidden="true" /></button>
    <button type="button" aria-label="Redo" title="Redo (⇧⌘Z / Ctrl+Y)" disabled={Boolean(disabled) || !canRedo} onClick={onRedo} className={buttonStyle}><Redo2 className="h-3.5 w-3.5" aria-hidden="true" /></button>
  </div>;
}

/** Renders read-only line-level change review separately from the live editable textarea. */
function CodeReviewPane({ label, rows }: { label: string; rows: ReturnType<typeof codeDiffContext> }) {
  return <div role="region" aria-label={`${label} changes`} tabIndex={0} className="h-96 overflow-auto text-slate-800" style={textMetrics}>
    <div className="min-w-full w-max py-3">
      {rows.map((line, index) => line.kind === "gap" ? <div key={index} className="bg-slate-50 px-4 py-1 text-xs text-slate-400">{line.count} unchanged lines</div> : <div key={index} className={`flex min-w-full ${line.kind === "added" ? "bg-green-100" : line.kind === "removed" ? "bg-red-100" : ""}`}>
        <span aria-hidden="true" className="sticky left-0 flex shrink-0 bg-inherit text-right text-slate-500"><span className="w-10 pr-2">{line.oldLine}</span><span className="w-10 pr-2">{line.newLine}</span><span className={`w-6 text-center font-semibold ${line.kind === "added" ? "text-green-700" : "text-red-700"}`}>{line.kind === "added" ? "+" : line.kind === "removed" ? "−" : " "}</span></span>
        <span className="sr-only">{line.kind}: </span><code className="pr-4">{line.text || " "}</code>
      </div>)}
    </div>
  </div>;
}

/** Renders the floating inline `fused.call("` operation completion popover inside the editor frame. */
function CallCompletionPopover({
  query,
  suggestions,
  activeIndex,
  loading,
  top,
  onSelect,
  onHover,
}: {
  query: string;
  suggestions: FusedCallSuggestion[];
  activeIndex: number;
  loading?: boolean;
  top: number;
  onSelect: (item: FusedCallSuggestion) => void;
  onHover: (index: number) => void;
}) {
  return (
    <div
      role="listbox"
      aria-label="Workspace operation completions"
      style={{ top }}
      className="absolute left-12 right-4 z-30 max-w-xl overflow-hidden rounded-lg border border-slate-200 bg-white font-sans shadow-lg"
    >
      <div className="flex items-center justify-between gap-2 border-b border-slate-100 bg-slate-50 px-3 py-1.5 text-[11px] text-slate-500">
        <span className="truncate font-mono text-slate-600">fused.call(&quot;{query}&quot;)</span>
        {/* Indicate active Registry search without blocking already-available local suggestions. */}
        {loading && (
          <span className="inline-flex shrink-0 items-center gap-1 text-slate-400">
            <Loader2 className="h-3 w-3 animate-spin" aria-hidden="true" />
            Searching…
          </span>
        )}
      </div>
      {suggestions.length > 0 ? (
        <div className="max-h-44 overflow-y-auto py-1">
          {suggestions.map((item, index) => {
            const active = index === activeIndex;
            return (
              <button
                key={item.callId}
                type="button"
                role="option"
                aria-selected={active}
                onMouseDown={/** Keep focus on the textarea so caret restoration stays seamless on click. */ (event) => event.preventDefault()}
                onMouseEnter={() => onHover(index)}
                onClick={() => onSelect(item)}
                className={`flex w-full items-start justify-between gap-2 px-3 py-1.5 text-left transition-colors ${active ? "bg-violet-50 text-slate-950" : "text-slate-700 hover:bg-slate-50"}`}
              >
                <div className="min-w-0 flex-1">
                  <div className="flex items-center gap-1.5">
                    <span className="truncate font-mono text-xs font-medium text-slate-900">{item.callId}</span>
                    {item.selected && <span className="shrink-0 rounded bg-violet-100 px-1.5 py-0.5 text-[10px] font-medium text-violet-700">Selected</span>}
                    {item.deprecated && <span className="shrink-0 rounded bg-amber-100 px-1.5 py-0.5 text-[10px] font-medium text-amber-800">Deprecated</span>}
                  </div>
                  {(item.path || item.description) && (
                    <p className="mt-0.5 truncate text-[11px] text-slate-500">
                      {item.path && <span className="font-mono text-slate-600">{item.path}</span>}
                      {item.path && item.description && " · "}
                      {item.description}
                    </p>
                  )}
                </div>
                {item.method && (
                  <span className={`mt-0.5 shrink-0 rounded px-1.5 py-0.5 font-mono text-[10px] font-semibold uppercase ${methodBadgeClass(item.method)}`}>
                    {item.method}
                  </span>
                )}
              </button>
            );
          })}
        </div>
      ) : (
        <p className="px-3 py-2.5 text-xs text-slate-500">
          {loading ? "Searching workspace operations…" : 'No matching operations. Try "service:", "service:op", or a description.'}
        </p>
      )}
      <div className="border-t border-slate-100 bg-slate-50 px-3 py-1 text-[10px] text-slate-400">
        ↑↓ navigate · Enter or Tab insert · Esc dismiss
      </div>
    </div>
  );
}

/** Renders the editor header bar with file badge, undo/redo controls, diff toggle, and optional actions. */
function EditorHeaderBar({
  presentation,
  required,
  disabled,
  canUndo,
  canRedo,
  hasChanges,
  reviewing,
  addedCount,
  removedCount,
  headerActions,
  onUndo,
  onRedo,
  onToggleReview,
}: {
  presentation: ReturnType<typeof editorPresentation>;
  required?: boolean;
  disabled?: boolean;
  canUndo: boolean;
  canRedo: boolean;
  hasChanges: boolean;
  reviewing: boolean;
  addedCount: number;
  removedCount: number;
  headerActions?: ReactNode;
  onUndo: () => void;
  onRedo: () => void;
  onToggleReview: () => void;
}) {
  return (
    <div className="flex flex-wrap items-center justify-between gap-2 border-b border-slate-200 bg-slate-50 px-4 py-2.5">
      <div className="flex min-w-0 items-center gap-2.5"><span aria-hidden="true" className="rounded bg-blue-600 px-1 py-0.5 text-[10px] font-bold leading-none text-white">{presentation.badge}</span><span className="truncate font-mono text-xs font-medium text-slate-700">{presentation.filename}</span><RequiredIndicator required={required} /></div>
      <div className="flex flex-wrap items-center gap-2">
        <HistoryButtons canUndo={canUndo} canRedo={canRedo} disabled={disabled} onUndo={onUndo} onRedo={onRedo} />
        {hasChanges ? <button type="button" aria-pressed={reviewing} onClick={onToggleReview} className="flex items-center gap-2 rounded-md px-2 py-1 text-xs font-medium text-slate-600 hover:bg-slate-200 focus-visible:outline-slate-950"><span>{reviewing ? "Back to editing" : "Review changes"}</span><span className="text-green-700">+{addedCount}</span><span className="text-red-700">−{removedCount}</span></button> : !headerActions && <span className="text-xs font-normal text-slate-400">{presentation.langLabel}</span>}
        {headerActions}
      </div>
    </div>
  );
}

/** Computes line diff metadata for optional baseline change review. */
function useCodeChangeSummary(baseline: string | undefined, value: string, review: boolean) {
  const changes = useMemo(() => (baseline === undefined ? [] : diffCode(baseline, value)), [baseline, value]);
  const addedLines = useMemo(() => new Set(changes.filter((line) => line.kind === "added").map((line) => line.newLine)), [changes]);
  const removedCount = changes.filter((line) => line.kind === "removed").length;
  const reviewRows = useMemo(() => codeDiffContext(changes), [changes]);
  const hasChanges = addedLines.size > 0 || removedCount > 0;
  return { addedLines, removedCount, reviewRows, hasChanges, reviewing: review && hasChanges };
}

/** Builds the editor footer help copy reflecting diff review mode and optional completion shortcut. */
function editorHelpCopy(reviewing: boolean, autocompleteEnabled: boolean): string {
  if (reviewing) return "Changes since this editor was opened · removed lines are not included in your app";
  const completionHint = autocompleteEnabled ? " · Ctrl+Space completions" : "";
  return `Tab to indent · Shift+Tab to outdent · ⌘Z / Ctrl+Z to undo${completionHint} · Esc then Tab to leave`;
}

/** Determines whether inline `fused.call("` completion should activate for this editor instance. */
function isCallAutocompleteEnabled(
  language: "typescript" | "yaml" | "json",
  callCompletions?: FusedCallSuggestion[],
  onSearchCallCompletions?: (query: string) => void,
): boolean {
  return language === "typescript" && (callCompletions !== undefined || onSearchCallCompletions !== undefined);
}

/** Shares native editing and line-level change review without mixing removed text into the authored value. */
export function TypeScriptEditor({ id, value, baseline, onChange, disabled, required, language = "typescript", validationMessage = "", describedBy, label: labelOverride, filename, placeholder, compact, headerActions, formatPastedSource, callCompletions, onSearchCallCompletions, loadingCompletions, editorHandleRef }: TypeScriptEditorProps) {
  const presentation = editorPresentation({ language, label: labelOverride, filename, placeholder, compact });
  const textarea = useRef<HTMLTextAreaElement>(null);
  const pendingSelection = useRef<CodeSelection | null>(null);
  const escapeTab = useRef(false);
  const highlight = useRef<HTMLDivElement>(null);
  const gutter = useRef<HTMLDivElement>(null);
  const [review, setReview] = useState(false);
  const history = useCodeHistory(value, disabled, onChange, textarea, pendingSelection);
  // Enable inline fused.call(" autocomplete strictly for TypeScript editors that opt into completion props.
  const autocompleteEnabled = isCallAutocompleteEnabled(language, callCompletions, onSearchCallCompletions);
  const diff = useCodeChangeSummary(baseline, value, review);
  const lineCount = value.split("\n").length;

  const completions = useCallCompletionController({
    enabled: autocompleteEnabled,
    value,
    disabled,
    reviewing: diff.reviewing,
    setReview,
    callCompletions,
    onSearchCallCompletions,
    onChange,
    textarea,
    pendingSelection,
    history,
    editorHandleRef,
  });

  // The highlighter needs line numbering enabled to supply line indices; our synchronized gutter renders the numbers.
  const highlighted = useMemo(() => <SyntaxHighlighter showLineNumbers lineNumberStyle={{ display: "none" }} wrapLines lineProps={(lineNumber) => ({ style: { display: "block", backgroundColor: diff.addedLines.has(lineNumber) ? "#dcfce7" : undefined } })} language={language} style={tokenStyles} customStyle={{ ...textMetrics, margin: 0, padding: "16px 16px 16px 56px", border: 0, background: "transparent", overflow: "visible", minHeight: "100%", minWidth: "100%", width: "max-content" }} codeTagProps={{ style: textMetrics }}>{`${value} `}</SyntaxHighlighter>, [value, language, diff.addedLines]);

  // Native validity prevents the outer form from submitting malformed or schema-invalid input.
  useLayoutEffect(() => { textarea.current?.setCustomValidity(validationMessage); }, [validationMessage]);

  // Restore selection after React commits the controlled value, including backward block selections.
  useLayoutEffect(() => {
    const selection = pendingSelection.current;
    // Ordinary edits retain the browser's native caret behavior.
    if (selection && textarea.current) {
      textarea.current.setSelectionRange(selection.start, selection.end, selection.direction);
      pendingSelection.current = null;
    }
  }, [value]);

  /** Both decorative layers follow the textarea's native scroll so caret and tokens stay aligned. */
  function syncScroll(event: UIEvent<HTMLTextAreaElement>) {
    const { scrollTop, scrollLeft } = event.currentTarget;
    if (highlight.current) { highlight.current.scrollTop = scrollTop; highlight.current.scrollLeft = scrollLeft; }
    if (gutter.current) gutter.current.scrollTop = scrollTop;
  }

  /** Passes every edit through undo history and parent state while updating inline autocomplete context. */
  function updateSource(event: React.ChangeEvent<HTMLTextAreaElement>) {
    const element = event.target;
    const nextValue = element.value;
    const afterSelection = readTextareaSelection(element);
    history.record(nextValue, classifyCodeEditKind(history.currentValue(), nextValue), history.lastSelection(), afterSelection);
    onChange(nextValue);
    completions.syncContext(nextValue, afterSelection ? afterSelection.start : null);
  }

  /** Format a completed pasted document as one undoable edit without reformatting ordinary keystrokes. */
  function handlePaste(event: ClipboardEvent<HTMLTextAreaElement>) {
    if (!formatPastedSource || disabled) return;
    const element = event.currentTarget;
    const source = value.slice(0, element.selectionStart) + event.clipboardData.getData("text/plain") + value.slice(element.selectionEnd);
    const formatted = formatPastedSource(source);
    if (formatted === source) return;
    event.preventDefault();
    const selection: CodeSelection = { start: formatted.length, end: formatted.length, direction: "none" };
    pendingSelection.current = selection;
    history.record(formatted, "discrete", readTextareaSelection(element), selection);
    onChange(formatted);
  }

  /** Handles inline autocomplete keys, undo/redo, and Tab indentation while Escape then Tab leaves the editor. */
  function handleKeyDown(event: KeyboardEvent<HTMLTextAreaElement>) {
    // Allow autocomplete keys to intercept Ctrl+Space, arrows, Enter/Tab, and popover Escape first.
    if (completions.handleKeyDown(event)) return;
    // Release the next Tab so keyboard-only users are never trapped in source editing.
    if (event.key === "Escape") { escapeTab.current = true; return; }
    const releaseTab = escapeTab.current;
    escapeTab.current = false;
    // IME composition and disabled editors must never run custom keyboard mutations.
    if (event.nativeEvent.isComposing || disabled) return;
    const shortcut = codeHistoryShortcut(event);
    if (shortcut) { event.preventDefault(); history.apply(shortcut); return; }
    if (!isTabIndentKey(event, releaseTab)) return;
    event.preventDefault();
    const element = event.currentTarget;
    const edit = indentCode(value, element.selectionStart, element.selectionEnd, event.shiftKey);
    if (edit.value === value) return;
    const afterSelection: CodeSelection = { start: edit.start, end: edit.end, direction: element.selectionDirection };
    pendingSelection.current = afterSelection;
    history.record(edit.value, "discrete", readTextareaSelection(element), afterSelection);
    onChange(edit.value);
  }

  return <div className="overflow-hidden rounded-xl border border-slate-200 bg-white shadow-sm focus-within:border-violet-300 focus-within:ring-2 focus-within:ring-violet-100">
    <EditorHeaderBar
      presentation={presentation}
      required={required}
      disabled={disabled}
      canUndo={history.canUndo}
      canRedo={history.canRedo}
      hasChanges={diff.hasChanges}
      reviewing={diff.reviewing}
      addedCount={diff.addedLines.size}
      removedCount={diff.removedCount}
      headerActions={headerActions}
      onUndo={/** Reverts the last source edit and returns focus when editing. */ () => history.apply("undo", !diff.reviewing)}
      onRedo={/** Reapplies the next undone source edit and returns focus when editing. */ () => history.apply("redo", !diff.reviewing)}
      onToggleReview={() => setReview(!review)}
    />
    {diff.reviewing && <CodeReviewPane label={presentation.label} rows={diff.reviewRows} />}
    <div hidden={diff.reviewing} className={`fused-typescript-editor relative ${presentation.heightClassName} text-slate-800`} style={textMetrics}>
      <div ref={highlight} aria-hidden="true" className="fused-code-highlight pointer-events-none absolute inset-0 overflow-hidden">{highlighted}</div>
      <div ref={gutter} aria-hidden="true" className="fused-code-highlight pointer-events-none absolute inset-y-0 left-0 z-10 w-10 overflow-hidden border-r border-slate-100 bg-slate-50 text-right text-slate-400"><pre className="m-0 py-4 pr-2" style={textMetrics}>{Array.from({ length: lineCount }, (_, index) => index + 1).join("\n")}</pre></div>
      <textarea ref={textarea} id={id} aria-label={presentation.label} aria-describedby={`${id}-help ${describedBy ?? ""}`} aria-invalid={Boolean(validationMessage)} onKeyDown={handleKeyDown} onPaste={handlePaste} onSelect={/** Tracks caret movement for undo selection and inline fused.call(" autocomplete context. */ (event) => { history.trackSelection(event.currentTarget); const sel = readTextareaSelection(event.currentTarget); completions.syncContext(event.currentTarget.value, sel && sel.start === sel.end ? sel.start : null); }} value={value} onChange={updateSource} onScroll={syncScroll} required={required} disabled={disabled} spellCheck={false} autoCapitalize="off" autoComplete="off" autoCorrect="off" wrap="off" placeholder={presentation.placeholder} className="absolute inset-0 m-0 h-full w-full resize-none overflow-auto border-0 bg-transparent text-transparent caret-slate-900 outline-none placeholder:text-slate-400 selection:bg-violet-200/60 disabled:cursor-wait" style={{ ...textMetrics, padding: "16px 16px 16px 56px" }} />
      {completions.popoverOpen && completions.callContext && (
        <CallCompletionPopover
          query={completions.callContext.query}
          suggestions={completions.suggestions}
          activeIndex={Math.min(completions.activeIndex, Math.max(0, completions.suggestions.length - 1))}
          loading={loadingCompletions}
          top={popoverTopOffset(value, completions.callContext.tokenStart, textarea.current?.scrollTop ?? 0)}
          onSelect={completions.applySuggestion}
          onHover={completions.setActiveIndex}
        />
      )}
    </div>
    <div className="flex justify-between gap-4 border-t border-slate-100 px-4 py-1.5 text-[10px] font-normal text-slate-400"><span id={`${id}-help`}>{editorHelpCopy(diff.reviewing, autocompleteEnabled)}</span><span aria-hidden="true">{lineCount} lines</span></div>
  </div>;
}
