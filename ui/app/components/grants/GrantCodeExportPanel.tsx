import { useMemo } from "react";
import { ChevronDown, FileCode2 } from "lucide-react";
import { CopyButton } from "~/components/CopyValue";
import type { ExecutionGrant } from "~/lib/api";
import {
  generateGrantTypeScriptFile,
  suggestGrantFilename,
  type GrantCodegenOptions,
} from "~/lib/grants-codegen";

interface GrantCodeExportPanelProps {
  grant: ExecutionGrant;
  codegenOptions?: GrantCodegenOptions;
}

/** Renders a collapsible Git-ready declarative TypeScript module preview for an Execution Grant. */
export function GrantCodeExportPanel({
  grant,
  codegenOptions,
}: GrantCodeExportPanelProps) {
  const filename = useMemo(() => suggestGrantFilename(grant.name), [grant.name]);
  const typescriptSource = useMemo(
    () => generateGrantTypeScriptFile(grant, codegenOptions),
    [grant, codegenOptions]
  );

  return (
    <details className="group rounded-xl border border-slate-200 bg-white overflow-hidden">
      <summary className="flex cursor-pointer list-none flex-wrap items-center justify-between gap-3 bg-slate-50/70 px-4 py-3 marker:content-none hover:bg-slate-100/70">
        <div className="flex min-w-0 items-center gap-2.5">
          <ChevronDown
            className="h-4 w-4 shrink-0 text-slate-400 transition-transform group-open:rotate-180"
            aria-hidden="true"
          />
          <div className="min-w-0">
            <h2 className="text-sm font-semibold text-slate-900">
              Declarative TypeScript module
            </h2>
            <p className="text-xs text-slate-500">
              Commit this Grant to Git and deploy changes with{" "}
              <code className="font-mono text-slate-700">fused-cli grant plan</code>{" "}
              and{" "}
              <code className="font-mono text-slate-700">fused-cli grant apply</code>.
            </p>
          </div>
        </div>
        {/* Stop summary toggle when clicking the filename or copy button so operators can copy while collapsed. */}
        <div
          className="flex shrink-0 items-center gap-2"
          onClick={(e) => {
            e.preventDefault();
            e.stopPropagation();
          }}
        >
          <span className="inline-flex items-center gap-1.5 rounded-md border border-slate-200 bg-white px-2.5 py-1 text-xs font-medium text-slate-900">
            <FileCode2 className="h-3.5 w-3.5 text-slate-500" aria-hidden="true" />
            {filename}
          </span>
          <CopyButton value={typescriptSource} label={filename} />
        </div>
      </summary>

      <div className="border-t border-slate-200 p-4">
        <pre className="overflow-x-auto rounded-lg border border-slate-200 bg-slate-950 p-4 text-xs leading-relaxed text-slate-100">
          <code>{typescriptSource}</code>
        </pre>
      </div>
    </details>
  );
}
