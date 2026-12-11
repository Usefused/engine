import { useCallback, useEffect, useRef, useState } from "react";
import { api, type Bucket, type GraphQLPage, type SecretMeta } from "~/lib/api";
import { readBuckets } from "~/lib/buckets";
import { readAllBoundedPages } from "~/lib/bounded-pages";
import {
  hasResourcePermission,
  loadCurrentActorAccess,
  type CurrentActorAccess,
} from "~/lib/current-actor-access";

/** Load authorized bucket choices and secret metadata without ever requesting stored secret values. */
export function useBucketSecretChoices(bucketID: string) {
  const [access, setAccess] = useState<CurrentActorAccess | null>(null);
  const [buckets, setBuckets] = useState<Bucket[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const [revision, setRevision] = useState(0);
  const [secrets, setSecrets] = useState<{
    bucketID: string;
    items: SecretMeta[];
    loading: boolean;
    error: string;
  }>({ bucketID: "", items: [], loading: false, error: "" });
  const generation = useRef(0);

  /** Recheck live bucket-use grants after creation before selecting the newly created destination. */
  const load = useCallback(async () => {
    const request = ++generation.current;
    setLoading(true);
    setError("");
    try {
      const [freshAccess, all] = await Promise.all([
        loadCurrentActorAccess(),
        readAllBoundedPages(
          async (limit, offset) => {
            // Bucket summaries are authorized metadata and contain no credential values.
            const page = await readBuckets(limit, offset);
            return {
              items: page.bucketSummaries,
              total: page.total ?? page.bucketSummaries.length,
            };
          },
          100,
          100
        ),
      ]);
      const permitted = all.filter(
        /** Registration delegates credential use only within an authorized bucket. */ (
          bucket
        ) =>
          hasResourcePermission(freshAccess, "bucket.use", "BUCKET", bucket.id)
      );
      // Late initial reads must not replace a newer post-creation catalogue.
      if (request === generation.current) {
        setAccess(freshAccess);
        setBuckets(permitted);
        setLoading(false);
      }
      return permitted;
    } catch {
      // Only the latest mounted request owns the displayed failure state.
      if (request === generation.current) {
        setError("Could not load buckets. Try again.");
        setLoading(false);
      }
      throw new Error("Could not refresh authorized buckets. Retry selection.");
    }
  }, []);

  useEffect(
    /** Initial loading reports failures in the field and ignores responses after navigation. */ () => {
      void load().catch(
        /** The hook already exposes a retryable error; avoid an unhandled initial promise. */ () => {}
      );
      return /** Retire any in-flight catalogue response when the field unmounts. */ () => {
        generation.current++;
      };
    },
    [load]
  );

  useEffect(
    /** Bind every secret list response to the bucket that originally requested it. */ () => {
      let active = true;
      setSecrets({
        bucketID,
        items: [],
        loading: Boolean(bucketID),
        error: "",
      });
      // An empty selection has no secret catalogue to retrieve.
      if (!bucketID || !access) return;
      // Secret metadata has its own permission; bucket-use does not grant permission to enumerate it.
      if (
        !hasResourcePermission(
          access,
          "credentials.metadata.read",
          "BUCKET",
          bucketID
        )
      ) {
        setSecrets({
          bucketID,
          items: [],
          loading: false,
          error: "You do not have access to list secrets in this bucket.",
        });
        return;
      }
      void readAllBoundedPages(
        async (limit, offset) => {
          // Read names only; token material never enters the registration form.
          const result = await api.mcpGraphql<{
            secretMetaPage: GraphQLPage<SecretMeta>;
          }>(
            `query AgentSecretChoices($bucketId: String!, $limit: Int!, $offset: Int!) {
        secretMetaPage(bucket_id: $bucketId, limit: $limit, offset: $offset) { total items { key_name key_names service_id } }
      }`,
            { bucketId: bucketID, limit, offset }
          );
          return result.secretMetaPage;
        },
        100,
        100
      )
        .then(
          /** Switching buckets invalidates any late response from the previous selection. */ (
            items
          ) => {
            if (active)
              setSecrets({ bucketID, items, loading: false, error: "" });
          }
        )
        .catch(
          /** Lookup failures stay distinct from an empty bucket. */ () => {
            if (active)
              setSecrets({
                bucketID,
                items: [],
                loading: false,
                error: "Could not load secret names. Try again.",
              });
          }
        );
      return /** A stale request cannot repopulate another bucket's secret options. */ () => {
        active = false;
      };
    },
    [bucketID, access, revision]
  );

  /** Refresh metadata after a new secret is stored without repeating the write. */
  function refreshSecrets() {
    setRevision(
      /** Sequence refreshes against the latest state. */ (current) =>
        current + 1
    );
  }

  // A bucket switch must not display even one frame of options from the previous bucket.
  const currentSecrets =
    secrets.bucketID === bucketID
      ? secrets
      : { bucketID, items: [], loading: true, error: "" };
  return {
    access,
    buckets,
    loading,
    error,
    load,
    secrets: currentSecrets,
    refreshSecrets,
  };
}
