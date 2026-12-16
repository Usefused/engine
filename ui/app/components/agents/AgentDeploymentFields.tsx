import { useEffect, useState } from "react";
import { ChevronDown } from "lucide-react";
import { FieldLabel, RequiredIndicator } from "~/components/forms/FieldLabel";
import { Select } from "~/components/forms/Select";
import {
  BucketSecretPicker,
  type BucketSecretSelection,
} from "~/components/buckets/BucketSecretPicker";
import { agentConnection } from "~/lib/agent-deployment";
import type { AgentCardDraft } from "~/lib/agent-card-draft";
import type { RegisteredAgent } from "~/lib/api";

/** Normalize optional saved metadata once so draft controls always receive explicit string values. */
function savedBinding(value?: RegisteredAgent) {
  return {
    url: value?.upstream.url ?? "",
    // Go serializes the nil UUID even for anonymous origins; it is not a selected credential bucket.
    bucketID: value?.upstream.secret_ref ? value.upstream.bucket_id ?? "" : "",
    secretRef: value?.upstream.secret_ref ?? "",
    owner: value?.owner ?? "",
  };
}

/** Distinguish a new registration from an existing destination whose live binding would move. */
function bindingChanged(
  value: RegisteredAgent | undefined,
  endpoint: string,
  credential: BucketSecretSelection
) {
  // New registrations have no previous caller grants whose destination needs review.
  if (!value) return false;
  const saved = savedBinding(value);
  return (
    endpoint !== saved.url ||
    credential.bucketID !== saved.bucketID ||
    credential.secretRef !== saved.secretRef
  );
}

/** Read routing from the Agent Card and ask only for the private credential Fused needs to call it. */
export function AgentDeploymentFields({
  draft,
  value,
  disabled,
}: {
  draft: AgentCardDraft;
  value?: RegisteredAgent;
  disabled: boolean;
}) {
  const connection = agentConnection(draft);
  const saved = savedBinding(value);
  const [preferredEndpoint, setPreferredEndpoint] = useState(saved.url);
  const [credential, setCredential] = useState<BucketSecretSelection>({
    bucketID: saved.bucketID,
    secretRef: saved.secretRef,
  });
  const [expanded, setExpanded] = useState(false);
  // Retain the reviewed endpoint while it exists; otherwise use the card's supported default and require change review.
  const endpoint = connection.endpoints.includes(preferredEndpoint)
    ? preferredEndpoint
    : connection.endpoints[0] ?? "";
  const changed = bindingChanged(value, endpoint, credential);
  const binding = JSON.stringify({ endpoint, ...credential });
  useEffect(
    /** Surface setup guidance without making credentials a prerequisite for registration. */ () => {
      // A changed binding needs review and a new protected origin needs a clear explanation.
      if (changed || (connection.requiresSecret && !saved.secretRef))
        setExpanded(true);
    },
    [changed, connection.requiresSecret, saved.secretRef]
  );

  return (
    <details
      open={expanded}
      onToggle={
        /** Preserve the user's explicit disclosure choice between edits. */ (
          event
        ) => setExpanded(event.currentTarget.open)
      }
      className="group border-t border-slate-100 pt-4"
    >
      <summary className="flex cursor-pointer list-none items-center justify-between gap-3 text-sm font-medium text-slate-700 [&::-webkit-details-marker]:hidden">
        <span>Deployment settings</span>
        <span className="flex items-center gap-2 text-xs font-normal text-slate-400">
          {/* The summary explains whether the card still needs a private origin credential. */}
          {connection.requiresSecret && !credential.secretRef
            ? "Token needed for calls"
            : "From Agent Card"}
          <ChevronDown
            className="h-4 w-4 transition-transform group-open:rotate-180"
            aria-hidden="true"
          />
        </span>
      </summary>
      <div className="mt-3 space-y-4">
        {/* Source errors leave the card editable and never offer arbitrary routing fields. */}
        {connection.error && (
          <p role="status" className="text-xs text-slate-500">
            {connection.error}
          </p>
        )}
        <AgentEndpoint
          endpoints={connection.endpoints}
          value={endpoint}
          disabled={disabled}
          onChange={setPreferredEndpoint}
        />
        {/* A parsed card is required before choosing private credentials for its origin. */}
        {!connection.error && (
          <BucketSecretPicker
            value={credential}
            onChange={setCredential}
            required={false}
            disabled={disabled}
          />
        )}
        {/* Deferred setup must never imply that a protected endpoint will receive anonymous calls. */}
        {!connection.error && connection.requiresSecret && !credential.secretRef && (
          <p className="text-xs leading-5 text-slate-500">
            You can register now. Add a bearer token before callers can discover or use this agent.
          </p>
        )}
        <label className="block text-sm">
          <FieldLabel>Owner</FieldLabel>
          <input
            name="owner"
            defaultValue={saved.owner}
            placeholder="Defaults to you"
            disabled={disabled}
            className="mt-1 min-h-11 w-full rounded-lg border border-slate-300 bg-white px-3 py-2 text-sm"
          />
        </label>
        {/* A new agent has no existing grant destination to move; updates require a fresh acknowledgement for each binding. */}
        {changed && (
          <label
            key={binding}
            className="flex items-start gap-2 text-sm text-slate-600"
          >
            <input
              type="checkbox"
              name="accept"
              required
              disabled={disabled}
              className="mt-1"
            />
            <span>I reviewed the changed endpoint or credential for this agent. <RequiredIndicator /></span>
          </label>
        )}
      </div>
    </details>
  );
}

/** Show a single declared endpoint directly; multiple supported interfaces use a finite choice. */
function AgentEndpoint({
  endpoints,
  value,
  disabled,
  onChange,
}: {
  endpoints: string[];
  value: string;
  disabled: boolean;
  onChange: (endpoint: string) => void;
}) {
  // A missing endpoint is explained by the connection status rather than an empty editable URL field.
  if (!endpoints.length)
    return <input type="hidden" name="endpoint" value="" />;
  return (
    <div className="space-y-1">
      <label
        htmlFor="agent-a2a-endpoint"
        className="text-sm font-medium text-slate-700"
      >
        A2A endpoint{" "}
        <span className="ml-1 text-xs font-normal text-slate-400">
          From Agent Card
        </span>
      </label>
      {/* Selection remains restricted to the publisher's supported interfaces. */}
      {endpoints.length > 1 ? (
        <Select
          id="agent-a2a-endpoint"
          name="endpoint"
          value={value}
          disabled={disabled}
          onChange={
            /** Pin the reviewed interface without editing the publisher document. */ (
              event
            ) => onChange(event.target.value)
          }
          className="w-full"
        >
          {endpoints.map(
            /** Stable URL values preserve the exact selected interface across renders. */ (
              url
            ) => (
              <option key={url} value={url}>
                {url}
              </option>
            )
          )}
        </Select>
      ) : (
        <>
          <code
            id="agent-a2a-endpoint"
            className="block break-all rounded-lg bg-slate-50 px-3 py-2.5 text-xs text-slate-700"
          >
            {value}
          </code>
          <input type="hidden" name="endpoint" value={value} />
        </>
      )}
    </div>
  );
}
