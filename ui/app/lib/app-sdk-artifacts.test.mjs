import assert from 'node:assert/strict';
import test from 'node:test';
import { readFileSync } from 'node:fs';
import { createRequire } from 'node:module';
import ts from 'typescript';
import { act, createElement } from 'react';
import { createRoot } from 'react-dom/client';
import { JSDOM } from 'jsdom';

const require = createRequire(import.meta.url);

/** Loads production TypeScript/TSX modules with explicit dependency stubs for isolated runtime tests. */
function load(modulePath, dependencies = {}) {
  const source = readFileSync(new URL(modulePath, import.meta.url), 'utf8');
  const compiled = ts.transpileModule(source, {
    fileName: modulePath,
    compilerOptions: {
      module: ts.ModuleKind.CommonJS,
      target: ts.ScriptTarget.ES2022,
      jsx: ts.JsxEmit.ReactJSX,
    },
  }).outputText;
  const exports = {};
  /** Resolves explicit test boundaries first and preserves source-relative resolution for local helpers. */
  function resolve(name) {
    // Keep stubbed transports and UI contexts scoped strictly to each test fixture.
    if (Object.hasOwn(dependencies, name)) return dependencies[name];
    // Relative imports must resolve next to the transpiled production file, not this test file.
    if (name.startsWith('.')) return require(new URL(name, new URL(modulePath, import.meta.url)).pathname);
    return require(name);
  }
  new Function('require', 'exports', compiled)(resolve, exports);
  return exports;
}

/** Runs a test callback with an isolated JSDOM window/document and restores globals afterward. */
async function withDom(run) {
  const dom = new JSDOM('<div id="root"></div>', { url: 'http://localhost' });
  const previous = {
    window: globalThis.window,
    document: globalThis.document,
    fetch: globalThis.fetch,
    act: globalThis.IS_REACT_ACT_ENVIRONMENT,
  };
  globalThis.window = dom.window;
  globalThis.document = dom.window.document;
  globalThis.IS_REACT_ACT_ENVIRONMENT = true;
  try {
    return await run(dom);
  } finally {
    dom.window.close();
    globalThis.window = previous.window;
    globalThis.document = previous.document;
    globalThis.fetch = previous.fetch;
    globalThis.IS_REACT_ACT_ENVIRONMENT = previous.act;
  }
}

/** Loads api.ts with isolated auth/transport helpers so download behavior runs without a live Engine. */
function loadApi() {
  return load('./api.ts', {
    './mcp-catalog.ts': { mcpCatalogPath: () => '/mcp/catalog' },
    './session': { getCSRFToken: () => 'csrf', purgeLegacyBrowserCredential() {} },
    './browser-request': { credentialedRequestInit: (_m, init) => init, credentialedResponseLoginPath: () => null },
    './graphql-response': { unwrapGraphQLResponse: (response) => response.data },
    './workspace-notification': { mutableWorkspaceNotificationID: (id) => id },
    './authorization-error': {
      APIRequestError: Error,
      isAuthenticationFailure: () => false,
      normalizeAPIErrorPayload: (payload) => payload,
    },
  });
}

// Verify api.sdks.download preserves legacy kind: sdk downloads, encodes valid v2 languages, and rejects traversal inputs.
test('api.sdks.download omits language for legacy sdk, encodes valid values, and rejects invalid inputs', async () => {
  await withDom(async (dom) => {
    const fetchCalls = [];
    const anchorDownloads = [];
    const revoked = [];
    // Stub blob URL lifecycle APIs that JSDOM omits while still exercising real anchor creation/removal.
    dom.window.URL.createObjectURL = () => 'blob:mock-archive';
    dom.window.URL.revokeObjectURL = (url) => revoked.push(url);
    dom.window.HTMLAnchorElement.prototype.click = function captureClick() {
      anchorDownloads.push(this.download);
    };
    globalThis.fetch = async (url, init) => {
      fetchCalls.push({ url, init });
      return {
        ok: true,
        status: 200,
        blob: async () => new dom.window.Blob(['zip-bytes']),
      };
    };

    const { api } = loadApi();

    // Legacy kind: sdk and whitespace-only values omit ?language= and filename suffixes.
    await api.sdks.download('app-1', 'billing', '1.0.0');
    await api.sdks.download('app-1', 'billing', '1.0.0', '   ');
    assert.deepEqual(
      fetchCalls.map((call) => call.url),
      ['/sdks/app-1/download', '/sdks/app-1/download'],
    );
    assert.deepEqual(anchorDownloads, ['billing-v1.0.0.zip', 'billing-v1.0.0.zip']);

    // Valid language names are normalized to lowercase, query-encoded, and suffixed onto the archive name.
    await api.sdks.download('app-2', 'billing', '2.0.0', 'TypeScript');
    await api.sdks.download('app-2', 'billing', '2.0.0', 'python_3');
    assert.deepEqual(
      fetchCalls.slice(2).map((call) => call.url),
      ['/sdks/app-2/download?language=typescript', '/sdks/app-2/download?language=python_3'],
    );
    assert.deepEqual(
      anchorDownloads.slice(2),
      ['billing-v2.0.0-typescript.zip', 'billing-v2.0.0-python_3.zip'],
    );
    assert.equal(revoked.length, 4);

    // Traversal and malformed tokens must throw before issuing any fetch or creating an anchor.
    const callsBeforeInvalid = fetchCalls.length;
    for (const invalid of ['../python', 'ts/../../x', '-leading-dash', 'py?extra=1', 'go/v2']) {
      await assert.rejects(
        () => api.sdks.download('app-2', 'billing', '2.0.0', invalid),
        /Invalid SDK language/,
      );
    }
    assert.equal(fetchCalls.length, callsBeforeInvalid);
  });
});

// Verify UnifiedAppSDKArtifacts renders download actions only for verified ready artifacts and surfaces failures.
test('UnifiedAppSDKArtifacts renders download buttons only when status is ready', async () => {
  await withDom(async (dom) => {
    const downloads = [];
    const errors = [];
    const emptyStub = () => null;
    let shouldFail = false;

    const { UnifiedAppSDKArtifacts } = load('../routes/integrations.unified-apps.$id.tsx', {
      '@remix-run/react': { useNavigate: () => () => {}, useParams: () => ({}), useSearchParams: () => [new URLSearchParams()] },
      '~/components/apps/UnifiedAppHeaderActions': { UnifiedAppHeaderActions: emptyStub },
      '~/components/apps/UnifiedAppWebhooks': { UnifiedAppWebhooks: emptyStub },
      '~/components/apps/UnifiedAppSchedules': { UnifiedAppSchedules: emptyStub },
      '~/components/apps/UnifiedAppContract': { UnifiedAppContract: emptyStub },
      '~/components/apps/UnifiedAppFeaturesInspector': { UnifiedAppFeaturesInspector: emptyStub, UnifiedAppMultiFileSourceView: emptyStub },
      '~/components/apps/UnifiedAppUsage': { UnifiedAppUsage: emptyStub },
      '~/components/apps/AppConnectedServices': { AppConnectedServices: emptyStub },
      '~/components/apps/AppExecutionEndpoint': { AppExecutionEndpoint: emptyStub },
      '~/components/apps/AppExecutionTokens': { AppExecutionTokens: emptyStub },
      '~/components/access/CurrentActorAccess': { useCurrentActorAccess: () => ({ access: null, loading: false, failed: false }) },
      '~/components/apps/AppDetailChrome': { AppDetailBackLink: emptyStub, AppDetailHeader: emptyStub, AppDetailTabs: emptyStub },
      '~/components/apps/AppVersionHistory': {},
      '~/components/apps/AppVersionSelect': { AppVersionSelect: emptyStub },
      '~/components/activity/AppActivityOverview': { AppActivityOverview: emptyStub },
      '~/components/activity/AppRequestsPanel': { AppRequestsPanel: emptyStub },
      '~/components/Toast': { useToast: () => ({ error: (message) => errors.push(message) }) },
      '~/lib/unified-app-tabs': { unifiedAppTabs: [], selectedUnifiedAppTab: () => 'overview' },
      '~/lib/app-family-deactivation': { deleteAppFamilyWithFeedback: async () => false },
      '~/lib/app-connected-services': { appConnectedServiceSelections: () => [] },
      '~/lib/current-actor-access': { hasResourcePermission: () => false, hasWorkspacePermission: () => false },
      '~/lib/unified-app-manifest-inspector': {
        manifestFromPayload: () => null,
        publicExportNamesFromManifest: () => undefined,
        repositoryUrlFromConfig: () => undefined,
        sourceFilesFromConfig: () => [],
        unwrapConfig: (value) => value,
      },
      '~/lib/api': {
        api: {
          sdks: {
            download: async (id, name, version, language) => {
              downloads.push({ id, name, version, language });
              // Simulate an Engine error on the second click to verify error surfacing via toast.
              if (shouldFail) throw new Error('Artifact checksum mismatch');
            },
          },
        },
      },
    });

    const app = {
      app_id: 'ver-2',
      app_family_id: 'fam-1',
      name: 'billing',
      description: '',
      version: '2.0.0',
      status: 'active',
      kind: 'unified_app',
      created_at: '2026-12-01T00:00:00Z',
      selections: [],
    };
    const artifacts = [
      { language: 'typescript', status: 'ready', generator_version: '1.0.0', size_bytes: 0, failure_code: '' },
      { language: 'python', status: 'pending', generator_version: '1.0.0', size_bytes: null, failure_code: '' },
      { language: 'go', status: 'failed', generator_version: '1.0.0', size_bytes: null, failure_code: 'BUILD_TIMEOUT' },
    ];

    const container = dom.window.document.getElementById('root');
    const root = createRoot(container);
    try {
      await act(async () => {
        root.render(createElement(UnifiedAppSDKArtifacts, { app, artifacts }));
      });
      const buttons = [...container.querySelectorAll('button')];
      assert.equal(buttons.length, 1);
      assert.match(buttons[0].textContent, /Download typescript/);
      assert.match(container.textContent, /0 bytes/);
      assert.match(container.textContent, /BUILD_TIMEOUT/);
      assert.doesNotMatch(container.textContent, /Download python/);
      assert.doesNotMatch(container.textContent, /Download go/);

      await act(async () => buttons[0].click());
      assert.deepEqual(downloads, [{ id: 'ver-2', name: 'billing', version: '2.0.0', language: 'typescript' }]);

      shouldFail = true;
      await act(async () => buttons[0].click());
      assert.deepEqual(errors, ['Artifact checksum mismatch']);
    } finally {
      await act(async () => root.unmount());
    }
  });
});
