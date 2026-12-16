import { useId, useState } from "react";
import type { Bucket } from "~/lib/api";
import {
  hasResourcePermission,
  hasWorkspacePermission,
} from "~/lib/current-actor-access";
import {
  bucketSecretName,
  bucketSecretOptions,
} from "~/lib/bucket-secret-options";
import { FieldLabel } from "~/components/forms/FieldLabel";
import { Select } from "~/components/forms/Select";
import { BucketCreateModal } from "./BucketCreateModal";
import { CreateSecretDialog } from "./SecretReferenceField";
import { CreateCredentialButton } from "./CreateCredentialButton";
import { useBucketSecretChoices } from "./useBucketSecretChoices";

export type BucketSecretSelection = { bucketID: string; secretRef: string };

/** Select a pinned bucket and generic secret by name, with existing in-place creation flows. */
export function BucketSecretPicker({
  value,
  onChange,
  required,
  disabled,
}: {
  value: BucketSecretSelection;
  onChange: (next: BucketSecretSelection) => void;
  required: boolean;
  disabled: boolean;
}) {
  const id = useId();
  const choices = useBucketSecretChoices(value.bucketID);
  const [createBucket, setCreateBucket] = useState(false);
  const [createSecret, setCreateSecret] = useState(false);
  const [error, setError] = useState("");

  /** Recheck live authorization and select the created bucket without retaining another bucket's secret. */
  async function bucketCreated(_name: string, bucket: Bucket) {
    const available = await choices.load();
    // Creation is not a substitute for the authority to delegate this bucket's credentials.
    if (
      !available.some(
        /** Match the created identity, not a potentially reused display name. */ (
          item
        ) => item.id === bucket.id
      )
    )
      throw new Error(
        "Bucket created, but it is not available for this agent. Check bucket access and retry selection."
      );
    onChange({ bucketID: bucket.id, secretRef: "" });
    setError("");
  }

  /** Select only the new secret's authorized bucket after the dialog has completed its explicit write. */
  function secretCreated(reference: string, bucket: Bucket) {
    setCreateSecret(false);
    void choices
      .load()
      .then(
        /** A dialog can choose another bucket, so recheck its exact identity before binding it. */ (
          available
        ) => {
          if (
            !available.some(
              /** Only authorized bucket identities may enter the registration draft. */ (
                item
              ) => item.id === bucket.id
            )
          ) {
            setError(
              "Secret saved, but its bucket is not available for this agent. Choose an authorized bucket."
            );
            return;
          }
          onChange({ bucketID: bucket.id, secretRef: reference });
          choices.refreshSecrets();
          setError("");
        }
      )
      .catch(
        /** The secret was already saved; a metadata failure must not trigger another write. */ () =>
          setError("Secret saved. Reload buckets to select it.")
      );
  }

  /** Switching buckets clears the old secret atomically so a name cannot bind to the wrong destination. */
  function selectBucket(bucketID: string) {
    onChange({ bucketID, secretRef: "" });
    setError("");
  }

  return (
    <div className="space-y-3">
      <div className="flex items-center justify-between gap-3">
        <label htmlFor={`${id}-bucket`} className="text-sm">
          <FieldLabel required={required}>Credential bucket</FieldLabel>
        </label>
        {/* Workspace management allows bucket creation; scoped secret access does not. */}
        {hasWorkspacePermission(choices.access, "bucket.manage") && (
          <CreateCredentialButton
            disabled={disabled || choices.loading}
            onClick={
              /** Open the shared creation dialog without leaving the registration draft. */ () =>
                setCreateBucket(true)
            }
          />
        )}
      </div>
      <BucketChoice
        id={id}
        value={value}
        required={required}
        disabled={disabled}
        choices={choices}
        onSelect={selectBucket}
      />
      <BucketSecretChoices
        id={id}
        value={value}
        onChange={onChange}
        disabled={disabled}
        choices={choices}
        onCreate={
          /** Secret values remain inside the existing private dialog. */ () =>
            setCreateSecret(true)
        }
      />
      <input type="hidden" name="bucket" value={value.bucketID} />
      <input type="hidden" name="secret" value={value.secretRef} />
      {/* Failed reads never masquerade as an empty bucket catalogue or erase the current selection. */}
      {(choices.error || error) && (
        <div role="alert" className="text-xs text-red-700">
          {choices.error || error}
          <button
            type="button"
            disabled={disabled || choices.loading}
            onClick={
              /** Retrying discovery never repeats bucket or secret creation. */ () =>
                void choices
                  .load()
                  .catch(/** The hook owns the visible retry error. */ () => {})
            }
            className="ml-2 underline"
          >
            Reload buckets
          </button>
        </div>
      )}
      <BucketCreateModal
        open={createBucket}
        onClose={
          /** Dismissal preserves the enclosing draft. */ () =>
            setCreateBucket(false)
        }
        onCreated={bucketCreated}
      />
      {/* Unmount on close clears secret values retained by the dialog. */}
      {createSecret && (
        <CreateSecretDialog
          initialBucketId={value.bucketID}
          onClose={
            /** Cancel leaves the selected secret unchanged. */ () =>
              setCreateSecret(false)
          }
          onCreated={secretCreated}
        />
      )}
    </div>
  );
}

/** Show only secret names belonging to the currently selected bucket, including a retained saved reference. */
function BucketSecretChoices({
  id,
  value,
  onChange,
  disabled,
  choices,
  onCreate,
}: {
  id: string;
  value: BucketSecretSelection;
  onChange: (next: BucketSecretSelection) => void;
  disabled: boolean;
  choices: ReturnType<typeof useBucketSecretChoices>;
  onCreate: () => void;
}) {
  // An anonymous connection has no secret destination to enumerate or create within.
  if (!value.bucketID) return null;
  const options = bucketSecretOptions(choices.secrets.items, value.secretRef);
  const missing =
    value.secretRef &&
    !options.some(
      /** Compare full references so saved syntax is retained exactly. */ (
        item
      ) => item.reference === value.secretRef
    );
  return (
    <div className="space-y-2">
      <div className="flex items-center justify-between gap-3">
        <label htmlFor={`${id}-secret`} className="text-sm">
          <FieldLabel required>Bearer token</FieldLabel>
        </label>
        {/* Metadata read permission does not grant permission to create or replace a secret. */}
        {hasResourcePermission(
          choices.access,
          "credentials.manage",
          "BUCKET",
          value.bucketID
        ) && (
          <CreateCredentialButton
            disabled={disabled || choices.loading}
            onClick={onCreate}
          >
            Create secret
          </CreateCredentialButton>
        )}
      </div>
      <Select
        id={`${id}-secret`}
        searchable
        searchPlaceholder="Search secrets…"
        required
        value={value.secretRef}
        disabled={disabled || choices.secrets.loading}
        onChange={
          /** The parent receives a reference only, never secret material. */ (
            event
          ) => onChange({ ...value, secretRef: event.target.value })
        }
        className="w-full"
      >
        <option value="">Choose a secret</option>
        {/* A temporarily unavailable saved secret remains reviewable rather than silently cleared. */}
        {missing && (
          <option value={value.secretRef}>
            {bucketSecretName(value.secretRef) || "Current secret"} (saved
            reference)
          </option>
        )}
        {options.map(
          /** Human-readable names select the matching pinned reference. */ (
            item
          ) => (
            <option key={item.reference} value={item.reference}>
              {item.name}
            </option>
          )
        )}
      </Select>
      <SecretLookupStatus
        choices={choices}
        disabled={disabled}
        empty={options.length === 0}
      />
    </div>
  );
}

/** Keep exact saved bucket identity visible while offering authorized names from the catalogue. */
function BucketChoice({
  id,
  value,
  required,
  disabled,
  choices,
  onSelect,
}: {
  id: string;
  value: BucketSecretSelection;
  required: boolean;
  disabled: boolean;
  choices: ReturnType<typeof useBucketSecretChoices>;
  onSelect: (bucketID: string) => void;
}) {
  return (
    <Select
      id={`${id}-bucket`}
      searchable
      searchPlaceholder="Search buckets…"
      required={required}
      value={value.bucketID}
      disabled={disabled || choices.loading}
      onChange={
        /** Selection carries a bucket identity while its name remains presentation-only. */ (
          event
        ) => onSelect(event.target.value)
      }
      className="w-full"
    >
      {/* Leaving this empty defers protected setup or clears a previously configured credential. */}
      <option value="">
        {required ? "Choose a bucket" : "No bucket"}
      </option>
      {/* Keep saved bindings visible if permissions or catalogue loading temporarily hide their bucket. */}
      {value.bucketID &&
        !choices.buckets.some(
          /** A loaded name replaces the retained identity placeholder. */ (
            bucket
          ) => bucket.id === value.bucketID
        ) && (
          <option value={value.bucketID}>Current bucket (unavailable)</option>
        )}
      {choices.buckets.map(
        /** Offer only buckets authorized for credential use. */ (bucket) => (
          <option key={bucket.id} value={bucket.id}>
            {bucket.name}
          </option>
        )
      )}
    </Select>
  );
}

/** Distinguish empty authorized metadata from lookup errors without discarding a saved reference. */
function SecretLookupStatus({
  choices,
  disabled,
  empty,
}: {
  choices: ReturnType<typeof useBucketSecretChoices>;
  disabled: boolean;
  empty: boolean;
}) {
  return (
    <>
      {/* Empty results remain distinct from authorization or transport failures. */}
      {!choices.secrets.loading && !choices.secrets.error && empty && (
        <p className="text-xs text-slate-500">
          No bucket secrets yet. Create one to store this agent's bearer token.
        </p>
      )}
      {choices.secrets.error && (
        <p role="alert" className="text-xs text-red-700">
          {choices.secrets.error}
          <button
            type="button"
            disabled={disabled}
            onClick={choices.refreshSecrets}
            className="ml-2 underline"
          >
            Retry
          </button>
        </p>
      )}
    </>
  );
}
