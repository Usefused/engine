import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import vm from "node:vm";
import { buildExecutionBundle, type BundleSpec, type ExecutionBundle } from "../src/bundle";

export type MockHostFetchHandler = (request: Record<string, any>) => unknown | Promise<unknown>;

export interface MockHostOptions {
  /** Override snapshot restoration response; defaults to null for a fresh run. */
  loadSnapshot?: () => string | Promise<string>;
  /** Optional handler for execution document reads. */
  dbGet?: () => string | Promise<string>;
  /** Optional handler for execution document writes. */
  dbSet?: (valueJson: string) => void | Promise<void>;
}

export interface CompiledVmApp {
  context: vm.Context;
  readonly manifest: Record<string, any>;
  app: {
    input: { parse(value: unknown): unknown };
    output: { parse(value: unknown): unknown };
    execute(context: { input: unknown; snapshot?: unknown }): Promise<unknown>;
  };
  execute(input: unknown, extra?: { snapshot?: unknown }): Promise<unknown>;
}

// Manage a scoped temporary directory containing an authored app.ts file and always clean it up.
export async function withTempApp<T>(
  source: string,
  run: (entryFile: string, directory: string) => Promise<T> | T,
  prefix = "fused-test-app-",
  baseDir = os.tmpdir(),
): Promise<T> {
  const directory = fs.mkdtempSync(path.join(baseDir, prefix));
  try {
    const entryFile = path.join(directory, "app.ts");
    fs.writeFileSync(entryFile, source);
    return await run(entryFile, directory);
  } finally {
    fs.rmSync(directory, { recursive: true, force: true });
  }
}

// Write inline Unified App source to a temporary file, compile it, and remove the directory afterward.
export async function compileTempApp(
  source: string,
  spec: Omit<BundleSpec, "entryFile"> = { selectedOperations: [] },
  prefix = "fused-test-app-",
  baseDir = os.tmpdir(),
): Promise<ExecutionBundle> {
  return withTempApp(
    source,
    // Forward the temporary entry path into the real compiler while keeping caller-supplied pins.
    (entryFile) => buildExecutionBundle({ ...spec, entryFile }),
    prefix,
    baseDir,
  );
}

// Build a snapshot-aware mock host bridge that parses each JSON envelope once before dispatch.
export function createMockHost(onRequest: MockHostFetchHandler, options: MockHostOptions = {}) {
  const host: {
    fetch(raw: string): Promise<string>;
    dbGet?: () => Promise<string>;
    dbSet?: (valueJson: string) => Promise<void>;
  } = {
    // Parse each host bridge request once so handlers never double-parse snapshot checks.
    async fetch(raw: string): Promise<string> {
      const request = JSON.parse(raw) as Record<string, any>;
      // Fresh runs load empty progress unless the test supplies a durable snapshot reader.
      if (request.snapshot === "load") {
        return options.loadSnapshot ? options.loadSnapshot() : "null";
      }
      return JSON.stringify(await onRequest(request));
    },
  };
  // Attach execution data reads only when the test configures a document handler.
  if (options.dbGet) {
    const dbGet = options.dbGet;
    // Wrap caller-supplied readers so the bridge contract always resolves to a Promise.
    host.dbGet = async () => dbGet();
  }
  // Attach execution data writes only when the test configures a document handler.
  if (options.dbSet) {
    const dbSet = options.dbSet;
    // Wrap caller-supplied writers so the bridge contract always resolves to a Promise.
    host.dbSet = async (valueJson: string) => { await dbSet(valueJson); };
  }
  return host;
}

// Load a compiled bundle inside a fresh VM context with optional mock host and sandbox globals.
export function executeBundleInVm(
  code: string,
  host?: ReturnType<typeof createMockHost>,
  extraGlobals: Record<string, unknown> = {},
): CompiledVmApp {
  const globals: Record<string, unknown> = { ...extraGlobals };
  // Expose the host bridge only when the test exercises runtime effects.
  if (host) globals.__fusedHost = host;
  const context = vm.createContext(globals);
  vm.runInContext(code, context, { timeout: 5000 });
  const app = context.FusedUnifiedApp as CompiledVmApp["app"];
  return {
    context,
    // Read the lazy manifest getter on demand so runtime-only tests avoid schema generation.
    get manifest() { return context.FusedExecutionManifest as Record<string, any>; },
    app,
    // Forward optional snapshot overrides without forcing callers to spread undefined keys.
    async execute(input: unknown, extra?: { snapshot?: unknown }) {
      const payload = extra ? { input, ...extra } : { input };
      return app.execute(payload);
    },
  };
}
