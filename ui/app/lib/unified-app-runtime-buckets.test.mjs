import assert from "node:assert/strict";
import test from "node:test";
import { runtimeBucketNames, unifiedInvocationBody } from "./unified-app-runtime-buckets.ts";

// Disabled defaults retain ordinary routing while requiring an explicit public operation name.
test("runtime bucket defaults stay static and require an explicit operation", () => {
  assert.deepEqual(runtimeBucketNames(undefined), []);
  assert.deepEqual(unifiedInvocationBody({ customer: "a" }, "", [], "billing.notify"), { operation: "billing.notify", input: { customer: "a" } });
  assert.throws(() => unifiedInvocationBody({ customer: "a" }, "", [], ""), /public operation/);
});
// A finite scope must reject wildcard, duplicate, whitespace and oversized configurations.
test("runtime bucket configuration is bounded and explicit", () => {
  for (const invalid of [null, "a", ["*"], [""], ["a", "a"], [" a"], Array(33).fill("a")]) assert.throws(() => runtimeBucketNames(invalid));
  assert.deepEqual(runtimeBucketNames(["tenant-a", "tenant-b"]), ["tenant-a", "tenant-b"]);
});
// Selected credentials belong in Engine controls rather than the authored input contract.
test("invocation sends only a permitted runtime bucket", () => {
  const buckets = [{ id: "bucket-a", name: "Tenant A" }];
  assert.deepEqual(unifiedInvocationBody({ a: 1 }, "bucket-a", buckets, "customers.get"), { operation: "customers.get", input: { a: 1 }, bucket_id: "bucket-a" });
  assert.throws(() => unifiedInvocationBody({}, "bucket-b", buckets, "customers.get"));
});
