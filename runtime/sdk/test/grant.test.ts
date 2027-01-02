import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import test from 'node:test';
import { grant, trust } from '../src/index.js';
import type { GrantClaimRule, GrantTrustBinding } from '../src/index.js';

/** Verify `grant()` produces a deeply frozen, canonical Execution Grant definition across all ergonomic options. */
test('grant() builds a deeply frozen canonical Execution Grant with trust bindings and normalized TTLs', () => {
  const ghBinding = trust.github({
    name: 'ci-deploy',
    ownerId: '12345678',
    repo: 'acme/billing-service',
    env: 'production',
    ref: 'refs/heads/main',
    workflowRef: 'acme/billing-service/.github/workflows/deploy.yml@refs/heads/main',
    maxTtl: '10m',
  });
  const k8sBinding = trust.k8s({
    name: 'prod-worker',
    provider: 'eks-prod',
    namespace: 'billing',
    serviceAccount: 'billing-worker',
    actorProvider: 'okta-users',
    actorAudience: 'https://billing.acme.example',
    actorClaimKey: 'sub',
    maxTtl: 600,
  });

  const def = grant('billing-workload', {
    ownerTeam: 'team-billing',
    bucket: 'billing-prod',
    serviceBuckets: { 'acme-billing': 'billing-prod' },
    webhookBuckets: { 'acme-billing': 'billing-hooks-prod' },
    allow: ['acme-billing:getInvoice', 'billing-ops:refundInvoice'],
    events: ['acme-billing:invoice.paid'],
    transports: ['runtime', 'mcp', 'runtime'],
    versionPins: { 'acme-billing': '1.0.0', 'billing-ops': '1.0.0' },
    bindingMode: 'dynamic',
    actorMode: 'optional',
    defaultTtl: '10m',
    maxTtl: '15m',
    capTtlToSubjectExp: true,
    allowStaticTokens: false,
    allowDeveloperMint: true,
    canDelegate: true,
    maxChildTtl: '5m',
    rateLimitRpm: 120,
    concurrencyLimit: 10,
    trust: [ghBinding, k8sBinding],
  });

  assert.equal(def.kind, 'execution_grant');
  assert.equal(def.name, 'billing-workload');
  assert.equal(def.ownerTeam, 'team-billing');
  assert.equal(def.bucket, 'billing-prod');
  assert.deepEqual(def.serviceBuckets, { 'acme-billing': 'billing-prod' });
  assert.deepEqual(def.webhookBuckets, { 'acme-billing': 'billing-hooks-prod' });
  assert.deepEqual(def.allow, ['acme-billing:getInvoice', 'billing-ops:refundInvoice']);
  assert.deepEqual(def.events, ['acme-billing:invoice.paid']);
  // Duplicate transport entries are deduplicated in declaration order.
  assert.deepEqual(def.transports, ['runtime', 'mcp']);
  assert.deepEqual(def.versionPins, { 'acme-billing': '1.0.0', 'billing-ops': '1.0.0' });
  assert.equal(def.bindingMode, 'dynamic');
  assert.equal(def.actorMode, 'optional');
  assert.equal(def.defaultTtlSec, 600);
  assert.equal(def.maxTtlSec, 900);
  assert.equal(def.maxChildTtlSec, 300);
  assert.equal(def.capTtlToSubjectExp, true);
  assert.equal(def.allowStaticTokens, false);
  assert.equal(def.allowDeveloperMint, true);
  assert.equal(def.canDelegate, true);
  assert.equal(def.rateLimitRpm, 120);
  assert.equal(def.concurrencyLimit, 10);
  assert.equal(def.trust?.length, 2);

  // Confirm deep immutability so authored grant specs cannot be tampered with post-construction.
  assert.equal(Object.isFrozen(def), true);
  assert.equal(Object.isFrozen(def.allow), true);
  assert.equal(Object.isFrozen(def.serviceBuckets), true);
  assert.equal(Object.isFrozen(def.trust), true);
  assert.equal(Object.isFrozen(def.trust?.[0]), true);
  assert.equal(Object.isFrozen(def.trust?.[0]?.claimRules), true);
  assert.equal(Object.isFrozen(def.trust?.[1]?.claimRules[0]?.path), true);

  // Confirm JSON round-trip preserves clean canonical keys without undefined placeholders.
  const minimal = grant('events-only', { events: ['acme-billing:invoice.paid'] });
  assert.deepEqual(Object.keys(minimal), ['kind', 'name', 'events']);
  assert.equal(JSON.parse(JSON.stringify(minimal)).name, 'events-only');
});

/** Verify `grant()` fails closed on empty scopes, invalid names, inverted TTLs, unknown options, and bad enums. */
test('grant() fails closed on invalid names, empty scopes, TTL violations, unknown options, and duplicate trust names', () => {
  // Invalid grant names (empty, whitespace, flag-like leading hyphen, path separators, traversal).
  for (const badName of ['', '   ', 'bad name', '-flag', 'a/b', 'a..b', 'bad\nname']) {
    assert.throws(() => grant(badName, { allow: ['acme:ping'] }), /Invalid Fused grant name/);
  }

  // Missing or empty scope lists fail closed.
  assert.throws(() => grant('empty-1', {}), /at least one allow operation or events entry/);
  assert.throws(() => grant('empty-2', { allow: [], events: [] }), /at least one allow operation or events entry/);

  // Unknown keys (typos) and symbol keys fail closed immediately.
  assert.throws(
    () => grant('typo', { allow: ['acme:ping'], defaultTTL: '10m' } as never),
    /does not allow option "defaultTTL"/,
  );
  const withSymbol = { allow: ['acme:ping'], [Symbol('hidden')]: true };
  assert.throws(() => grant('sym', withSymbol as never), /symbol keys/);

  // Invalid ownerTeam slugs fail closed.
  for (const badTeam of ['', 'Team-Billing', '-team', 'team billing', 'team..billing']) {
    assert.throws(() => grant('bad-team', { allow: ['acme:ping'], ownerTeam: badTeam }), /ownerTeam/);
  }

  // Invalid transports, bindingMode, and actorMode fail closed.
  assert.throws(() => grant('bad-tr-empty', { allow: ['acme:ping'], transports: [] }), /transports/);
  assert.throws(() => grant('bad-tr-val', { allow: ['acme:ping'], transports: ['grpc' as never] }), /transport/);
  assert.throws(() => grant('bad-bind', { allow: ['acme:ping'], bindingMode: 'auto' as never }), /bindingMode/);
  assert.throws(() => grant('bad-actor', { allow: ['acme:ping'], actorMode: 'strict' as never }), /actorMode/);

  // Invalid TTL syntax, out-of-range bounds, and inverted TTL relationships fail closed.
  for (const badTtl of ['', '0s', '59s', '3601s', '-10s', '10.5m', '500ms', 59, 3601, Number.NaN, 120.5]) {
    assert.throws(() => grant('bad-ttl', { allow: ['acme:ping'], defaultTtl: badTtl as never }));
    assert.throws(() => grant('bad-max', { allow: ['acme:ping'], maxTtl: badTtl as never }));
  }
  assert.throws(
    () => grant('inverted-ttl', { allow: ['acme:ping'], defaultTtl: '15m', maxTtl: '10m' }),
    /defaultTtl cannot exceed maxTtl/,
  );
  assert.throws(
    () => grant('child-gt-max', { allow: ['acme:ping'], maxTtl: '10m', maxChildTtl: '12m' }),
    /maxChildTtl cannot exceed maxTtl/,
  );
  assert.throws(() => grant('child-zero', { allow: ['acme:ping'], maxChildTtl: 0 }), /maxChildTtl/);

  // Non-boolean toggles and invalid quota integers fail closed.
  assert.throws(() => grant('bad-bool', { allow: ['acme:ping'], canDelegate: 'true' as never }), /canDelegate/);
  assert.throws(() => grant('bad-rpm', { allow: ['acme:ping'], rateLimitRpm: 0 }), /rateLimitRpm/);
  assert.throws(() => grant('bad-conc', { allow: ['acme:ping'], concurrencyLimit: -1 }), /concurrencyLimit/);

  // Duplicate trust binding names and non-builder trust entries fail closed.
  const b1 = trust.gcp({ name: 'dup-binding', sub: '110248495921238986420' });
  const b2 = trust.gcp({ name: 'dup-binding', email: 'svc@proj.iam.gserviceaccount.com' });
  assert.throws(() => grant('dup-trust', { allow: ['acme:ping'], trust: [b1, b2] }), /Duplicate Fused grant trust binding name/);
  assert.throws(
    () => grant('forged-trust', { allow: ['acme:ping'], trust: [{ kind: 'wrong', name: 'x', provider: 'p', claimRules: [] } as unknown as GrantTrustBinding] }),
    /trust\.\* builders/,
  );

  // Compound valid duration strings and numeric strings parse accurately.
  const compound = grant('compound-ttl', {
    allow: ['acme:ping'],
    defaultTtl: '1m30s',
    maxTtl: '1h',
    maxChildTtl: '45',
  });
  assert.equal(compound.defaultTtlSec, 90);
  assert.equal(compound.maxTtlSec, 3600);
  assert.equal(compound.maxChildTtlSec, 45);
});

/** Verify `trust.github()` compiles non-regex claimRules and enforces GitHub anti-confused-deputy guardrails. */
test('trust.github() defaults provider to github-actions and enforces immutable ownerId/repoId + repo/workflow scoping', () => {
  const withOwnerAndRepo = trust.github({
    name: 'deploy',
    ownerId: '12345678',
    repo: 'acme/api',
    env: 'production',
  });
  assert.equal(withOwnerAndRepo.provider, 'github-actions');
  assert.deepEqual(withOwnerAndRepo.claimRules, [
    { claim: 'repository_owner_id', op: 'eq', value: '12345678' },
    { claim: 'repository', op: 'eq', value: 'acme/api' },
    { claim: 'environment', op: 'eq', value: 'production' },
  ]);

  // Immutable `repoId` alone satisfies both immutable ID and repo scoping (matching Engine oidcverify).
  const withRepoIdOnly = trust.github({
    name: 'repo-id-only',
    provider: 'github-enterprise',
    repoId: '99887766',
  });
  assert.equal(withRepoIdOnly.provider, 'github-enterprise');
  assert.deepEqual(withRepoIdOnly.claimRules, [{ claim: 'repository_id', op: 'eq', value: '99887766' }]);

  // `ownerId` + `workflowRef` also satisfies GitHub guardrails.
  const withWorkflow = trust.github({
    name: 'workflow-only',
    ownerId: '12345678',
    workflowRef: 'acme/api/.github/workflows/release.yml@refs/heads/main',
  });
  assert.deepEqual(withWorkflow.claimRules, [
    { claim: 'repository_owner_id', op: 'eq', value: '12345678' },
    { claim: 'job_workflow_ref', op: 'eq', value: 'acme/api/.github/workflows/release.yml@refs/heads/main' },
  ]);

  // Confused-deputy bypasses must fail closed: mutable repo alone, ownerId alone, workflowRef alone, or wildcards.
  assert.throws(() => trust.github({ name: 'bad-1', repo: 'acme/api' }), /requires ownerId or repoId/);
  assert.throws(() => trust.github({ name: 'bad-2', ownerId: '12345678' }), /requires ownerId or repoId/);
  assert.throws(
    () => trust.github({ name: 'bad-3', workflowRef: 'acme/api/.github/workflows/ci.yml@refs/heads/main' }),
    /requires ownerId or repoId/,
  );
  assert.throws(
    () => trust.github({ name: 'bad-wild', ownerId: '12345678', repo: 'acme/*' }),
    /wildcards are not permitted/,
  );
});

/** Verify `trust.k8s()` pins both Kubernetes namespace and serviceaccount.name without wildcards. */
test('trust.k8s() pins kubernetes.io namespace and serviceaccount.name and rejects wildcards or missing fields', () => {
  const binding = trust.k8s({
    name: 'k8s-billing',
    provider: 'eks-prod',
    namespace: 'payments',
    serviceAccount: 'checkout-worker',
    maxTtl: '5m',
  });
  assert.equal(binding.provider, 'eks-prod');
  assert.equal(binding.maxTtlSec, 300);
  assert.deepEqual(binding.claimRules, [
    { path: ['kubernetes.io', 'namespace'], op: 'eq', value: 'payments' },
    { path: ['kubernetes.io', 'serviceaccount', 'name'], op: 'eq', value: 'checkout-worker' },
  ]);

  // Reject wildcards, colons, empty segments, and missing provider fail-closed.
  assert.throws(
    () => trust.k8s({ name: 'bad-ns', provider: 'eks-prod', namespace: '*', serviceAccount: 'worker' }),
    /must not contain "\*" or ":"/,
  );
  assert.throws(
    () => trust.k8s({ name: 'bad-sa', provider: 'eks-prod', namespace: 'payments', serviceAccount: 'worker:*' }),
    /must not contain "\*" or ":"/,
  );
  assert.throws(
    () => trust.k8s({ name: 'no-prov', provider: '', namespace: 'payments', serviceAccount: 'worker' }),
    /trust provider/,
  );
});

/** Verify `trust.gcp()` defaults provider to `gcp`, enforces `sub` or `email`, and auto-adds `email_verified === true`. */
test('trust.gcp() requires sub or email and auto-appends boolean email_verified eq true for email bindings', () => {
  const emailBinding = trust.gcp({
    name: 'cloud-run-email',
    email: 'billing@prod-proj.iam.gserviceaccount.com',
  });
  assert.equal(emailBinding.provider, 'gcp');
  assert.deepEqual(emailBinding.claimRules, [
    { claim: 'email', op: 'eq', value: 'billing@prod-proj.iam.gserviceaccount.com' },
    { claim: 'email_verified', op: 'eq', value: true },
  ]);

  const subBinding = trust.gcp({
    name: 'cloud-run-sub',
    provider: 'gcp-prod',
    sub: '110248495921238986420',
  });
  assert.equal(subBinding.provider, 'gcp-prod');
  assert.deepEqual(subBinding.claimRules, [{ claim: 'sub', op: 'eq', value: '110248495921238986420' }]);

  // Fail closed when neither `sub` nor `email` is supplied.
  assert.throws(() => trust.gcp({ name: 'empty-gcp' }), /requires at least one of sub or email/);
});

/** Verify `trust.oidc()` converts convenience `claims`, validates raw `claimRules`, and enforces anti-confused-deputy rules. */
test('trust.oidc() compiles convenience claims + raw claimRules and enforces strict non-regex and identity guardrails', () => {
  const binding = trust.oidc({
    name: 'entra-worker',
    provider: 'entra-corp',
    claims: {
      oid: '99112233-4455-6677-8899-aabbccddeeff',
      tenant_ver: 2,
      mfa: true,
    },
    claimRules: [
      { claim: 'roles', op: 'contains', value: 'billing.writer' },
      { claim: 'env', op: 'in', values: ['prod', 'canary'] },
      { claim: 'repository', op: 'prefix', value: 'acme/' },
      { claim: 'actor_tag', op: 'exists' },
    ],
    actorProvider: 'okta-users',
    actorAudience: 'https://api.acme.example',
    actorClaimKey: 'email',
    actorClaimRules: [{ claim: 'email_verified', op: 'eq', value: true }],
    maxTtl: '10m',
  });

  assert.equal(binding.provider, 'entra-corp');
  assert.equal(binding.actorProvider, 'okta-users');
  assert.equal(binding.actorAudience, 'https://api.acme.example');
  assert.equal(binding.actorClaimKey, 'email');
  assert.equal(binding.maxTtlSec, 600);
  assert.deepEqual(binding.claimRules, [
    { claim: 'oid', op: 'eq', value: '99112233-4455-6677-8899-aabbccddeeff' },
    { claim: 'tenant_ver', op: 'eq', value: 2 },
    { claim: 'mfa', op: 'eq', value: true },
    { claim: 'roles', op: 'contains', value: 'billing.writer' },
    { claim: 'env', op: 'in', values: ['prod', 'canary'] },
    { claim: 'repository', op: 'prefix', value: 'acme/' },
    { claim: 'actor_tag', op: 'exists' },
  ]);
  assert.deepEqual(binding.actorClaimRules, [{ claim: 'email_verified', op: 'eq', value: true }]);

  // Universal anti-confused-deputy failures: non-identity claims only or mere `exists` on `sub`.
  assert.throws(
    () => trust.oidc({ name: 'no-id', provider: 'idp', claims: { environment: 'prod' } }),
    /strong identity claim/,
  );
  assert.throws(
    () => trust.oidc({ name: 'exists-only', provider: 'idp', claimRules: [{ claim: 'sub', op: 'exists' }] }),
    /strong identity claim/,
  );

  // Invalid operators, bad prefixes, floats, mixed claim+path, deep paths, and K8s bypasses fail closed.
  const invalidRuleCases: GrantClaimRule[][] = [
    [{ claim: 'sub', op: 'regex' as never, value: '.*' }],
    [{ claim: 'sub', op: 'prefix', value: 'org/app' }],
    [{ claim: 'sub', op: 'prefix', value: '/' }],
    [{ claim: 'sub', op: 'eq', value: 1.5 }],
    [{ claim: 'sub', path: ['sub'], op: 'eq', value: 'u1' }],
    [{ path: ['a', 'b', 'c', 'd', 'e', 'f', 'g', 'h', 'i'], op: 'eq', value: 'x' }],
    [{ claim: 'sub', op: 'in', values: [] }],
    [{ claim: 'sub', op: 'exists', value: 'unexpected' }],
    [{ path: ['kubernetes.io', 'serviceaccount', 'name'], op: 'eq', value: 'worker' }],
    [{ claim: 'sub', op: 'eq', value: 'system:serviceaccount:payments:*' }],
  ];
  for (const rules of invalidRuleCases) {
    assert.throws(() => trust.oidc({ name: 'bad-rule', provider: 'idp', claimRules: rules }));
  }

  // Verify K8s exact `sub` rule passes via `trust.oidc` as well.
  const k8sViaSub = trust.oidc({
    name: 'k8s-sub',
    provider: 'eks-prod',
    claimRules: [{ claim: 'sub', op: 'eq', value: 'system:serviceaccount:payments:checkout-worker' }],
  });
  assert.equal(k8sViaSub.claimRules[0]?.value, 'system:serviceaccount:payments:checkout-worker');
});

/** Verify `src/grant.ts` keeps zero Node built-in or external runtime dependencies for Edge/DOM portability. */
test('grant.ts has zero external or Node built-in imports', () => {
  const source = readFileSync(resolve(import.meta.dirname, '../../src/grant.ts'), 'utf8');
  assert.equal(/from\s+['"]node:/.test(source), false);
  assert.equal(/import\(['"]node:/.test(source), false);
});

/** Verify `grant()` admits surface-qualified `/mcp` and `/a2a` operations & wildcards while keeping pins/buckets base-keyed. */
test('grant() validates surface-qualified MCP and A2A operations and rejects surface-keyed pins or buckets', () => {
  const def = grant('multi-surface-agent', {
    bucket: 'prod',
    serviceBuckets: { stripe: 'stripe-prod', '@local/github-mcp': 'gh-prod' },
    webhookBuckets: { '@local/github-mcp': 'gh-hooks' },
    versionPins: { stripe: '1.0.0', '@local/github-mcp': '2' },
    allow: [
      'stripe:getInvoice',
      'stripe/mcp:get_stripe_account_info',
      'stripe/mcp:*',
      '@local/github-mcp/mcp:get_me',
      '@local/github-mcp/mcp:*',
      'dispute-agent/a2a:sendMessage',
      '@org/dispute-agent/a2a:*',
    ],
  });

  assert.deepEqual(def.allow, [
    'stripe:getInvoice',
    'stripe/mcp:get_stripe_account_info',
    'stripe/mcp:*',
    '@local/github-mcp/mcp:get_me',
    '@local/github-mcp/mcp:*',
    'dispute-agent/a2a:sendMessage',
    '@org/dispute-agent/a2a:*',
  ]);
  assert.deepEqual(def.versionPins, { stripe: '1.0.0', '@local/github-mcp': '2' });
  assert.deepEqual(def.serviceBuckets, { stripe: 'stripe-prod', '@local/github-mcp': 'gh-prod' });

  // Reject unknown surfaces, extra slashes, inline version pins, and global wildcards in `allow`.
  for (const badOp of [
    'stripe/foo:bar',
    '@local/stripe/foo:bar',
    'stripe/mcp/extra:tool',
    '@local/stripe/mcp/extra:tool',
    'stripe/mcp@1.0.0:tool',
    '@local/stripe/mcp@1.0.0:tool',
    '*:get_me',
    '*:*',
    'stripe:get*',
  ]) {
    assert.throws(() => grant('bad-allow', { allow: [badOp] }), /Invalid Fused grant allow/);
  }

  // Reject surface-qualified keys in `versionPins`, `serviceBuckets`, and `webhookBuckets`.
  for (const badTarget of ['stripe/mcp', 'stripe/a2a', '@local/stripe/mcp', '@local/stripe/a2a', 'stripe@1.0.0']) {
    assert.throws(
      () => grant('bad-pin', { allow: ['stripe/mcp:get_me'], versionPins: { [badTarget]: '1.0.0' } }),
      /Invalid Fused grant versionPins target/,
    );
    assert.throws(
      () => grant('bad-svc-bkt', { allow: ['stripe/mcp:get_me'], serviceBuckets: { [badTarget]: 'prod' } }),
      /Invalid Fused grant serviceBuckets target/,
    );
    assert.throws(
      () => grant('bad-hook-bkt', { allow: ['stripe/mcp:get_me'], webhookBuckets: { [badTarget]: 'prod' } }),
      /Invalid Fused grant webhookBuckets target/,
    );
  }
});
