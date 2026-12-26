#!/usr/bin/env node
import fs from "node:fs";
import path from "node:path";
import { spawnSync } from "node:child_process";
import { analyzeProject, type AnalyzeRequest } from "./analyze";
import { generateExecutionBindingsDeclaration } from "./bindings";
import {
  buildExecutionBundle,
  buildVirtualExecutionBundle,
  inspectExecutionBundle,
  type BundleSpec,
  type VirtualBundleSpec,
} from "./bundle";
import { generateExecutionClientSource } from "./client_generator";
import { discoverProject, type DiscoverRequest } from "./project";

interface CliOptions {
  mode: "discover" | "analyze" | "bundle" | "legacy-bundle";
  input?: string;
  config?: string;
  out?: string;
  manifest?: string;
  digest?: string;
  client?: string;
  bindings?: string;
  bundleOnly: boolean;
  inspector: string;
}

const VALID_MODES = new Set(["discover", "analyze", "bundle"]);
const SUPPORTED_FLAGS = new Set([
  "--mode",
  "--input",
  "--config",
  "--out",
  "--manifest",
  "--digest",
  "--client",
  "--bindings",
  "--bundle-only",
  "--inspector",
]);
const USAGE = "Usage: fused-unified-app-build (--mode discover|analyze|bundle [--input spec.json|-] [--out out.json] | --config spec.json --out bundle.js (--bundle-only true | --manifest manifest.json) [--inspector path] [--digest digest.json] [--client client.ts] [--bindings operations.d.ts])";

// Parse paired CLI flags into a strict option map without silently accepting typos.
function parseFlagMap(args: string[]): Record<string, string> {
  const options: Record<string, string> = {};
  for (let index = 0; index < args.length; index += 2) {
    const flag = args[index];
    const value = args[index + 1];
    // Reject unknown flags, missing values, or duplicate definitions before touching files.
    if (!SUPPORTED_FLAGS.has(flag) || !value || options[flag]) throw new Error(USAGE);
    options[flag] = value;
  }
  return options;
}

// Resolve an optional filesystem path only when the caller provided a flag value.
function maybeResolve(value?: string): string | undefined {
  return value ? path.resolve(value) : undefined;
}

// Build validated options for legacy file-path bundle invocation.
function parseLegacyOptions(options: Record<string, string>, bundleOnly: boolean): CliOptions {
  // Legacy invocation requires --config and --out alongside explicit manifest/bundle-only mode.
  if (!options["--config"] || !options["--out"]) throw new Error(USAGE);
  // Bundle-only mode forbids manifest/client outputs; full mode requires --manifest.
  const invalidManifest = bundleOnly ? !!options["--manifest"] || !!options["--client"] : !options["--manifest"];
  if (invalidManifest) throw new Error(USAGE);
  const out = path.resolve(options["--out"]);
  return {
    mode: "legacy-bundle",
    config: path.resolve(options["--config"]),
    out,
    manifest: maybeResolve(options["--manifest"]),
    digest: path.resolve(options["--digest"] ?? `${out}.digest.json`),
    client: maybeResolve(options["--client"]),
    bindings: maybeResolve(options["--bindings"]),
    bundleOnly,
    inspector: options["--inspector"] ?? "fused-engine",
  };
}

// Validate CLI options and select either the 3-pass compiler mode or legacy bundle flags.
function parseArgs(args: string[]): CliOptions {
  const options = parseFlagMap(args);
  // Only literal "true" enables bundle-only mode; reject typoed values explicitly.
  if (options["--bundle-only"] !== undefined && options["--bundle-only"] !== "true") throw new Error(USAGE);
  const bundleOnly = options["--bundle-only"] === "true";
  const rawMode = options["--mode"];
  // Route explicit --mode invocations to the JSON-stdin 3-pass compiler interface.
  if (rawMode !== undefined) {
    // Reject unrecognized compiler pass names loudly.
    if (!VALID_MODES.has(rawMode)) throw new Error(USAGE);
    return {
      mode: rawMode as "discover" | "analyze" | "bundle",
      input: options["--input"],
      out: options["--out"],
      bundleOnly: true,
      inspector: options["--inspector"] ?? "fused-engine",
    };
  }
  return parseLegacyOptions(options, bundleOnly);
}

// Read JSON input from an explicit file path or stdin ("-" or omitted).
function readJsonInput<T>(inputPath?: string): T {
  const text = !inputPath || inputPath === "-"
    ? fs.readFileSync(0, "utf8")
    : fs.readFileSync(path.resolve(inputPath), "utf8");
  return JSON.parse(text) as T;
}

// Write JSON output to a file path or stdout when omitted.
function writeJsonOutput(payload: unknown, outPath?: string): void {
  const text = JSON.stringify(payload, null, 2) + "\n";
  // Default omitted or "-" output paths to stdout for composable CLI pipelines.
  if (!outPath || outPath === "-") {
    process.stdout.write(text);
    return;
  }
  const resolved = path.resolve(outPath);
  fs.mkdirSync(path.dirname(resolved), { recursive: true });
  fs.writeFileSync(resolved, text);
}

// Delegate all authored declaration evaluation to Engine's OS-confined worker; never use node:vm.
function evaluateInChild(code: string, inspector: string): Promise<unknown> {
  const result = spawnSync(inspector, ["inspect-unified-app-bundle"], {
    input: code,
    encoding: "utf8",
    timeout: 30000,
    maxBuffer: 1024 * 1024,
    env: { PATH: process.env.PATH },
  });
  // Failed evaluation must not produce a deployable manifest artifact.
  if (result.error || result.status !== 0) {
    throw new Error("Confined manifest inspection failed. Install the Fused Engine and its execution worker on a supported host, or submit source to Engine planning.");
  }
  return Promise.resolve(JSON.parse(result.stdout));
}

// Execute Pass 1 (discover), Pass 2 (analyze), Pass 3 (bundle), or legacy bundle flags.
async function runMode(opts: CliOptions): Promise<void> {
  // Pass 1 emits discovery metadata and exits nonzero when any error diagnostic was recorded.
  if (opts.mode === "discover") {
    const req = readJsonInput<DiscoverRequest>(opts.input);
    const result = discoverProject(req);
    writeJsonOutput(result, opts.out);
    if (result.diagnostics.some((d) => d.severity === "error")) process.exitCode = 1;
    return;
  }
  // Pass 2 emits Manifest v2 analysis and exits nonzero when any error diagnostic was recorded.
  if (opts.mode === "analyze") {
    const req = readJsonInput<AnalyzeRequest>(opts.input);
    const result = analyzeProject(req);
    writeJsonOutput(result, opts.out);
    if (result.diagnostics.some((d) => d.severity === "error")) process.exitCode = 1;
    return;
  }
  // Pass 3 bundles virtual project files without invoking author code.
  if (opts.mode === "bundle") {
    const spec = readJsonInput<VirtualBundleSpec>(opts.input);
    const bundle = await buildVirtualExecutionBundle(spec);
    writeJsonOutput(bundle, opts.out);
    return;
  }
  await runLegacyBundle(opts);
}

// Preserve backwards-friendly file-path bundling flags for Engine and local tooling.
async function runLegacyBundle(opts: CliOptions): Promise<void> {
  const config = JSON.parse(fs.readFileSync(opts.config!, "utf8")) as BundleSpec;
  // Require both entryFile and selectedOperations before resolving paths or bundling.
  if (typeof config.entryFile !== "string" || !Array.isArray(config.selectedOperations)) {
    throw new Error("Build spec requires entryFile and selectedOperations");
  }
  config.entryFile = path.resolve(path.dirname(opts.config!), config.entryFile);
  const bundle = await buildExecutionBundle(config);
  // Skip confined manifest inspection when the caller only requested the compiled bundle.
  const manifest = opts.bundleOnly
    ? undefined
    : await inspectExecutionBundle(bundle.code, (code) => evaluateInChild(code, opts.inspector));
  // Generate optional SDK client and ambient bindings only when their output flags were supplied.
  const clientSource = opts.client && manifest ? generateExecutionClientSource(manifest) : undefined;
  const bindingsSource = opts.bindings
    ? generateExecutionBindingsDeclaration(config.selectedOperations, config.selectedBridges ?? [], config.selectedAppExports ?? [])
    : undefined;
  writeLegacyArtifacts(opts, bundle, manifest, clientSource, bindingsSource);
}

// Persist bundle, digest, manifest, client, and declaration outputs to distinct paths.
function writeLegacyArtifacts(
  opts: CliOptions,
  bundle: { code: string; bundleDigest: string },
  manifest: unknown,
  clientSource?: string,
  bindingsSource?: string,
): void {
  const out = opts.out!;
  const digest = opts.digest!;
  fs.mkdirSync(path.dirname(out), { recursive: true });
  fs.mkdirSync(path.dirname(digest), { recursive: true });
  fs.writeFileSync(out, bundle.code);
  fs.writeFileSync(digest, JSON.stringify({ bundle_digest: bundle.bundleDigest }, null, 2) + "\n");
  // Emit manifest, client, and bindings only when both content and destination path exist.
  if (manifest && opts.manifest) {
    fs.mkdirSync(path.dirname(opts.manifest), { recursive: true });
    fs.writeFileSync(opts.manifest, JSON.stringify(manifest, null, 2) + "\n");
  }
  if (clientSource && opts.client) {
    fs.mkdirSync(path.dirname(opts.client), { recursive: true });
    fs.writeFileSync(opts.client, clientSource);
  }
  if (bindingsSource && opts.bindings) {
    fs.mkdirSync(path.dirname(opts.bindings), { recursive: true });
    fs.writeFileSync(opts.bindings, bindingsSource);
  }
}

// Surface a concise CLI failure message and nonzero exit code.
runMode(parseArgs(process.argv.slice(2))).catch((error: unknown) => {
  process.stderr.write(`${error instanceof Error ? error.message : String(error)}\n`);
  process.exitCode = 1;
});
