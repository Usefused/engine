import { useMemo, useState } from "react";
import { FileCode2, Terminal } from "lucide-react";
import { CopyButton } from "~/components/CopyValue";
import type { ExecutionGrant } from "~/lib/api";
import {
  generateGrantCLICommands,
  generateGrantTypeScriptFile,
  suggestGrantFilename,
  type GrantCodegenOptions,
} from "~/lib/grants-codegen";

type ExportMode = "typescript" | "cli";

interface GrantCodeExportPanelProps {
  grant: ExecutionGrant;
  codegenOptions?: GrantCodegenOptions;
}

/** Renders a toggleable Git-ready TypeScript file and shell-safe CLI export panel for an Execution Grant. */
export function GrantCodeExportPanel({
  grant,
  codegenOptions,
}: GrantCodeExportPanelProps) {
  const [mode, setMode] = useState<ExportMode>("typescript");
  const filename = useMemo(() => suggestGrantFilename(grant.name), [grant.name]);
  const typescriptSource = useMemo(
    () => generateGrantTypeScriptFile(grant, codegenOptions),
    [grant, codegenOptions]
  );
  const cliCommands = useMemo(
    () => generateGrantCLICommands(grant, codegenOptions),
    [grant, codegenOptions]
  );

  // Switch active export payload and copy label atomically based on the selected format.
  const activeContent = mode === "typescript" ? typescriptSource : cliCommands;
  const copyLabel = mode === "typescript" ? filename : "Grant CLI commands";

  return (
    <section className="rounded-xl border border-slate-200 bg-white overflow-hidden">
      <div className="flex flex-wrap items-center justify-between gap-3 border-b border-slate-200 bg-slate-50/70 px-4 py-3">
        <div className="min-w-0">
          <h2 className="text-sm font-semibold text-slate-900">
            Reusable code &amp; CLI export
          </h2>
          <p className="text-xs text-slate-500">
            Commit this Grant to Git with{" "}
            <code className="font-mono text-slate-700">fused-cli grant plan</code>{" "}
            or reproduce it directly via CLI.
          </p>
        </div>
        <div className="flex items-center gap-2">
          <div
            role="tablist"
            aria-label="Export format"
            className="inline-flex rounded-lg bg-slate-200/70 p-0.5"
          >
            <button
              type="button"
              role="tab"
              aria-selected={mode === "typescript"}
              onClick={() => setMode("typescript")}
              className={`inline-flex items-center gap-1.5 rounded-md px-2.5 py-1 text-xs font-medium transition-colors cursor-pointer ${
                // Highlight the selected export view clearly.
                mode === "typescript"
                  ? "bg-white text-slate-900 shadow-sm"
                  : "text-slate-600 hover:text-slate-900"
              }`}
            >
              <FileCode2 className="h-3.5 w-3.5" aria-hidden="true" />
              {filename}
            </button>
            <button
              type="button"
              role="tab"
              aria-selected={mode === "cli"}
              onClick={() => setMode("cli")}
              className={`inline-flex items-center gap-1.5 rounded-md px-2.5 py-1 text-xs font-medium transition-colors cursor-pointer ${
                // Highlight the selected export view clearly.
                mode === "cli"
                  ? "bg-white text-slate-900 shadow-sm"
                  : "text-slate-600 hover:text-slate-900"
              }`}
            >
              <Terminal className="h-3.5 w-3.5" aria-hidden="true" />
              CLI commands
            </button>
          </div>
          <CopyButton value={activeContent} label={copyLabel} />
        </div>
      </div>

      <div className="p-4">
        <pre className="overflow-x-auto rounded-lg border border-slate-200 bg-slate-950 p-4 text-xs leading-relaxed text-slate-100">
          <code>{activeContent}</code>
        </pre>
      </div>
    </section>
  );
}
