import {
  app,
  useFunction,
  usePii,
  type CapabilityApp,
  type CapabilityAppOptions,
  type CapabilityEntries,
  type CapabilityExecutionContext,
  type CapabilityFunction,
  type CapabilityFunctionConfig,
  type CapabilityIdempotencyMode,
  type CapabilityPiiMark,
  type CapabilityPiiOptions,
  type CatalogCallOptions,
  type CatalogCallSelector,
  type FusedCatalogEntry,
  type FusedFunctionClient,
} from "./capability-app";

/**
 * Ambient flat-catalog interface augmented by `fused-cli sync` declarations
 * (`declare module "@fused/runtime"` or `declare module "@fused/unified-app"`).
 * Empty by default so dynamic calls remain usable without generated declarations.
 */
export interface FusedCatalog {}

// Re-export ONLY the public Fused v1 Capability App authoring surface; internal bridge helpers stay unexported.
export {
  app,
  useFunction,
  usePii,
  type CapabilityApp,
  type CapabilityAppOptions,
  type CapabilityEntries,
  type CapabilityExecutionContext,
  type CapabilityFunction,
  type CapabilityFunctionConfig,
  type CapabilityIdempotencyMode,
  type CapabilityPiiMark,
  type CapabilityPiiOptions,
  type CatalogCallOptions,
  type CatalogCallSelector,
  type FusedCatalogEntry,
  type FusedFunctionClient,
};
