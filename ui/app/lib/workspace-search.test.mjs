import { Select } from "../components/forms/Select.ts";
import assert from 'node:assert/strict';
import test from 'node:test';
import { readFileSync } from 'node:fs';
import { createRequire } from 'node:module';
import ts from 'typescript';
import { act, createElement, useState, useCallback } from 'react';
import { createRoot } from 'react-dom/client';
import { JSDOM } from 'jsdom';
const require = createRequire(import.meta.url);

// Resolve the production dropdown through Node while retaining normal JSX/runtime dependencies.
function requireDiagnostics(name) {
  // Vite aliases need an explicit mapping in the CommonJS component fixture.
  if (name === "~/components/forms/Select") return { Select };
  return require(name);
}

// Load the shared diagnostic boundary so route imports resolve without replacing its behavior.
function loadImportDiagnostics() {
  const source = readFileSync(new URL('../components/ImportDiagnostics.tsx', import.meta.url), 'utf8');
  const compiled = ts.transpileModule(source, { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022, jsx: ts.JsxEmit.ReactJSX } }).outputText;
  const exports = {};
  new Function('require', 'exports', compiled)(requireDiagnostics, exports);
  return exports;
}

// Exercise search orchestration while isolating unrelated navigation presentation and remote transport.
test('workspace search handles partial text, clearing, pagination, history and stale responses', async () => {
  const dom = new JSDOM('<div id="root"></div>');
  const previous = { window: globalThis.window, document: globalThis.document, act: globalThis.IS_REACT_ACT_ENVIRONMENT };
  globalThis.window = dom.window; globalThis.document = dom.window.document; globalThis.IS_REACT_ACT_ENVIRONMENT = true;
  let props, params, navigate, hold = false;
  const requests = [], pending = [], catalogQueries = [];
  // Retain URL state through real React renders, including navigation initiated outside the search field.
  function useSearchParams() {
    const [value, setValue] = useState(new URLSearchParams('page=2'));
    params = value; navigate = setValue;
    const update = useCallback(next => setValue(current => typeof next === 'function' ? next(current) : next), []);
    return [value, update];
  }
  // Capture the production route's list contract without importing unrelated card and modal UI.
  function List(value) {
    props = value;
    return createElement('div', { 'data-service-list': value.viewType });
  }
  // Shared chrome and unused drawers remain inert so the regression focuses on search orchestration.
  function Hidden() { return null; }
  const dependencies = {
    '~/components/ImportDiagnostics': loadImportDiagnostics(),
    '~/components/layout/CataloguePageHeader': { CataloguePageHeader: Hidden },
    '~/components/layout/IntegrationSourceTabs': { IntegrationSourceTabs: Hidden },
    '@remix-run/react': { useSearchParams, useNavigate: () => () => {}, useRouteLoaderData: () => ({ isAuth: true }) },
    '~/lib/api': { api: {
      // Registry matches include an enabled service and one available to add; the UI retains membership markers.
      graphql: async (_document, { q }) => {
        catalogQueries.push(q);
        return { searchServices: [{ id: 'demo', name: 'Demo CRM' }, { id: 'available', name: 'Demo Billing' }] };
      },
      workspace: {
      // Membership is intentionally stable so result emptiness cannot change catalogue defaults.
      getServiceIds: async () => ['demo'],
      // Deferred pages reproduce the older-request-finishes-last failure deterministically.
      getServicesPage: async (limit, offset, names, q) => {
        requests.push({ limit, offset, names, q });
        const data = Array.from({ length: 25 }, (_, index) => ({ id: `local-${index}`, name: `${q || 'browse'}:${index}` }));
        const result = { data: data.slice(offset, offset + limit), total: data.length };
        if (hold) return new Promise(resolve => pending.push(() => resolve(result)));
        return result;
      },
    } } },
    '~/components/IntegrationsListTab': { default: List, fromActivatedService: value => value, fromService: value => value },
    '~/components/ExtractionWizard': { default: Hidden },
    '~/components/notifications/useActiveDiscoverySessions': { notifyDiscoverySessionsChanged: () => {} },
    '~/components/DefineServiceDrawer': { DefineServiceDrawer: Hidden },
    '~/components/Toast': { useToast: () => ({}) },
    '~/lib/authorization-error': {},
    '~/lib/current-actor-access': { hasWorkspacePermission: () => false, loadCurrentActorAccess: async () => null },
    '~/lib/discovery-navigation': { discoveryNavigationFromQuery: () => ({ sessionID: null }) },
  };
  const source = readFileSync(new URL('../routes/integrations._index.tsx', import.meta.url), 'utf8');
  const compiled = ts.transpileModule(source, { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022, jsx: ts.JsxEmit.ReactJSX } }).outputText;
  const exports = {};
  new Function('require', 'exports', compiled)(name => dependencies[name] ?? require(name), exports);
  const root = createRoot(document.getElementById('root'));
  // Flush the real debounce rather than bypassing the typing path with form submission.
  async function type(query) {
    await act(async () => props.setQuery(query));
    await act(async () => new Promise(resolve => setTimeout(resolve, 450)));
  }
  try {
    await act(async () => root.render(createElement(exports.default)));
    assert.equal(requests.at(-1).offset, 10);
    assert.equal(catalogQueries.length, 0, 'established workspaces keep catalogue browsing collapsed');
    assert.equal(props.searchPlaceholder, 'Search workspace and catalog');
    await type('DeMo');
    assert.deepEqual(requests.at(-1), { limit: 10, offset: 0, names: undefined, q: 'DeMo' });
    assert.equal(params.get('page'), '1');
    assert.equal(catalogQueries.at(-1), 'DeMo', 'one search automatically queries Registry as well as Engine');
    assert.equal(props.viewType, 'search');
    assert.equal(document.querySelectorAll('[data-service-list]').length, 1, 'both sources share one result list');
    assert.equal(props.totalItems, 26, 'existing Registry membership is not counted twice');
    assert.deepEqual(props.activeServiceIds, ['demo']);
    assert.equal(document.querySelector('[role="switch"]'), null, 'search does not require a separate catalogue toggle');
    await act(async () => props.onPageChange(2));
    assert.equal(requests.at(-1).offset, 10); assert.equal(requests.at(-1).q, 'DeMo');
    assert.equal(props.integrations.length, 10);
    await act(async () => props.onPageChange(3));
    assert.equal(props.integrations.length, 6, 'Registry matches fill the final workspace page');
    assert.equal(props.integrations[5].id, 'available');
    await type('');
    assert.equal(params.has('q'), false); assert.equal(requests.at(-1).q, ''); assert.equal(requests.at(-1).offset, 0);
    assert.equal(document.querySelector('[role="switch"]').getAttribute('aria-checked'), 'false', 'clearing search restores collapsed browsing');
    await act(async () => navigate(new URLSearchParams('q=slug&page=2')));
    assert.equal(props.query, 'slug'); assert.equal(requests.at(-1).offset, 10);
    hold = true;
    await type('old'); await type('new');
    assert.equal(pending.length, 2);
    await act(async () => pending[1]());
    assert.equal(props.integrations[0].name, 'new:0');
    await act(async () => pending[0]());
    assert.equal(props.integrations[0].name, 'new:0');
    assert.equal(props.hideEmptyState, false, 'search misses must have a visible empty state');
  } finally {
    await act(async () => root.unmount()); dom.window.close();
    globalThis.window = previous.window; globalThis.document = previous.document; globalThis.IS_REACT_ACT_ENVIRONMENT = previous.act;
  }
});

// The actual list must expose navigation for filtered workspace pages, not merely fetch them in route state.
test('workspace search keeps pagination controls visible', async () => {
  const { renderToStaticMarkup } = await import('react-dom/server');
  const source = readFileSync(new URL('../components/IntegrationsListTab.tsx', import.meta.url), 'utf8') + '\nexport { IntegrationPagination };';
  const compiled = ts.transpileModule(source, { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022, jsx: ts.JsxEmit.ReactJSX } }).outputText;
  const exports = {};
  // Pagination keeps native selects; unrelated shared cards are not mounted in this focused fixture.
  const dependencies = { './forms/Select.ts': { Select: 'select' }, '@remix-run/react': {}, '~/lib/api': {}, '~/lib/format': {}, '~/components/layout/IntegrationCatalogueCard': {}, '~/components/ServiceIcon': {} };
  new Function('require', 'exports', compiled)(name => dependencies[name] ?? require(name), exports);
  const props = { loading: false, query: 'stripe', viewType: 'workspace', totalPages: 3, totalItems: 25, page: 2, onPageChange: () => {} };
  const html = renderToStaticMarkup(createElement(exports.IntegrationPagination, props));
  assert.match(html, /11-20 of 25/); assert.match(html, /aria-label="Next page"/);
  assert.match(renderToStaticMarkup(createElement(exports.IntegrationPagination, { ...props, viewType: 'search' })), /11-20 of 25/);
  assert.equal(renderToStaticMarkup(createElement(exports.IntegrationPagination, { ...props, viewType: 'catalog' })), '');
});

// Enabling "Show catalog" must page through all public services independently of the workspace page.
test('show catalog paginates public Registry services beyond one page without resetting workspace pagination', async () => {
  const dom = new JSDOM('<div id="root"></div>');
  const previous = { window: globalThis.window, document: globalThis.document, act: globalThis.IS_REACT_ACT_ENVIRONMENT };
  globalThis.window = dom.window; globalThis.document = dom.window.document; globalThis.IS_REACT_ACT_ENVIRONMENT = true;
  const lists = {}, workspaceRequests = [], catalogPages = [];
  let params;
  // Retain URL parameters across real React renders for both workspace and catalog pagination.
  function useSearchParams() {
    const [value, setValue] = useState(new URLSearchParams('page=2'));
    params = value;
    const update = useCallback(next => setValue(current => typeof next === 'function' ? next(current) : next), []);
    return [value, update];
  }
  // Capture each rendered list section's pagination props by view type.
  function List(value) {
    lists[value.viewType] = value;
    return createElement('div', { 'data-service-list': value.viewType });
  }
  // Keep unrelated chrome and drawers inert in this focused catalog pagination test.
  function Hidden() { return null; }
  const publicCatalog = Array.from({ length: 25 }, (_, index) => ({ id: `pub-${index}`, name: `Public ${index}`, is_public: true }));
  const dependencies = {
    '~/components/ImportDiagnostics': loadImportDiagnostics(),
    '~/components/layout/CataloguePageHeader': { CataloguePageHeader: Hidden },
    '~/components/layout/IntegrationSourceTabs': { IntegrationSourceTabs: Hidden },
    '@remix-run/react': { useSearchParams, useNavigate: () => () => {}, useRouteLoaderData: () => ({ isAuth: true }) },
    '~/lib/api': { api: {
      // Serve paginated public services for catalog browse queries and fail loudly if searchServices is called with empty q.
      graphql: async (document, variables) => {
        // Browse mode must use the paginated services query rather than bounded searchServices.
        if (document.includes('services(page:')) {
          const { page, limit } = variables;
          catalogPages.push({ page, limit });
          const start = (page - 1) * limit;
          return { services: { data: publicCatalog.slice(start, start + limit), total: publicCatalog.length, page, limit } };
        }
        throw new Error(`unexpected GraphQL document during catalog browse: ${document}`);
      },
      workspace: {
        // Non-empty membership keeps Show catalog collapsed until explicitly toggled on.
        getServiceIds: async () => ['ws-0'],
        // Record every workspace page request to prove catalog paging does not reload workspace services.
        getServicesPage: async (limit, offset, names, q) => {
          workspaceRequests.push({ limit, offset, names, q });
          const data = Array.from({ length: 15 }, (_, index) => ({ id: `ws-${index}`, name: `Workspace ${index}` }));
          return { data: data.slice(offset, offset + limit), total: data.length };
        },
      },
    } },
    '~/components/IntegrationsListTab': { default: List, fromActivatedService: value => value, fromService: value => value },
    '~/components/ExtractionWizard': { default: Hidden },
    '~/components/notifications/useActiveDiscoverySessions': { notifyDiscoverySessionsChanged: () => {} },
    '~/components/DefineServiceDrawer': { DefineServiceDrawer: Hidden },
    '~/components/Toast': { useToast: () => ({}) },
    '~/lib/authorization-error': {},
    '~/lib/current-actor-access': { hasWorkspacePermission: () => false, loadCurrentActorAccess: async () => null },
    '~/lib/discovery-navigation': { discoveryNavigationFromQuery: () => ({ sessionID: null }) },
  };
  const source = readFileSync(new URL('../routes/integrations._index.tsx', import.meta.url), 'utf8');
  const compiled = ts.transpileModule(source, { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022, jsx: ts.JsxEmit.ReactJSX } }).outputText;
  const exports = {};
  new Function('require', 'exports', compiled)(name => dependencies[name] ?? require(name), exports);
  const root = createRoot(document.getElementById('root'));
  try {
    await act(async () => root.render(createElement(exports.default)));
    assert.equal(workspaceRequests.length, 1);
    assert.equal(catalogPages.length, 0);
    await act(async () => { document.querySelector('[role="switch"]').click(); });
    assert.deepEqual(catalogPages.at(-1), { page: 1, limit: 10 });
    assert.equal(lists.catalog.page, 1);
    assert.equal(lists.catalog.totalPages, 3);
    assert.equal(lists.catalog.totalItems, 25);
    assert.equal(lists.catalog.integrations.length, 10);
    assert.equal(workspaceRequests.length, 1, 'toggling Show catalog should not reload workspace services');
    await act(async () => lists.catalog.onPageChange(2));
    assert.deepEqual(catalogPages.at(-1), { page: 2, limit: 10 });
    assert.equal(lists.catalog.page, 2);
    assert.equal(lists.catalog.integrations[0].id, 'pub-10');
    assert.equal(params.get('page'), '2', 'catalog pagination preserves the workspace page parameter');
    assert.equal(params.get('catalogPage'), '2');
    assert.equal(workspaceRequests.length, 1, 'paging the catalog should not reload workspace services');
  } finally {
    await act(async () => root.unmount()); dom.window.close();
    globalThis.window = previous.window; globalThis.document = previous.document; globalThis.IS_REACT_ACT_ENVIRONMENT = previous.act;
  }
});
