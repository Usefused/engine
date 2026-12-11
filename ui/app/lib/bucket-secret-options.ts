import type { SecretMeta } from "./api";

/** Extract a generic secret name from existing named or default-bucket references without reading its value. */
export function bucketSecretName(reference: string): string {
  return (
    reference.match(
      /^\$\{bucket\.(?:(?:[^.{}]+)\.)?secrets?\.([^{}.$\s]+)\}$/
    )?.[1] ?? ""
  );
}

/** Offer only generic bucket secrets that the agent gateway can resolve against its pinned bucket ID. */
export function bucketSecretOptions(
  metadata: SecretMeta[],
  currentReference = ""
) {
  const keys = new Set<string>();
  for (const item of metadata) {
    // Service credentials and OAuth families cannot serve as generic agent bearer tokens.
    if (
      item.service_id &&
      item.service_id !== "00000000-0000-0000-0000-000000000000"
    )
      continue;
    for (const stored of [item.key_name, ...(item.key_names ?? [])].filter(
      Boolean
    )) {
      // Storage metadata identifies the secret namespace; never infer keys from credential labels.
      if (!stored.startsWith("secret:")) continue;
      const name = stored.slice(7);
      // Reference syntax cannot encode separators or whitespace in a secret name.
      if (name && !/[.{}$\s]/.test(name)) keys.add(name);
    }
  }
  return [...keys].sort().map(
    /** Preserve an existing reference spelling so a display refresh does not change the binding hash. */ (
      name
    ) => ({
      name,
      reference:
        bucketSecretName(currentReference) === name
          ? currentReference
          : "${bucket.secrets." + name + "}",
    })
  );
}
