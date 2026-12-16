import assert from "node:assert/strict";
import test from "node:test";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";

import { AppOwnerControls } from "../components/access/AppOwnerControls.ts";

// A selected service requires a bucket accessible to both the caller and owner.
test("renders owning team and intersection-only credential choices in product language", () => {
  const html = renderToStaticMarkup(createElement(AppOwnerControls, {
    needsBucket: true,
    ownerTeams: [{ id: "team-1", name: "Support", slug: "support" }],
    ownerTeamId: "team-1",
    buckets: [{ resource_type: "BUCKET", resource_id: "bucket-1", display_name: "Support production" }],
    bucketId: "bucket-1",
    onOwnerTeamChange() {},
    onBucketChange() {},
    onCreateCredential() {},
  }));

  for (const label of ["Owning team", "Support", "Bucket", "Support production", "Create bucket", "both your access and the owning team"] ) {
    assert.match(html, new RegExp(label, "i"));
  }
  assert.doesNotMatch(html, /permission|binding|actor_allowed|team_allowed/i);
  assert.match(html, /data-track="create_builder_credential"/);
  assert.match(html, /type="button"/);
});

// The compact owner picker communicates personal ownership while retaining team credential guidance.
test("explains personal ownership and shared credential choices", () => {
  const noTeams = renderToStaticMarkup(createElement(AppOwnerControls, {
    needsBucket: true,
    ownerTeams: [], ownerTeamId: "", buckets: [], bucketId: "", onOwnerTeamChange() {}, onBucketChange() {},
  }));
  // Short personal ownership text fits beside the credential selector at narrow widths.
  assert.match(noTeams, />Personal<\/option>/i);
  // The compact form uses the selected option itself to explain personal ownership.
  assert.doesNotMatch(noTeams, /personal ownership still works/i);

  const noBuckets = renderToStaticMarkup(createElement(AppOwnerControls, {
    needsBucket: true,
    ownerTeams: [{ id: "team-1", name: "Support", slug: "support" }], ownerTeamId: "team-1", buckets: [], bucketId: "", onOwnerTeamChange() {}, onBucketChange() {},
  }));
  assert.match(noBuckets, /do not share access to a bucket/i);
});

// Removing the final service retains ownership without leaking a previous credential choice into the form.
test("agent-only apps expose only the owner selector even when buckets are available", () => {
  const html = renderToStaticMarkup(createElement(AppOwnerControls, {
    needsBucket: false, ownerTeams: [{ id: "team", name: "Support", slug: "support" }], ownerTeamId: "team",
    buckets: [{ resource_id: "old", display_name: "Old credential" }], bucketId: "old",
  }));
  assert.match(html, /Owning team/);
  assert.doesNotMatch(html, /bucket|Old credential/i);
});
