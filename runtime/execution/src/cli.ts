#!/usr/bin/env node
import fs from "node:fs";
import path from "node:path";
import { spawnSync } from "node:child_process";
import { buildCapabilityBundle, inspectCapabilityBundle } from "./capability-bundle";

interface CliPaths {
  config?: string;
  entry?: string;
  catalog?: string;
  out: string;
  manifest: string;
  digest: string;
  bundleOnly: boolean;
  inspector: string;
}

interface RawCapabilityConfigSpec {
  kind?: unknown;
  entryFile?: unknown;
  catalogTypeFiles?: unknown;
}

const BUILD_FLAGS = new Set([
  "--config",
  "--entry",
  "--catalog",
  "--out",
  "--manifest",
  "--digest",
  "--bundle-only",
  "--inspector",
]);

const ALLOWED_CAPABILITY_CONFIG_KEYS = new Set(["kind", "entryFile", "catalogTypeFiles"]);

const USAGE =
  "Usage: fused-unified-app-build (--entry app.ts | --config spec.json) --out bundle.js (--bundle-only true | --manifest manifest.json) [--catalog types.d.ts] [--inspector /path/to/fused-engine] [--digest digest.json]";

// Each flag can claim one value so output paths remain unambiguous.
function validFlagPair(flag: string, value: string | undefined, options: Record<string, string>): boolean {
  return BUILD_FLAGS.has(flag) && !!value && !options[flag];
}

// Require exactly one source input (--entry or --config) alongside an explicit output bundle path.
function validateInputSelection(options: Record<string, string>): void {
  const hasConfig = Boolean(options["--config"]);
  const hasEntry = Boolean(options["--entry"]);
  // Exactly one source selector and an output bundle path are required.
  if (!options["--out"] || hasConfig === hasEntry) {
    throw new Error(USAGE);
  }
}

// Require explicit artifact destinations so a build never overwrites source files by default.
function parseArgs(args: string[]): CliPaths {
  const options: Record<string, string> = {};
  // Each supported flag consumes exactly one path value.
  for (let index = 0; index < args.length; index += 2) {
    const flag = args[index];
    // Unknown or unpaired arguments should fail before any file is written.
    if (!validFlagPair(flag, args[index + 1], options)) {
      throw new Error(USAGE);
    }
    options[flag] = args[index + 1];
  }
  validateInputSelection(options);
  const bundleOnly = validateBuildMode(options);
  const out = path.resolve(options["--out"]);
  const manifest = path.resolve(options["--manifest"] ?? out + ".manifest.json");
  const digest = path.resolve(options["--digest"] ?? out + ".digest.json");
  assertDistinctOutputPaths([out, manifest, digest]);
  return {
    config: optionalPath(options["--config"]),
    entry: optionalPath(options["--entry"]),
    catalog: optionalPath(options["--catalog"]),
    out,
    manifest,
    digest,
    bundleOnly,
    inspector: options["--inspector"] ?? "fused-engine",
  };
}

// Reject overlapping artifact destinations so one generated file cannot clobber another.
function assertDistinctOutputPaths(candidates: Array<string | undefined>): void {
  const outputs = candidates.filter((file): file is string => !!file);
  // Every emitted artifact must own its own distinct path.
  if (new Set(outputs).size !== outputs.length) {
    throw new Error("Build artifact paths must differ");
  }
}

// Keep absent optional outputs absent rather than resolving them to the working directory.
function optionalPath(value: string | undefined): string | undefined {
  return value ? path.resolve(value) : undefined;
}

// Compile-only mode cannot accidentally request artifacts that require authored code evaluation.
function validateBuildMode(options: Record<string, string>): boolean {
  // A typo must not silently select a less restrictive execution path.
  if (options["--bundle-only"] !== undefined && options["--bundle-only"] !== "true") {
    throw new Error(USAGE);
  }
  const bundleOnly = options["--bundle-only"] === "true";
  // Only the confined Engine inspector may produce a manifest artifact.
  if (bundleOnly ? !!options["--manifest"] : !options["--manifest"]) {
    throw new Error(USAGE);
  }
  return bundleOnly;
}

// Delegate all authored declaration evaluation to Engine's QuickJS WASM inspector; never use node:vm.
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

// Parse a `--config` file and verify it decodes to a non-null JSON object before reading fields.
function parseConfigObject(configPath: string): RawCapabilityConfigSpec & Record<string, unknown> {
  const parsed: unknown = JSON.parse(fs.readFileSync(configPath, "utf8"));
  // Reject null, arrays, and primitives so downstream config checks never dereference invalid roots.
  if (parsed === null || typeof parsed !== "object" || Array.isArray(parsed)) {
    throw new Error("Build spec must be a JSON object");
  }
  return parsed as RawCapabilityConfigSpec & Record<string, unknown>;
}

// Fail closed when a capability build config contains retired or unknown options such as selectedOperations or selectedBridges.
function validateCapabilityConfigFields(config: Record<string, unknown>): void {
  // Only kind, entryFile, and catalogTypeFiles are defined for Fused v1 capability build specs.
  for (const key of Object.keys(config)) {
    if (!ALLOWED_CAPABILITY_CONFIG_KEYS.has(key)) {
      throw new Error(`Capability App build spec does not allow option "${key}"`);
    }
  }
  // When kind is supplied explicitly, it must equal the canonical v1 discriminator.
  if (config.kind !== undefined && config.kind !== "capability_app") {
    throw new Error(`Invalid Capability App build spec kind: ${String(config.kind)}`);
  }
}

// Combine optional CLI `--catalog` and config `catalogTypeFiles` into resolved declaration paths.
function collectCatalogTypeFiles(paths: CliPaths, configDir: string, rawFiles: unknown): string[] | undefined {
  const collected: string[] = [];
  // Reject non-array catalogTypeFiles instead of silently ignoring malformed configuration.
  if (rawFiles !== undefined && !Array.isArray(rawFiles)) {
    throw new Error("catalogTypeFiles must be an array of declaration file paths");
  }
  // Resolve config-declared catalog `.d.ts` files relative to the config directory.
  if (Array.isArray(rawFiles)) {
    for (const item of rawFiles) {
      // Every configured catalog file must be a non-empty path string.
      if (typeof item !== "string" || item.trim().length === 0) {
        throw new Error("catalogTypeFiles entries must be non-empty strings");
      }
      collected.push(path.resolve(configDir, item));
    }
  }
  // Append an explicit CLI `--catalog` declaration when provided.
  if (paths.catalog) {
    collected.push(paths.catalog);
  }
  return collected.length > 0 ? collected : undefined;
}

// Compile and optionally inspect a Fused v1 Capability App without evaluating authored code in Node.
async function runCapabilityBuild(paths: CliPaths, entryFile: string, catalogTypeFiles?: readonly string[]): Promise<void> {
  const bundle = await buildCapabilityBundle({ entryFile, catalogTypeFiles });
  // Hosted planning compiles only here; confined Engine inspection produces the manifest.
  const manifest = paths.bundleOnly
    ? undefined
    : await inspectCapabilityBundle(bundle.code, (code) => evaluateInChild(code, paths.inspector));
  writeBuildArtifacts(paths, bundle, manifest);
}

// Build a Fused v1 Capability App from an entry file or capability_app spec, persisting only validated artifacts.
async function main(): Promise<void> {
  const paths = parseArgs(process.argv.slice(2));
  // Direct `--entry` invocations compile Fused v1 Capability Apps without a spec JSON wrapper.
  if (paths.entry) {
    await runCapabilityBuild(paths, paths.entry, paths.catalog ? [paths.catalog] : undefined);
    return;
  }
  const configPath = paths.config!;
  const rawConfig = parseConfigObject(configPath);
  validateCapabilityConfigFields(rawConfig);
  // Every build spec must identify the entry TypeScript file relative to the spec directory.
  if (typeof rawConfig.entryFile !== "string" || rawConfig.entryFile.trim().length === 0) {
    throw new Error("Build spec requires entryFile");
  }
  const resolvedEntry = path.resolve(path.dirname(configPath), rawConfig.entryFile);
  const catalogFiles = collectCatalogTypeFiles(paths, path.dirname(configPath), rawConfig.catalogTypeFiles);
  await runCapabilityBuild(paths, resolvedEntry, catalogFiles);
}

// Persist only the artifacts produced by compilation and optional confined inspection.
function writeBuildArtifacts(
  paths: CliPaths,
  bundle: { code: string; bundleDigest: string },
  manifest: unknown,
): void {
  fs.mkdirSync(path.dirname(paths.out), { recursive: true });
  fs.mkdirSync(path.dirname(paths.digest), { recursive: true });
  fs.writeFileSync(paths.out, bundle.code);
  // No manifest may be emitted before the confined worker returns a valid declaration.
  if (manifest) {
    fs.mkdirSync(path.dirname(paths.manifest), { recursive: true });
    fs.writeFileSync(paths.manifest, JSON.stringify(manifest, null, 2) + "\n");
  }
  fs.writeFileSync(paths.digest, JSON.stringify({ bundle_digest: bundle.bundleDigest }, null, 2) + "\n");
}

// Surface a concise local build error and a nonzero exit code to the caller.
main().catch((error: unknown) => {
  process.stderr.write(`${error instanceof Error ? error.message : String(error)}\n`);
  process.exitCode = 1;
});
