import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import vm from 'node:vm';

const html = readFileSync(new URL('./quota_monitor.html', import.meta.url), 'utf8');
function logicBlock(name) {
  const startMarker = '/* ' + name + '_START */';
  const endMarker = '/* ' + name + '_END */';
  const start = html.indexOf(startMarker);
  const end = html.indexOf(endMarker);
  assert.notEqual(start, -1, name + ' start marker is missing');
  assert.notEqual(end, -1, name + ' end marker is missing');
  assert.ok(end > start, name + ' markers are out of order');
  return html.slice(start + startMarker.length, end);
}

const context = vm.createContext({ Date, Math, String, Number, Array, Object, JSON, isNaN, isFinite });
// Values built inside the vm realm carry its prototypes, which strict deepEqual
// rejects; round-tripping through JSON compares them structurally instead.
const plain = (value) => JSON.parse(JSON.stringify(value));
vm.runInContext(logicBlock('ACCOUNT_VIEW_LOGIC'), context);
const logic = context.AccountViewLogic;

test('accountPlan uses paid tier then Codex token plan then unknown', () => {
  assert.equal(logic.accountPlan({ paid_tier: 'pro', id_token: { plan_type: 'plus' } }), 'pro');
  assert.equal(logic.accountPlan({ id_token: { plan_type: 'plus' } }), 'plus');
  assert.equal(logic.accountPlan({}), '—');
});

test('filterAccounts combines name, plan, local date, and status filters', () => {
  const fixtures = [
    { name: 'Alpha Codex', provider: 'codex', id_token: { plan_type: 'plus' }, created_at: '2026-07-15T12:00:00', status: 'active' },
    { name: 'Beta', provider: 'antigravity', paid_tier: 'pro', created_at: '2026-07-15T12:00:00', status: 'error' },
  ];
  const rows = logic.filterAccounts(fixtures, {
    name: 'alpha', plan: 'plus', status: 'active', from: '2026-07-15', to: '2026-07-15',
  });
  assert.deepEqual(Array.from(rows, (row) => row.name), ['Alpha Codex']);
});

test('filterAccounts excludes invalid dates when a date bound is active', () => {
  const rows = logic.filterAccounts([{ name: 'Unknown date', created_at: 'invalid' }], {
    name: '', plan: '', status: '', from: '2026-07-15', to: '',
  });
  assert.equal(rows.length, 0);
});

test('localDateKey uses the browser local calendar day', () => {
  const value = '2026-07-15T23:30:00-07:00';
  const date = new Date(value);
  const expected = [
    date.getFullYear(),
    String(date.getMonth() + 1).padStart(2, '0'),
    String(date.getDate()).padStart(2, '0'),
  ].join('-');
  assert.equal(logic.localDateKey(value), expected);
});

test('paginate clamps a stale final page', () => {
  const result = logic.paginate([{ id: 1 }, { id: 2 }], 2, 2);
  assert.equal(result.page, 1);
  assert.equal(result.totalPages, 1);
  assert.deepEqual(Array.from(result.items, (row) => row.id), [1, 2]);
});

test('manual plan refresh preserves a selected plan that now has zero matches', () => {
  const account = { name: 'Plan changed', paid_tier: 'pro' };
  account.paid_tier = 'ultra';

  const rows = logic.filterAccounts([account], { plan: 'pro' });
  const options = logic.preserveSelectedOption(['ultra'], 'pro', true);

  assert.equal(rows.length, 0);
  assert.deepEqual(Array.from(options), ['pro', 'ultra']);
});

test('statusError shows the error code for structured upstream bodies', () => {
  const body = JSON.stringify({
    error: {
      code: 429,
      message: 'Individual quota reached. Resets in 3h2m14s.',
      status: 'RESOURCE_EXHAUSTED',
      details: [{ '@type': 'type.googleapis.com/google.rpc.ErrorInfo', reason: 'QUOTA_EXHAUSTED' }],
    },
  });
  assert.deepEqual(plain(logic.statusError({ status_message: body })), {
    text: '429',
    tip: 'Individual quota reached. Resets in 3h2m14s.',
  });
});

test('statusError shows the reason for flat OAuth bodies', () => {
  const body = JSON.stringify({ error: 'invalid_grant', error_description: 'Bad Request' });
  assert.deepEqual(plain(logic.statusError({ status_message: body })), {
    text: 'invalid_grant',
    tip: 'invalid_grant: Bad Request',
  });
  assert.deepEqual(plain(logic.statusError({ status_message: JSON.stringify({ error: 'invalid_grant' }) })), {
    text: 'invalid_grant',
    tip: 'invalid_grant',
  });
});

test('statusError parses a body carrying an upstream prefix', () => {
  const body = 'upstream returned status 429: ' + JSON.stringify({ error: { code: 429, status: 'RESOURCE_EXHAUSTED' } });
  assert.deepEqual(plain(logic.statusError({ status_message: body })), {
    text: '429',
    tip: 'RESOURCE_EXHAUSTED',
  });
});

test('statusError falls back to the raw text for plain conductor labels', () => {
  assert.deepEqual(plain(logic.statusError({ status_message: 'quota exhausted' })), {
    text: 'quota exhausted',
    tip: 'quota exhausted',
  });
  assert.deepEqual(plain(logic.statusError({ status_message: '  ' })), { text: '', tip: '' });
  assert.deepEqual(plain(logic.statusError({})), { text: '', tip: '' });
  assert.deepEqual(plain(logic.statusError({ status_message: '[1,2]' })), { text: '[1,2]', tip: '[1,2]' });
});

test('statusError collapses the codex invalidated-credential message to one label', () => {
  const message = 'credential invalidated: 3 consecutive 401 responses, re-login required (web image credential was rejected (token_invalidated))';
  assert.deepEqual(plain(logic.statusError({ status_message: message })), { text: 'credential invalidated', tip: message });
  assert.deepEqual(plain(logic.statusError({ status_message: message.replace('3 consecutive', '7 consecutive') })).text, 'credential invalidated');
  // Plain web-image labels keep the upstream code so the filter can tell them apart.
  assert.deepEqual(plain(logic.statusError({ status_message: 'web image credential was rejected (token_invalidated)' })), {
    text: 'web image credential was rejected (token_invalidated)',
    tip: 'web image credential was rejected (token_invalidated)',
  });
});

test('authFailures reads the consecutive 401 counter defensively', () => {
  assert.equal(logic.authFailures({ auth_failures: 3 }), 3);
  assert.equal(logic.authFailures({ auth_failures: '2' }), 2);
  assert.equal(logic.authFailures({ auth_failures: -1 }), 0);
  assert.equal(logic.authFailures({}), 0);
});

test('statusError falls back to status when the structured body carries no code', () => {
  const body = JSON.stringify({ error: { status: 'UNAVAILABLE' } });
  assert.deepEqual(plain(logic.statusError({ status_message: body })), { text: 'UNAVAILABLE', tip: 'UNAVAILABLE' });
  assert.deepEqual(plain(logic.statusError({ status_message: JSON.stringify({ error: {} }) })), {
    text: 'error',
    tip: JSON.stringify({ error: {} }),
  });
});

test('accountProvider normalizes case, whitespace and missing values', () => {
  assert.equal(logic.accountProvider({ provider: ' Codex ' }), 'codex');
  for (const entry of [{ provider: '   ' }, { provider: null }, {}, null]) assert.equal(logic.accountProvider(entry), '—');
});

test('filterAccounts narrows by provider and combines with other filters', () => {
  const fixtures = [
    { name: 'alpha', provider: 'codex', status: 'active' },
    { name: 'beta', provider: 'CODEX', status: 'error' },
    { name: 'gamma', provider: 'gemini', status: 'active' },
    { name: 'empty', provider: ' ', status: 'active' },
  ];
  const names = (filters) => Array.from(logic.filterAccounts(fixtures, filters), (row) => row.name);
  assert.deepEqual(names({ provider: 'codex' }), ['alpha', 'beta']);
  assert.deepEqual(names({ provider: '—' }), ['empty']);
  assert.deepEqual(names({ provider: 'codex', status: 'error' }), ['beta']);
  assert.deepEqual(names({ provider: 'claude' }), []);
  assert.equal(names({}).length, 4);
});

test('filterAccounts narrows to one parsed error label', () => {
  const quota = JSON.stringify({ error: { code: 429, status: 'RESOURCE_EXHAUSTED' } });
  const fixtures = [
    { name: 'quota-a', status: 'error', status_message: quota },
    { name: 'quota-b', status: 'error', status_message: quota },
    { name: 'grant', status: 'error', status_message: JSON.stringify({ error: 'invalid_grant' }) },
    { name: 'healthy', status: 'active' },
  ];
  assert.deepEqual(Array.from(logic.filterAccounts(fixtures, { error: '429' }), (row) => row.name), ['quota-a', 'quota-b']);
  assert.deepEqual(Array.from(logic.filterAccounts(fixtures, { error: 'invalid_grant' }), (row) => row.name), ['grant']);
  assert.equal(logic.filterAccounts(fixtures, { error: '' }).length, 4);
});

test('filterAccounts combines the error filter with the other filters', () => {
  const fixtures = [
    { name: 'alpha', status: 'error', status_message: JSON.stringify({ error: { code: 429 } }) },
    { name: 'beta', status: 'error', status_message: JSON.stringify({ error: { code: 429 } }) },
  ];
  assert.deepEqual(
    Array.from(logic.filterAccounts(fixtures, { name: 'alp', status: 'error', error: '429' }), (row) => row.name),
    ['alpha'],
  );
  assert.equal(logic.filterAccounts(fixtures, { name: 'alp', error: '401' }).length, 0);
});

test('pruneSelection drops names that no longer exist upstream', () => {
  const entries = [{ name: 'keep' }, { name: 'also-keep' }];
  assert.deepEqual(plain(logic.pruneSelection(['keep', 'gone', 'also-keep'], entries)), ['keep', 'also-keep']);
  assert.deepEqual(plain(logic.pruneSelection(['keep'], [])), []);
  assert.deepEqual(plain(logic.pruneSelection(null, entries)), []);
});

test('selectionState reports the header checkbox tri-state over filtered rows', () => {
  const rows = [{ name: 'a' }, { name: 'b' }, { name: 'c' }];
  assert.deepEqual(plain(logic.selectionState([], rows)), { total: 3, selected: 0, all: false, some: false });
  assert.deepEqual(plain(logic.selectionState(['a'], rows)), { total: 3, selected: 1, all: false, some: true });
  assert.deepEqual(plain(logic.selectionState(['a', 'b', 'c'], rows)), { total: 3, selected: 3, all: true, some: false });
  // A selection held outside the current filter must not tick the header box.
  assert.deepEqual(plain(logic.selectionState(['hidden'], rows)), { total: 3, selected: 0, all: false, some: false });
  assert.deepEqual(plain(logic.selectionState(['a'], [])), { total: 0, selected: 0, all: false, some: false });
});

test('toggleSelection only adds or removes the rows it was given', () => {
  const rows = [{ name: 'a' }, { name: 'b' }];
  // Selecting all keeps a name chosen under a previous filter.
  assert.deepEqual(plain(logic.toggleSelection(['other'], rows, true)), ['other', 'a', 'b']);
  assert.deepEqual(plain(logic.toggleSelection(['a', 'other'], rows, true)), ['a', 'other', 'b']);
  // Clearing all leaves names outside the current filter untouched.
  assert.deepEqual(plain(logic.toggleSelection(['a', 'b', 'other'], rows, false)), ['other']);
  assert.deepEqual(plain(logic.toggleSelection(['other'], [], true)), ['other']);
});

test('requestStats sums the in-process counters and ignores junk', () => {
  assert.deepEqual(plain(logic.requestStats({ success: 97, failed: 3 })), { success: 97, failed: 3, total: 100 });
  assert.deepEqual(plain(logic.requestStats({ success: -5, failed: 'x' })), { success: 0, failed: 0, total: 0 });
  assert.deepEqual(plain(logic.requestStats(null)), { success: 0, failed: 0, total: 0 });
});

test('formatSuccessRate never rounds a partial result to a clean 100% or 0%', () => {
  assert.equal(logic.formatSuccessRate({ success: 0, failed: 0, total: 0 }), '—');
  assert.equal(logic.formatSuccessRate({ success: 100, failed: 0, total: 100 }), '100%');
  assert.equal(logic.formatSuccessRate({ success: 0, failed: 4, total: 4 }), '0%');
  assert.equal(logic.formatSuccessRate({ success: 197, failed: 3, total: 200 }), '98.5%');
  assert.equal(logic.formatSuccessRate({ success: 9999, failed: 1, total: 10000 }), '99.9%');
  assert.equal(logic.formatSuccessRate({ success: 1, failed: 9999, total: 10000 }), '0.1%');
});

vm.runInContext(logicBlock('MODEL_STATS_LOGIC'), context);
const modelLogic = context.ModelStatsLogic;

test('aggregate merges exact model names across accounts and sorts stable ties', () => {
  const rows = modelLogic.aggregate([
    { account: 'a', models: [
      { model: 'z-model', success: 2, fail: 1 },
      { model: 'a-model', success: 3, fail: 0 },
      { model: 'shared', success: 4, fail: 1 },
    ] },
    { account: 'b', models: [
      { model: 'shared', success: 2, fail: 3 },
      { model: 'shared(high)', success: 1, fail: 0 },
    ] },
  ]);
  assert.deepEqual(plain(rows), [
    { model: 'shared', success: 6, fail: 4, total: 10 },
    { model: 'a-model', success: 3, fail: 0, total: 3 },
    { model: 'z-model', success: 2, fail: 1, total: 3 },
    { model: 'shared(high)', success: 1, fail: 0, total: 1 },
  ]);
});

test('aggregate removes zero rows and retains fail-only counts', () => {
  const rows = modelLogic.aggregate([{ models: [
    { model: 'zero', success: 0, fail: 0 },
    { model: 'failed', success: 0, fail: 7 },
  ] }]);
  assert.deepEqual(plain(rows), [{ model: 'failed', success: 0, fail: 7, total: 7 }]);
  assert.deepEqual(plain(modelLogic.aggregate([])), []);
});

test('scale uses global totals and row-local segment proportions', () => {
  const rows = modelLogic.scale([
    { model: 'large', success: 75, fail: 25, total: 100 },
    { model: 'small', success: 10, fail: 10, total: 20 },
  ]);
  assert.equal(rows[0].outerPct, 100);
  assert.equal(rows[0].successPct, 75);
  assert.equal(rows[0].failPct, 25);
  assert.equal(rows[1].outerPct, 20);
  assert.equal(rows[1].successPct, 50);
  assert.equal(rows[1].failPct, 50);
});

test('generation gate rejects stale responses', () => {
  const first = modelLogic.nextGeneration(0);
  const second = modelLogic.nextGeneration(first);
  assert.equal(modelLogic.isCurrentGeneration(first, second), false);
  assert.equal(modelLogic.isCurrentGeneration(second, second), true);
});

test('loaded state requires a successful result and resets when disabled', () => {
  assert.equal(typeof modelLogic.loadedAfterResult, 'function', 'loadedAfterResult must be exposed');
  assert.equal(modelLogic.loadedAfterResult(false, 'error'), false);
  assert.equal(modelLogic.loadedAfterResult(true, 'error'), true);
  assert.equal(modelLogic.loadedAfterResult(false, 'ok'), true);
  assert.equal(modelLogic.loadedAfterResult(true, 'disabled'), false);
});

test('refresh policy requires active current range and sixty seconds', () => {
  const base = {
    autoEnabled: true,
    tabActive: true,
    range: { preset: '7d', from: '', to: '' },
    serverToday: '2026-07-17',
    lastRequestAt: 1000,
    nowMs: 61000,
  };
  assert.equal(modelLogic.shouldAutoRefresh(base), true);
  assert.equal(modelLogic.shouldAutoRefresh({ ...base, tabActive: false }), false);
  assert.equal(modelLogic.shouldAutoRefresh({ ...base, range: { preset: 'yesterday', from: '', to: '' } }), false);
  assert.equal(modelLogic.shouldAutoRefresh({ ...base, lastRequestAt: 2000 }), false);
  assert.equal(modelLogic.rangeIncludesToday({ preset: 'custom', from: '2026-07-10', to: '2026-07-17' }, '2026-07-17'), true);
  assert.equal(modelLogic.rangeIncludesToday({ preset: 'custom', from: '2026-07-10', to: '2026-07-16' }, '2026-07-17'), false);
  assert.equal(modelLogic.shouldRefreshOnActivate(1000, 61000), true);
  assert.equal(modelLogic.shouldRefreshOnActivate(2000, 61000), false);
});

test('selectedEmails keeps list order, drops duplicates, and counts accounts without email', () => {
  const entries = [
    { name: 'a.json', email: 'a@x.com' },
    { name: 'b.json' },
    { name: 'c.json', email: ' a@x.com ' },
    { name: 'd.json', email: 'd@x.com' },
    { name: 'e.json', email: 'e@x.com' },
  ];
  assert.deepEqual(plain(logic.selectedEmails(['d.json', 'a.json', 'b.json', 'c.json'], entries)), {
    emails: ['a@x.com', 'd@x.com'],
    missing: 1,
  });
  assert.deepEqual(plain(logic.selectedEmails([], entries)), { emails: [], missing: 0 });
});

vm.runInContext(logicBlock('CODEX_POOL_LOGIC'), context);
test('Codex pool chart options keep TTFT gaps and the learned limit histogram', () => {
  const charts = plain(context.CodexPoolLogic.chartOptions({
    points: [{time:'2026-10-22T12:00:00Z',attempts:40,ttft_p50:7,ttft_p90:10},{time:'2026-10-22T12:01:00Z',attempts:0,ttft_p50:0,ttft_p90:0}],
    limits: [{limit:20,accounts:8}],
  }));
  assert.equal(charts.length, 2);
  assert.deepEqual(charts[0].series.map(s=>s.data), [[7,null],[10,null]]);
  assert.deepEqual(charts[1].xAxis.data, [20]);
  assert.deepEqual(charts[1].series[0].data, [8]);
  assert.equal(context.CodexPoolLogic.concurrencyCapacity({ concurrency_capacity: 10, unlimited_accounts: 3, concurrency_enabled: true }), '10 + ∞×3');
  assert.equal(context.CodexPoolLogic.concurrencyCapacity({ concurrency_capacity: 10 }), '10（未启用）');
});

function poolLifecycleFixture() {
  const elements = new Map(), scripts = [];
  const element = id => {
    if (!elements.has(id)) elements.set(id, {value:'',checked:false,disabled:false,textContent:'',className:'',appendChild(){},addEventListener(){},reportValidity(){return true;},reset(){}});
    return elements.get(id);
  };
  element('pool-config').elements = ['enabled','fail-fast','initial','min','max','probe','headroom','save'].map(id=>element('pool-'+id));
  let resolveSave;
  const saveResponse = new Promise(resolve=>{resolveSave=resolve;});
  const sandbox = vm.createContext({
    Date,Math,String,Number,Array,Object,JSON,AbortController,
    currentTab:'pool',firstSuccess:true,getStoredKey:()=> 'test-key',
    document:{getElementById:element,addEventListener(){},createElement:()=>({remove(){},appendChild(){}}),head:{appendChild:script=>scripts.push(script)}},
    escapeHtml:s=>String(s),
    window:{addEventListener(){}},setInterval:()=>1,clearInterval(){},fetch:()=>saveResponse,
    readError:()=>Promise.resolve('failed'),clearKey(){},setStatus(){}
  });
  vm.runInContext(logicBlock('CODEX_POOL_LOGIC'), sandbox);
  vm.runInContext(logicBlock('SPEED_VIEW_LOGIC'), sandbox);
  vm.runInContext(logicBlock('POOL_VIEW_LOGIC'), sandbox);
  const start=html.indexOf('  var poolState ='),end=html.indexOf('  // ---- Proxy settings ----',start);
  assert.ok(start>=0 && end>start);
  vm.runInContext(html.slice(start,end),sandbox);
  const data={config:{enabled:false,'fail-fast':false,'initial-per-minute':20,'min-per-minute':5,'max-per-minute':60,'probe-interval':'5m',headroom:1},home_mode:false,success_rate:0,points:[],limits:[]};
  sandbox.renderPool(data);sandbox.loadPoolECharts();
  element('pool-enabled').checked=true;element('pool-fail-fast').checked=true;element('pool-headroom').value='0.75';sandbox.poolState.dirty=true;
  const finishCharts = success => {
    if(success){sandbox.window.echarts={init:()=>({setOption(){},resize(){},dispose(){}})};scripts[0].onload();}
    else scripts[0].onerror();
  };
  return {sandbox,element,resolveSave,finishCharts};
}

for (const success of [true,false]) {
  test(`late chart ${success?'load':'failure'} preserves pending-save form locks`,async()=>{
    const {sandbox,element,resolveSave,finishCharts}=poolLifecycleFixture();
    sandbox.savePool({preventDefault(){}});
    assert.equal(element('pool-enabled').disabled,true);
    finishCharts(success);
    assert.equal(element('pool-enabled').disabled,true);
    assert.equal(element('pool-fail-fast').disabled,true);
    assert.equal(element('pool-headroom').value,'0.75');
    assert.equal(element('pool-status').textContent,'保存中…');
    resolveSave({ok:true});await new Promise(setImmediate);
    assert.equal(element('pool-enabled').disabled,false);
    assert.equal(element('pool-enabled').checked,true);
  });
  test(`late chart ${success?'load':'failure'} after save keeps committed form values`,async()=>{
    const {sandbox,element,resolveSave,finishCharts}=poolLifecycleFixture();
    sandbox.savePool({preventDefault(){}});resolveSave({ok:true});await new Promise(setImmediate);
    assert.equal(sandbox.poolState.dirty,false);
    finishCharts(success);
    assert.equal(element('pool-enabled').checked,true);
    assert.equal(element('pool-fail-fast').checked,true);
    assert.equal(element('pool-headroom').value,'0.75');
    assert.equal(element('pool-status').textContent,'已保存，等待配置热更新');
  });
}

vm.runInContext(logicBlock('CODEX_QUOTA_LOGIC'), context);
const quotaLogic = context.CodexQuotaLogic;
const identity = (value) => String(value);

test('windowLabel follows the actual window length', () => {
  assert.equal(quotaLogic.windowLabel(300), '5h');
  assert.equal(quotaLogic.windowLabel(10080), '周');
  assert.equal(quotaLogic.windowLabel(43200), '月');
  assert.equal(quotaLogic.windowLabel(1440), '1天');
  assert.equal(quotaLogic.windowLabel(90), '90分');
});

test('applyView filters only Codex rows and sorts unknown quota last', () => {
  const entries = [
    { name: 'gem', provider: 'gemini' },
    { name: 'empty', provider: 'codex' },
    { name: 'high', provider: 'codex' },
    { name: 'low', provider: 'codex' },
  ];
  const rows = { high: { remaining: 80 }, low: { remaining: 2 } };
  assert.deepEqual(Array.from(quotaLogic.applyView(entries, rows, 'low', ''), (row) => row.name), ['low']);
  assert.deepEqual(Array.from(quotaLogic.applyView(entries, rows, 'unknown', ''), (row) => row.name), ['empty']);
  assert.deepEqual(Array.from(quotaLogic.applyView(entries, rows, '', 'asc'), (row) => row.name), ['low', 'high', 'gem', 'empty']);
  assert.deepEqual(Array.from(quotaLogic.applyView(entries, rows, '', 'desc'), (row) => row.name), ['high', 'low', 'gem', 'empty']);
});

test('cellMarkup shows bars, reset, pending, duplicate and staleness', () => {
  const now = Date.parse('2026-10-31T00:00:00Z');
  const html = quotaLogic.cellMarkup({
    remaining: 5, duplicate: true, observed_at: '2026-10-30T22:00:00Z',
    windows: [
      { minutes: 300, used_percent: 95, reset_at: '2026-10-31T01:00:00Z' },
      { minutes: 10080, used_percent: 0, pending: true },
    ],
  }, now, identity);
  assert.match(html, /5h 窗口：已用 95%，1 小时后恢复/);
  assert.match(html, /width:5%/);
  assert.match(html, /待确认/);
  assert.match(html, /重复/);
  assert.match(html, /2 小时前/);
  assert.match(quotaLogic.cellMarkup(undefined, now, identity), /未知/);
  assert.match(quotaLogic.cellMarkup({ invalid: true, windows: [] }, now, identity), /失效/);
});

const quotaSummary = (overrides = {}) => ({
  files: 860, unique_accounts: 646, duplicate_files: 201, invalid: 21, disabled: 0, usable: 94, unknown: 66,
  settings: { headroom_percent: 20, horizon_hours: 24 },
  plans: [
    { plan: 'plus', accounts: 633, usable: 94, recover_24h: 111, windows: [{ minutes: 300, accounts: 573, avg_remaining: 70.7 }, { minutes: 10080, accounts: 579, avg_remaining: 11.6 }] },
    { plan: 'unknown', accounts: 8, usable: 0, recover_24h: 0, windows: [] },
  ],
  advice: { recommended_accounts: 0, rpm_shortfall: 0, peak_rpm: 410, target_rpm: 492, usable_capacity: 6400, runway_hours: null, warming_up: true, low_confidence: false },
  ...overrides,
});

test('overview flags a low window even when no accounts are needed', () => {
  const view = quotaLogic.overview(quotaSummary());
  assert.equal(view.tone, 'warn');
  assert.equal(view.count, 0);
  assert.equal(view.headline, '暂时不用加号，但周额度偏低');
  assert.match(view.detail, /多数账号已用完额度/);
  assert.deepEqual(Array.from(view.tiles, (tile) => tile.value), ['94', '收集中', '+111']);
  assert.match(view.tiles[2].note, /约 205 个可用/);
  assert.deepEqual(Array.from(view.states, (state) => state.count), [94, 486, 66]);
  assert.match(view.stateExtra, /21 个文件已失效/);
  assert.deepEqual(Array.from(view.meters, (meter) => `${meter.label}|${meter.value}|${meter.status}`), ['5 小时额度|剩 71%|充足', '周额度|剩 12%|偏低', '请求容量|峰值 410 / 分钟|够用']);
  assert.equal(view.plans[0].remaining, '5 小时 71% · 周 12%');
  assert.equal(view.plans[1].plan, '未识别');
  assert.equal(view.plans[1].remaining, '暂无数据');
});

test('overview reports the add-account recommendation and its cause', () => {
  const quota = quotaLogic.overview(quotaSummary({ advice: { recommended_accounts: 120, usable_capacity: 1520, peak_rpm: 410, target_rpm: 492, runway_hours: 6 } }));
  assert.equal(quota.tone, 'danger');
  assert.equal(quota.headline, '建议今天加 120 个号');
  assert.match(quota.detail, /约 6 小时后可用账号撑不住高峰/);
  assert.equal(quota.tiles[1].value, '约 6 小时');
  const rough = quotaLogic.overview(quotaSummary({ advice: { recommended_accounts: 70, runway_hours: 12, warming_up: true } }));
  assert.match(rough.detail, /用量数据不足 24 小时，仅供参考/);
  const rpm = quotaLogic.overview(quotaSummary({ advice: { recommended_accounts: 5, rpm_shortfall: 5, usable_capacity: 400, peak_rpm: 410, target_rpm: 492, runway_hours: null } }));
  assert.match(rpm.detail, /高峰需要 492 \/ 分钟，现在只能承载 400 \/ 分钟/);
  assert.equal(rpm.meters.at(-1).status, '不够用');
});

test('overview weighs plan windows and covers the healthy states', () => {
  const plans = [
    { plan: 'free', accounts: 90, usable: 90, recover_24h: 0, windows: [{ minutes: 43200, accounts: 90, avg_remaining: 80 }] },
    { plan: 'plus', accounts: 10, usable: 10, recover_24h: 0, windows: [{ minutes: 43200, accounts: 10, avg_remaining: 60 }] },
  ];
  const base = { unique_accounts: 100, usable: 100, unknown: 0, invalid: 0, plans };
  const healthy = quotaLogic.overview(quotaSummary({ ...base, advice: { peak_rpm: 90, usable_capacity: 4000, warming_up: false } }));
  assert.equal(healthy.headline, '额度充足，不用加号');
  assert.equal(healthy.meters[0].value, '剩 78%');
  assert.equal(healthy.meters.length, 2);
  assert.equal(healthy.tiles[1].value, '24 小时以上');
  assert.equal(healthy.tiles[2].note, '暂无账号恢复');
  assert.equal(healthy.stateExtra, '');
  const warming = quotaLogic.overview(quotaSummary({ ...base, advice: { warming_up: true } }));
  assert.equal(warming.headline, '暂时不用加号');
  const unknown = quotaLogic.overview(quotaSummary({ ...base, unknown: 30, advice: { low_confidence: true } }));
  assert.equal(unknown.headline, '暂时不用加号，但有账号还没查到额度');
  assert.match(unknown.detail, /30 个账号暂无额度数据/);
});

test('overview folds a low success caveat into the verdict, the peak text and the capacity meter', () => {
  const plans = [{ plan: 'free', accounts: 100, usable: 100, recover_24h: 0, windows: [{ minutes: 43200, accounts: 100, avg_remaining: 80 }] }];
  const base = { unique_accounts: 100, usable: 100, unknown: 0, invalid: 0, plans };
  const caveat = { rate: 0.38, cause: '上游过载严重', effective: 300 };
  // ok -> warn, scaled capacity everywhere.
  const healthy = quotaLogic.overview(quotaSummary({ ...base, advice: { peak_rpm: 410, target_rpm: 492, usable_capacity: 28352, warming_up: false } }), caveat);
  assert.equal(healthy.tone, 'warn');
  assert.equal(healthy.label, '需要留意');
  assert.match(healthy.detail, /上游过载严重：近 5 分钟成功率 38\.0%，实际能承载约 300 次\/分。$/);
  assert.equal(healthy.peakText, '492 / 300 次/分（按成功率折算）');
  const meter = healthy.meters.at(-1);
  assert.equal(meter.status, '不够用');
  assert.equal(meter.percent, 100);
  assert.equal(meter.note, '实际能承载约 300 / 分钟（成功率 38.0%）');
  // Without a caveat the original texts return.
  const plain0 = quotaLogic.overview(quotaSummary({ ...base, advice: { peak_rpm: 410, target_rpm: 492, usable_capacity: 28352, warming_up: false } }));
  assert.equal(plain0.tone, 'ok');
  assert.equal(plain0.peakText, '492 / 28,352 次/分');
  assert.equal(plain0.meters.at(-1).note, '可承载 28,352 / 分钟');
  assert.equal(plain0.states[0].label, '额度够用');
  // warn and danger keep their tone; danger quotes the scaled capacity.
  const warn = quotaLogic.overview(quotaSummary(), caveat);
  assert.equal(warn.tone, 'warn');
  assert.equal(warn.headline, '暂时不用加号，但周额度偏低');
  const danger = quotaLogic.overview(quotaSummary({ advice: { recommended_accounts: 5, rpm_shortfall: 5, usable_capacity: 400, peak_rpm: 410, target_rpm: 492, runway_hours: null } }), caveat);
  assert.equal(danger.tone, 'danger');
  assert.match(danger.detail, /现在只能承载 300 \/ 分钟/);
  // Zero effective capacity is not enough, whatever the peak.
  const zero = quotaLogic.overview(quotaSummary({ ...base, advice: { peak_rpm: 0, usable_capacity: 100 } }), { ...caveat, effective: 0 });
  assert.equal(zero.meters.at(-1).status, '不够用');
  // A moderate peak against the scaled capacity reads tight, not full.
  const tight = quotaLogic.overview(quotaSummary({ ...base, advice: { peak_rpm: 250, usable_capacity: 28352 } }), caveat);
  assert.equal(tight.meters.at(-1).status, '偏紧');
});

const NOW = Date.parse('2026-10-31T00:00:00Z');
const resetRow = (overrides = {}) => ({ remaining: 0, reset_count: 1, account_key: 'a', windows: [], ...overrides });

test('resettable filter keeps credits and leads with the soonest expiry', () => {
  const entries = [
    { name: 'none', provider: 'codex' }, { name: 'later', provider: 'codex' }, { name: 'soon', provider: 'codex' },
    { name: 'open', provider: 'codex' }, { name: 'dead', provider: 'codex' }, { name: 'gem', provider: 'gemini' },
  ];
  const rows = {
    none: resetRow({ reset_count: 0 }), later: resetRow({ reset_expires_at: '2026-11-20T00:00:00Z' }), soon: resetRow({ reset_expires_at: '2026-11-02T00:00:00Z' }),
    open: resetRow(), dead: resetRow({ invalid: true }), gem: resetRow(),
  };
  assert.deepEqual(Array.from(quotaLogic.applyView(entries, rows, 'resettable', ''), (row) => row.name), ['soon', 'later', 'open']);
  assert.deepEqual(Array.from(quotaLogic.applyView(entries, { ...rows, soon: resetRow({ remaining: 50, reset_expires_at: '2026-11-02T00:00:00Z' }) }, 'resettable', 'desc'), (row) => row.name), ['soon', 'later', 'open']);
});

test('cellMarkup offers reset only when a credit exists', () => {
  const windows = [{ minutes: 10080, used_percent: 100 }];
  const html = quotaLogic.cellMarkup(resetRow({ windows, reset_expires_at: '2026-11-06T00:00:00Z' }), NOW, identity, 'a.json');
  assert.match(html, /1 次可重置 · 6 天后过期/);
  assert.match(html, /quota-reset-button" data-name="a\.json"/);
  assert.doesNotMatch(quotaLogic.cellMarkup(resetRow({ windows, reset_count: 0 }), NOW, identity, 'a.json'), /quota-reset/);
  assert.doesNotMatch(quotaLogic.cellMarkup(resetRow({ windows, reset_count: null }), NOW, identity, 'a.json'), /quota-reset/);
  assert.doesNotMatch(quotaLogic.cellMarkup(resetRow({ windows, invalid: true }), NOW, identity, 'a.json'), /quota-reset/);
  assert.match(quotaLogic.cellMarkup(resetRow(), NOW, identity, 'a.json'), /quota-reset-button/);
});

test('resetPlan spends one credit per exhausted account and reports skips', () => {
  const rows = {
    one: resetRow({ account_key: '1' }), oneDup: resetRow({ account_key: '1' }), live: resetRow({ account_key: '2', remaining: 40 }),
    none: resetRow({ account_key: '3', reset_count: 0 }), two: resetRow({ account_key: '4', remaining: null }),
  };
  const plan = quotaLogic.resetPlan(['one', 'oneDup', 'live', 'none', 'two', 'gone'], rows);
  assert.deepEqual(Array.from(plan.targets), ['one', 'two']);
  assert.deepEqual([plan.live, plan.none, plan.duplicates], [1, 2, 1]);
  const message = quotaLogic.resetPlanMessage(plan);
  assert.match(message, /将消耗 2 次主动重置/);
  assert.match(message, /1 个额度未用完，2 个没有重置次数，1 个重复文件/);
});

test('reset confirmation warns before wasting quota', () => {
  const wasteful = quotaLogic.resetConfirmMessage({ name: 'a.json', count: 2, remaining: 62.4, expires_at: '2026-11-06T00:00:00Z' }, NOW);
  assert.match(wasteful, /剩余次数：2/);
  assert.match(wasteful, /最早过期：6 天后过期/);
  assert.match(wasteful, /当前还剩 62%，现在重置会浪费/);
  assert.doesNotMatch(quotaLogic.resetConfirmMessage({ name: 'a.json', count: 1, remaining: 0 }, NOW), /浪费/);
});

test('overview links to resettable accounts only when some exist', () => {
  const later = new Date(Date.now() + 6 * 86400000).toISOString();
  assert.match(quotaLogic.overview(quotaSummary({ reset: { accounts: 5, exhausted: 4, expires_at: later } })).resetText, /5 个账号可重置，其中 4 个额度已用完，最早 .*天后过期/);
  assert.equal(quotaLogic.overview(quotaSummary({ reset: { accounts: 0, exhausted: 0 } })).resetText, '');
});

test('concurrency cell covers limited, unlimited, disabled and inapplicable accounts', () => {
  const limited = { in_flight: 1, concurrency_limit: 2 };
  assert.equal(logic.concurrencyText(limited, true), '1/2');
  assert.equal(logic.concurrencyText({ concurrency_limit: 0 }, true), '0/∞');
  assert.equal(logic.concurrencyText(limited, false), '1 · 未启用');
  assert.equal(logic.concurrencyText({ provider: 'claude' }, true), '—');
});

test('full filter only keeps accounts at an enforced limit', () => {
  const rows = [
    { name: 'full', in_flight: 2, concurrency_limit: 2 },
    { name: 'free', in_flight: 1, concurrency_limit: 2 },
    { name: 'unlimited', in_flight: 9, concurrency_limit: 0 },
    { name: 'other' },
  ];
  const full = logic.filterAccounts(rows, { concurrency: 'full', concurrencyEnabled: true });
  assert.deepEqual(Array.from(full, (row) => row.name), ['full']);
  assert.equal(logic.filterAccounts(rows, { concurrency: 'full', concurrencyEnabled: false }).length, 0);
});

test('concurrency limit input separates inherit, zero and invalid values', () => {
  assert.equal(logic.parseConcurrencyLimit(' '), null);
  assert.equal(logic.parseConcurrencyLimit('0'), 0);
  assert.equal(logic.parseConcurrencyLimit(' 8 '), 8);
  assert.equal(logic.parseConcurrencyLimit('-1'), undefined);
  assert.equal(logic.parseConcurrencyLimit('1.5'), undefined);
});

test('batch result reports success and failure counts', () => {
  const message = logic.concurrencyBatchMessage({ succeeded: ['a'], unchanged: [], failed: [{ name: 'b', error: 'auth file not found' }] });
  assert.equal(message, '成功 1 个，未变 0 个，失败 1 个：b（auth file not found）');
});

test('speed view summarises 24h labels in a fixed order', () => {
  const ctx = vm.createContext({ Date, Math, String, Number, Array, Object, JSON, isNaN, isFinite });
  vm.runInContext(logicBlock('SPEED_VIEW_LOGIC') + ';this.speed = SpeedViewLogic;', ctx);
  const s = ctx.speed;
  assert.equal(s.labelSummary({ slower: 1, effective: 3 }), '近 24 小时结论：有效 3 小时 · 更慢 1 小时');
  assert.equal(s.labelSummary({}), '近 24 小时还没有完整小时的数据');
  assert.equal(s.seconds(null), '—');
  assert.equal(s.seconds(1520), '1.52 s');
  assert.equal(s.failRate({ requests: 0, failures: 0 }), '—');
  assert.equal(s.failRate({ requests: 8, failures: 2 }), '25.0%');
});

test('speed view series appends the current hour and keeps gaps as null', () => {
  const ctx = vm.createContext({ Date, Math, String, Number, Array, Object, JSON, isNaN, isFinite });
  vm.runInContext(logicBlock('SPEED_VIEW_LOGIC') + ';this.speed = SpeedViewLogic;', ctx);
  const g = (p50, req, fail) => ({ p50_ms: p50, p90_ms: p50, requests: req, failures: fail });
  const series = plain(ctx.speed.fastSeries({
    hours: [{ hour: '2026-11-02T06:00:00Z', fast: g(1000, 10, 1), control: g(null, 0, 0) }],
    current: { hour: '2026-11-02T07:00:00Z', fast: g(2000, 4, 0), control: g(9000, 20, 5) },
  }));
  assert.equal(series.times.length, 2);
  assert.deepEqual(series.fastP50, [1, 2]);
  assert.deepEqual(series.controlP50, [null, 9]);
  assert.deepEqual(series.fastFail, [10, 0]);
  assert.deepEqual(series.controlFail, [null, 25]);
});

test('speed fast cards report current hour and shares', () => {
  const ctx = vm.createContext({ Date, Math, String, Number, Array, Object, JSON, isNaN, isFinite });
  vm.runInContext(logicBlock('SPEED_VIEW_LOGIC') + ';this.speed = SpeedViewLogic;', ctx);
  const cards = plain(ctx.speed.fastCards({ enable: true, percent: 97, effective_percent: 48, members: 1,
    current: { label: 'no_difference', fast: { p50_ms: 9670, ttft_samples: 30, requests: 50, failures: 5 }, control: { p50_ms: 10460, ttft_samples: 60, requests: 80, failures: 20 } } }));
  const map = Object.fromEntries(cards);
  assert.equal(map['配置占比 / 运行占比'], '97% / 48%');
  assert.equal(map['本小时结论'], '无差异');
  assert.equal(map['本小时样本（fast / 对照）'], '30 / 60');
});

test('speed headroom grades, snapping and status text', () => {
  const ctx = vm.createContext({ Date, Math, String, Number, Array, Object, JSON, isNaN, isFinite });
  vm.runInContext(logicBlock('SPEED_VIEW_LOGIC') + ';this.speed = SpeedViewLogic;', ctx);
  const s = ctx.speed;
  assert.equal(s.headroom(null).text, '—');
  assert.equal(s.headroom(0.049).text, '充足');
  assert.equal(s.headroom(0.05).text, '偏紧');
  assert.equal(s.headroom(0.2).text, '偏紧');
  assert.equal(s.headroom(0.21).cls, 'speed-fail');
  assert.equal(s.snapPercent(29.6), 30);
  assert.equal(s.snapPercent(0.2), 1);
  assert.equal(s.snapPercent(95), 90);
  assert.equal(s.snapPercent('x'), 30);
  const base = { pools_configured: true, pools_running: true, enable: true };
  assert.ok(s.statusText({ config: base, live: { ready: false, scored: 7, ready_min: 20 } }).includes('已有分数 7 个，需要 20 个'));
  assert.ok(s.statusText({ config: base, live: { ready: true, probe_behind: true, probe_cycle_minutes: 31.6 } }).includes('一轮约 32 分钟'));
  assert.ok(s.statusText({ config: { pools_configured: false }, live: {} }).startsWith('Codex 分池未开启'));
});

test('speed bins become chart points with null gaps and fast share', () => {
  const ctx = vm.createContext({ Date, Math, String, Number, Array, Object, JSON, isNaN, isFinite });
  vm.runInContext(logicBlock('SPEED_VIEW_LOGIC') + ';this.speed = SpeedViewLogic;', ctx);
  const b = plain(ctx.speed.binSeries([
    { accounts: 4, fast: 4, score_ms: 900, util: 0.5 },
    { accounts: 4, fast: 1, score_ms: null, util: null },
    { accounts: 0, fast: 0, score_ms: null, util: null }
  ]));
  assert.deepEqual(b.score, [[1, 0.9], [3, null], [5, null]]);
  assert.deepEqual(b.util, [[1, 50], [3, null], [5, null]]);
  assert.deepEqual(b.fast, [[1, 100], [3, 25], [5, null]]);
});

test('speed trend keeps legacy hours to the overall line', () => {
  const ctx = vm.createContext({ Date, Math, String, Number, Array, Object, JSON, isNaN, isFinite });
  vm.runInContext(logicBlock('SPEED_VIEW_LOGIC') + ';this.speed = SpeedViewLogic;', ctx);
  const now = Date.now();
  const iso = (h) => new Date(now - h * 3600 * 1000).toISOString();
  const g = (p50) => ({ p50_ms: p50 });
  const series = plain(ctx.speed.trendSeries({
    hours: [
      { hour: iso(30), schema: 'ranked', fast: g(1), slow: g(1), overall: g(1) },
      { hour: iso(3), schema: 'legacy_ab', fast: g(null), slow: g(null), overall: g(9000), fast_util: 0.5, overflow_share: 0.5, fast_percent: 0 },
      { hour: iso(2), schema: 'ranked', fast: g(1200), slow: g(8000), overall: g(2000), fast_util: 0.4, overflow_share: 0.031, fast_percent: 30 }
    ],
    live: { current: { hour: iso(0), schema: 'ranked', fast: g(null), slow: g(null), overall: g(null), fast_util: null, overflow_share: null, fast_percent: 30 } }
  }));
  assert.equal(series.times.length, 3, 'hours older than 24h are dropped');
  assert.ok(series.times[0].endsWith('（旧口径）'));
  assert.deepEqual(series.overallP50, [9, 2, null]);
  assert.deepEqual(series.fastP50, [null, 1.2, null]);
  assert.deepEqual(series.overflow, [null, 3.1, null]);
  assert.deepEqual(series.fastPercent, [null, 30, 30]);
});

function poolView() {
  const ctx = vm.createContext({ Date, Math, String, Number, Array, Object, JSON, isNaN, isFinite });
  vm.runInContext(logicBlock('SPEED_VIEW_LOGIC') + ';' + logicBlock('POOL_VIEW_LOGIC') + ';this.view = PoolViewLogic;', ctx);
  return ctx.view;
}
const bin = (score_ms, accounts = 10, fast = 0, util = 0.1) => ({ score_ms, accounts, fast, util });

test('pool view grades speed and counts true fast accounts', () => {
  const v = poolView();
  assert.equal(v.speedTone(null), null);
  assert.equal(v.speedTone(1499), 'ok');
  assert.equal(v.speedTone(1500), 'warn');
  assert.equal(v.speedTone(3999), 'warn');
  assert.equal(v.speedTone(4000), 'bad');
  assert.equal(v.trueFastCount([bin(300, 12), bin(1499, 5), bin(1500, 7), bin(null, 9)]), 17);
  assert.equal(v.trueFastCount(undefined), 0);
});

test('pool view finds the first cliff and explains when there is none', () => {
  const v = poolView();
  assert.deepEqual(plain(v.cliff([bin(400), bin(600), bin(5000), bin(9000)], true, 100, 100)), { pos: 4, percent: 4, fromMs: 600, toMs: 5000 });
  // A doubling below 1.5 seconds is not a cliff; neither is a big gap that does not double.
  assert.ok(v.cliff([bin(300), bin(700), bin(5000), bin(8000)], true, 100, 100).percent === 4);
  // The edge is a board position over all accounts; half of them scored doubles the fast percent.
  assert.equal(v.cliff([bin(400), bin(600), bin(5000)], true, 50, 100).percent, 8);
  assert.ok(v.cliff([bin(300), bin(700)], true).reason.includes('没有明显断崖'));
  assert.ok(v.cliff([bin(4000), bin(7000)], true).reason.includes('没有明显断崖'));
  // Unscored bins never form a cliff with their neighbours.
  assert.ok(v.cliff([bin(500), bin(null), bin(9000)], true).reason.includes('没有明显断崖'));
  assert.equal(v.cliff([bin(400), bin(5000)], false).reason, '测速还没就绪');
  const late = Array.from({ length: 50 }, (_, i) => bin(i < 48 ? 500 : 9000));
  // The true edge (96%) is kept and only the converted percent is snapped to 90.
  assert.equal(v.cliff(late, true, 100, 100).pos, 96);
  assert.equal(v.cliff(late, true, 100, 100).percent, 90);
  assert.equal(v.cliff(late, true, 0, 100).percent, null);
});

test('pool view cut readout counts slow accounts inside the fast group', () => {
  const v = poolView();
  const bins = [bin(500, 10), bin(1200, 10), bin(2000, 10), bin(null, 10)];
  const r = plain(v.cutReadout(bins, 6, 200, 4, 200));
  assert.deepEqual(r, { cut: 6, accounts: 12, edgeMs: 2000, slowInFast: 10, trueFast: 20, dirty: true });
  assert.equal(v.cutReadout(bins, 4, 200, 4, 200).slowInFast, 0);
  assert.equal(v.cutReadout(bins, 4, 200, 4, 200).dirty, false);
  assert.equal(v.cutReadout([], 30, 0, 30, 0).edgeMs, null);
  // The target counts scored accounts only, and the covered bins shrink with them.
  const half = plain(v.cutReadout(bins, 4, 200, 4, 100));
  assert.equal(half.accounts, 4);
  assert.equal(half.edgeMs, 500);
  // A cut covering less than half a bin has no data behind a verdict.
  assert.equal(v.cutReadout(bins, 28, 1620, 28, 20).edgeMs, null);
  assert.equal(v.cutReadout([bin(null, 10), bin(500, 10)], 2, 200, 2, 200).edgeMs, null);
});

test('pool view peak keeps the latest of equal maxima and ignores empty minutes', () => {
  const v = poolView();
  const pts = [{ time: 'a', attempts: 5 }, { time: 'b', attempts: 9 }, { time: 'c', attempts: 9 }, { time: 'd', attempts: 1 }];
  assert.equal(v.peak(pts, 'attempts').time, 'c');
  assert.equal(v.peak([{ time: 'a', attempts: 0 }], 'attempts'), null);
  assert.equal(v.peak(undefined, 'attempts'), null);
  assert.deepEqual(plain(v.gauge(25, 100, 120)), { used: 25, peak: 120, usedBar: 25, peakMark: 99.5 });
  assert.deepEqual(plain(v.gauge(5, 0, 3)), { used: 0, peak: 0, usedBar: 0, peakMark: 0 });
});

test('pool view capacity answer grades success and splits cooling reasons', () => {
  const v = poolView();
  const a = plain(v.capacityAnswer({ points: [{ time: '2026-11-03T08:36:00Z', success: 127, other_failures: 8 }], success_rate: 0.9406, rpm: 293, capacity: 33194, in_flight: 56, concurrency_enabled: true, concurrency_capacity: 3280, cooling: 658, cooling_reasons: { credential_quota: 657, cooldown: 1 } }));
  assert.equal(a.tone, 'warn');
  assert.equal(a.label, '成功率偏低');
  assert.equal(a.verdict, '近 5 分钟成功率 94.1%');
  assert.deepEqual(a.rows, [['在途并发', '56 / 3,280'], ['冷却中（额度用完 / 其他）', '658（657 / 1）']]);
  assert.equal(v.successTone(0.95).label, '稳定');
  assert.equal(v.successTone(0.8499).tone, 'danger');
  assert.equal(v.successTone(undefined).tone, 'off');
  assert.equal(v.capacityAnswer({ concurrency_enabled: true, concurrency_capacity: 10, unlimited_accounts: 2 }).rows[0][1], '0 / 10 + ∞×2');
});

test('pool view capacity answer hides an unenforced concurrency limit and lists invalid accounts', () => {
  const v = poolView();
  // Production 2026-11-03 17:03: limit disabled, default 1, 341 dead tokens split from cooling.
  const a = plain(v.capacityAnswer({ in_flight: 87, concurrency_enabled: false, concurrency_capacity: 1392, cooling: 563, cooling_reasons: { credential_quota: 563 }, invalid: 341 }));
  assert.deepEqual(a.rows, [['在途并发', '87（未限制）'], ['冷却中（额度用完 / 其他）', '563（563 / 0）'], ['失效或不可用（需处理）', '341', 'danger']]);
  assert.equal(plain(v.capacityAnswer({ invalid: 0 })).rows.length, 2);
});

test('pool view overload caveat needs recent attempts below 80% success and names the main failure', () => {
  const v = poolView();
  const pts = (o) => [{ time: '2026-11-03T08:36:00Z', success: 38, ...o }];
  assert.equal(v.overloadCaveat(null), null);
  assert.equal(v.overloadCaveat({ success_rate: 0.5, points: [] }), null);
  assert.equal(v.overloadCaveat({ success_rate: 0.8, capacity: 100, points: pts({ overload: 10 }) }), null);
  assert.equal(v.overloadCaveat({ home_mode: true, success_rate: 0.3, points: pts({ overload: 60 }) }), null);
  assert.equal(v.overloadCaveat({ success_rate: null, points: pts({ overload: 60 }) }), null);
  assert.deepEqual(plain(v.overloadCaveat({ success_rate: 0.38, capacity: 28393, points: pts({ overload: 60, rate_limits: 2 }) })), { rate: 0.38, cause: '上游过载严重', effective: 10789 });
  assert.equal(v.overloadCaveat({ success_rate: 0.5, capacity: 10, points: pts({ rate_limits: 9, overload: 1 }) }).cause, '上游限流');
  assert.equal(v.overloadCaveat({ success_rate: 0.5, capacity: 10, points: pts({ quota_exhausted: 9 }) }).cause, '额度用完');
  assert.equal(v.overloadCaveat({ success_rate: 0.5, capacity: 10, points: pts({ other_failures: 9 }) }).cause, '请求失败多');
  assert.equal(v.overloadCaveat({ success_rate: 0.5, points: pts({ overload: 9 }) }).effective, 0);
});

test('pool view speed answer follows the overflow grade only while ranking runs', () => {
  const v = poolView();
  const sp = { config: { enable: true }, live: { active: true, ready: true, fast: 328, slow: 1310, unscored: 269, overflow_share: 0.267, fast_p50_ms: 3052, slow_p50_ms: 3619, overall_p50_ms: 3378, bins: [bin(500, 30), bin(1600, 30)] } };
  const a = plain(v.speedAnswer(sp));
  assert.equal(a.tone, 'danger');
  assert.equal(a.label, '快号不够');
  assert.equal(a.verdict, '快组 3.1 秒，慢组 3.6 秒');
  assert.deepEqual(a.rows[0], ['本小时请求掉进慢组', '26.7%', 'danger']);
  assert.equal(a.rows[1][1], '328 / 1,310 / 269');
  assert.equal(a.rows[2][1], '约 30 个');
  const warming = plain(v.speedAnswer({ config: {}, live: { active: true, ready: false } }));
  assert.equal(warming.tone, 'off');
  assert.equal(warming.label, '测速中');
  assert.equal(warming.rows[2][1], '—');
  assert.equal(v.speedAnswer({ config: {}, live: { active: false } }).label, '未生效');
  const off = plain(v.speedAnswer({ config: { enable: false }, live: { active: false, fast: 300, slow: 900, scored: 1200, total: 1500, fast_p50_ms: 900, slow_p50_ms: 4000, bins: [bin(500, 30)] } }));
  assert.equal(off.verdict, '快慢池未开启，按原方式选号');
  assert.deepEqual(off.rows, [['有测速分数 / 可调度', '1,200 / 1,500'], ['真快号（首字 < 1.5 秒）', '约 30 个']]);
});

test('pool view converts the cut between scored percent and board position', () => {
  const v = poolView();
  assert.equal(v.cutPos(28, 961, 1620), 28 * 961 / 1620);
  assert.equal(v.cutFromPos(v.cutPos(28, 961, 1620), 961, 1620), 28);
  assert.equal(v.cutPos(30, 0, 1620), 0);
  assert.equal(v.cutFromPos(10, 0, 1620), null);
  assert.equal(v.cutFromPos(10, 5, 0), null);
  // One or 19 scored accounts still convert, so a cut can be preset before ranking is ready.
  assert.equal(v.cutFromPos(0.05, 1, 1620), 81);
  assert.equal(v.cutFromPos(50, 19, 1620), 90);
  assert.equal(v.cutFromPos(0.2, 19, 1620), 17);
});

test('pool view board shares one cut across stairs, members and tanks', () => {
  const v = poolView();
  const used = (b, share, n, q) => ({ ...b, used_share: share, used: n, requests: q });
  const sp = { live: { total: 1000, unscored: 10, bins: [used(bin(300, 20, 20), 0.5, 10, 31), used(bin(2000, 20, 5), null, 0, 0), used(bin(null, 20, 0), 0.002, 0, 1), used(bin(4000, 20, 0, 0.9), 0, 0, 0)] } };
  const o = plain(v.boardOption(sp, 20, 1000));
  assert.equal(o.series.length, 4);
  assert.deepEqual(o.series[0].data.map(d => d.value), [[1, 0.3], [3, 2], [5, 12], [7, 4]]);
  assert.deepEqual(o.series[0].data.map(d => d.itemStyle.color), ['#3ccf8e', '#f2a93b', '#2a3442', '#f2626a']);
  // Water is the live used share; the old capacity util (0.9 in the last bin) is ignored.
  assert.deepEqual(o.series[2].data, [[1, 50], [3, 0], [5, 0.6], [7, 0]]);
  assert.deepEqual(o.series[3].data, [[1, 50], [3, 100], [5, 99.4], [7, 100]]);
  assert.equal(o.series[2].name, '最近 1 分钟用过');
  for (const i of [0, 1, 2]) assert.equal(o.series[i].markLine.data[0].xAxis, 0);
  // fast percent 20 of 500 scored accounts out of 1000 sits at rank position 10.
  const scored = plain(v.boardOption({ live: { ...sp.live, scored: 500 } }, 20, 1000));
  for (const i of [0, 1, 2]) assert.equal(scored.series[i].markLine.data[0].xAxis, 10);
  assert.deepEqual(scored.series[0].markArea.data[0].map(p => p.xAxis), [0, 10]);
  assert.equal(scored.series[0].markLine.label.formatter, '快组目标 20%');
  assert.equal(o.xAxis[2].interval, 20);
  const narrow = plain(v.boardOption(sp, 20, 360));
  assert.equal(narrow.xAxis[2].interval, 50);
  assert.ok(plain(v.boardOption({ live: {} }, 30, 800)).graphic.some(g => g.style.text === '还没有测速数据'));
  const fmt = v.boardOption(sp, 20, 1000).tooltip.formatter;
  assert.ok(fmt({ value: [1, 50] }).endsWith('最近 1 分钟用过 10 / 20 个号（含测速），共 31 次请求'));
  assert.ok(fmt({ value: [3, 0] }).endsWith('最近 1 分钟使用：—'));
});

test('pool view request chart splits failures and the capacity sentence replaces the old chart', () => {
  const v = poolView();
  const t1 = '2026-11-03T08:35:00+08:00', t2 = '2026-11-03T08:36:00+08:00';
  const d = {
    capacity: 1000, schedulable: 50, concurrency_capacity: 100, success_rate: 0.95,
    points: [{ time: t1, attempts: 100, capacity: 1000, success: 90, overload: 4, rate_limits: 3, quota_exhausted: 2, other_failures: 1 }, { time: t2, attempts: 600, capacity: 1000, success: 600 }],
    concurrency_points: [{ time: t2, in_flight_peak: 70, concurrency_capacity: 100, concurrency_full_accounts: 4, concurrency_rejections: 2 }],
  };
  assert.equal(v.capacityOption, undefined);
  const req = plain(v.requestsOption(d));
  assert.deepEqual(req.series.map(s => s.name), ['成功', '过载 502/503', '429 限流', '额度用完', '其他']);
  assert.deepEqual(req.series.map(s => s.data[0]), [90, 4, 3, 2, 1]);
  assert.ok(req.series.every(s => s.stack === 'req'));
  assert.equal(v.rejections(d), 2);
  // Concurrency is mentioned only when its limit is enforced.
  assert.equal(v.capacityRead(d), '最近 60 分钟请求最多用到 RPM 上限的 60%，已经接近上限，考虑加号。');
  assert.equal(v.capacityRead({ ...d, concurrency_enabled: true }), '最近 60 分钟请求最多用到 RPM 上限的 60%，并发最多用到 70%，已经接近上限，考虑加号。');
  assert.equal(v.capacityRead({ ...d, points: [{ time: t1, attempts: 10, capacity: 1000, success: 10 }] }), '最近 60 分钟请求最多用到 RPM 上限的 1%，号池容量还很空。');
  // R uses each minute's own capacity: 300 of 400 then, even though capacity is 1000 now.
  assert.ok(v.capacityRead({ ...d, points: [{ time: t1, attempts: 300, capacity: 400, success: 300 }] }).includes('RPM 上限的 75%'));
  assert.equal(v.capacityRead({ ...d, capacity: 0 }), '现在没有可调度的容量（可调度账号 50 个）。');
  assert.equal(v.capacityRead({ capacity: 1000, points: [{ time: t1, attempts: 0, capacity: 1000 }] }), '');
  assert.equal(v.capacityRead({}), '');
  assert.equal(v.minuteKey('not a time'), null);
  assert.deepEqual(plain(v.commonLimit({ limits: [{ limit: 20, accounts: 5 }, { limit: 21, accounts: 9 }] })), { limit: 21, accounts: 9 });
});

test('pool view capacity sentence blames the main failure when success is low', () => {
  const v = poolView();
  // Production 2026-11-03 17:03: 2% of RPM used, 38% success, mostly overloads.
  const d = { capacity: 28393, success_rate: 0.38, points: [{ time: '2026-11-03T08:36:00Z', attempts: 528, capacity: 28393, success: 41, overload: 55 }] };
  assert.equal(v.capacityRead(d), '最近 60 分钟请求最多用到 RPM 上限的 2%。限制用户的不是容量，是上游过载严重：近 5 分钟成功率只有 38.0%。');
});

test('pool view keeps local counters out of the Home mode capacity answer', () => {
  const v = poolView();
  const a = plain(v.capacityAnswer({ home_mode: true, success_rate: 0.5, rpm: 10, capacity: 20 }));
  assert.equal(a.tone, 'off');
  assert.equal(a.verdict, '容量由 Home 调度端管理');
  assert.equal(a.big, '—');
  assert.equal(v.capacityRead({ home_mode: true, capacity: 10, points: [{ time: 'x', attempts: 9 }] }), '');
});

test('pool view does not grade success when the last five minutes had no requests', () => {
  const v = poolView();
  const idle = plain(v.capacityAnswer({ success_rate: 0, points: [{ time: '2026-11-03T08:00:00Z', success: 0 }, { time: '2026-11-03T08:01:00Z' }] }));
  assert.equal(idle.tone, 'off');
  assert.equal(idle.label, '暂无请求');
  assert.equal(idle.verdict, '近 5 分钟没有请求');
  // Only the five newest minutes count, whatever order the points arrive in.
  const pts = [6, 5, 4, 3, 2, 1].map((m, i) => ({ time: '2026-11-03T08:0' + m + ':00Z', success: i === 5 ? 50 : 0 }));
  assert.equal(v.recentAttempts({ points: pts }), 0);
  assert.equal(v.recentAttempts({ points: pts.slice().reverse() }), 0);
  const busy = plain(v.capacityAnswer({ success_rate: 0, points: [{ time: '2026-11-03T08:01:00Z', other_failures: 3 }] }));
  assert.equal(busy.tone, 'danger');
});

test('pool view rpm chart pairs each minute capacity with its requests and shows the live window last', () => {
  const v = poolView();
  const t = (m) => new Date(Date.UTC(2026, 10, 4, 0, m)).toISOString();
  const d = { capacity: 50, rpm: 40, points: [
    { time: t(1), capacity: 0, attempts: 0 },
    { time: t(2), capacity: 50, attempts: 30 },
    { time: t(3), capacity: 50, attempts: 46, fast_failures: 0 },
    { time: t(4), capacity: 40, attempts: 20, fast_failures: 2 },
    { time: t(5), capacity: 50, attempts: 7 },
  ] };
  const o = plain(v.rpmOption(d));
  assert.deepEqual(o.series[0].data, [null, 50, 50, 40, 50]);
  assert.deepEqual(o.series[1].data.map((b) => b.value), [0, 30, 46, 20, 40]);
  const colors = o.series[1].data.map((b) => b.itemStyle.color);
  assert.deepEqual(colors.slice(1), [v.COLORS.ok, v.COLORS.bad, v.COLORS.bad, v.COLORS.warn]);
  assert.equal(o.xAxis.data[4], '现在');
  assert.equal(o.series[1].data[4].label.formatter, '40 / 50（80%）');
  const tip = v.rpmOption(d).tooltip.formatter([{ dataIndex: 3 }]);
  assert.match(tip, /可用容量 40 次\/分/);
  assert.match(tip, /快速失败 529：2/);
});

test('pool view turns the probe share into a rate and a round time', () => {
  const v = poolView();
  const big = v.probePlan(23000, 1.7);
  assert.ok(Math.abs(big.perSecond - 6.5167) < 0.001);
  assert.ok(Math.abs(big.roundMinutes - 58.82) < 0.01);
  assert.equal(big.text, '按当前 23,000 个可调度账号：约每秒 6.5 个，一轮约 59 分钟');
  assert.equal(v.probePlan(23000, '10').text, '按当前 23,000 个可调度账号：约每秒 38 个，一轮约 10 分钟');
  assert.equal(v.probePlan(600, 1.7).text, '按当前 600 个可调度账号：约每秒 0.17 个，一轮约 59 分钟');
  assert.equal(v.probePlan(0, 2).text, '按当前 0 个可调度账号：约每秒 0 个，一轮约 50 分钟');
  assert.equal(v.probePlan(undefined, 2).perSecond, 0);
  for (const bad of [0.5, 10.5, '', 'x', NaN]) {
    const plan = v.probePlan(23000, bad);
    assert.equal(plan.perSecond, null);
    assert.equal(plan.text, '比例需在 1% 到 10% 之间');
  }
});

vm.runInContext(logicBlock('WEB_TEXT_LOGIC'), context);
const wtl = context.WebTextLogic;
const wtConfig = () => wtl.normalizeConfig({
  enabled: true, 'error-status': 529, 'discovery-interval': '30m', 'max-concurrency-per-account': 2,
  models: [{ alias: 'gpt-web', candidates: [{ model: 'gpt-5-2', 'thinking-effort': true }, { model: '*_gate_*', 'max-chars': -1 }] }],
});

test('web text snapshot normalization covers status, candidates, dropped aliases and discovery', () => {
  const snap = plain(wtl.normalizeSnapshot({
    enabled: false, disabled_reason: 'web-text.enabled is false', last_attempt_at: '0001-01-01T00:00:00Z', last_success_at: '2026-12-08T10:00:00Z',
    discovery_stale: true, last_error: 'boom', boot_id: 'b1', applied_config_etag: 'e1',
    catalog: [{ slug: 'gpt-5-2', last_seen_at: '2026-12-08T10:00:00Z' }],
    aliases: [{ alias: 'gpt-web', candidates: [
      { model: 'gpt-5-2', available: true, consecutive_failures: 1, context_limit_tokens: 22000, max_chars: 118000 },
      { model: 'x_gate_12', expanded_from: '*_gate_*', available: false, disabled_reason: 'not_found', next_probe_at: '2026-12-08T11:00:00Z' },
      { model: '*_gate_9*', disabled_reason: 'not_discovered' },
    ] }],
    dropped_aliases: [{ alias: 'dup', reason: 'conflicts with oauth alias' }],
    discovery: { loop_running: true, state: 'running', current_round: 8, latest_round: 8, recent: [{ round: 7, outcome: 'succeeded', finished_at: '2026-12-08T10:00:00Z' }] },
    counters: { requests: 5, empty_response: 1 },
  }));
  assert.equal(snap.enabled, false);
  assert.equal(snap.lastAttemptAt, '');
  assert.equal(snap.lastSuccessAt, '2026-12-08T10:00:00Z');
  assert.equal(snap.stale, true);
  assert.equal(snap.bootId, 'b1');
  assert.equal(snap.appliedEtag, 'e1');
  const [ok, off, nd] = snap.aliases[0].candidates;
  assert.equal(snap.aliases[0].usable, 1);
  assert.deepEqual([ok.available, ok.restorable, ok.order], [true, false, 1]);
  assert.deepEqual([off.available, off.restorable, off.expandedFrom, off.nextProbeAt], [false, true, '*_gate_*', '2026-12-08T11:00:00Z']);
  assert.deepEqual([nd.notDiscovered, nd.restorable, nd.available], [true, false, false]);
  assert.equal(wtl.candidateState(off).label, '停用：上游不存在');
  assert.equal(wtl.candidateState(nd).tone, 'off');
  assert.deepEqual(snap.dropped, [{ alias: 'dup', reason: 'conflicts with oauth alias' }]);
  assert.deepEqual(snap.discovery, { loopRunning: true, state: 'running', currentRound: 8, latestRound: 8, recent: [{ round: 7, outcome: 'succeeded', finishedAt: '2026-12-08T10:00:00Z' }] });
  assert.equal(wtl.discoveryText(snap.discovery), '执行中 · 第 8 轮');
  const empty = plain(wtl.normalizeSnapshot(null));
  assert.deepEqual([empty.aliases, empty.catalog, empty.dropped, empty.discovery.recent], [[], [], [], []]);
});

test('web text counters list every field with a Chinese label and keep unknown ones', () => {
  const rows = plain(wtl.counterRows({ requests: 3, model_unknown: 2, future_counter: 4 }));
  assert.equal(rows.length, 13);
  assert.deepEqual(rows.slice(0, 2).map((r) => [r.key, r.label, r.value]), [['requests', '请求总数', 3], ['empty_response', '空回复', 0]]);
  for (const key of ['requests', 'empty_response', 'builtin_only', 'context_length_exceeded', 'unsupported_history', 'tool_protocol_error',
    'candidate_unavailable', 'malformed_tool_call', 'extra_tool_call_dropped', 'builtin_tool_calls', 'model_mismatch', 'model_unknown']) {
    const row = rows.find((r) => r.key === key);
    assert.ok(row && /[一-龥]/.test(row.label), key + ' needs a Chinese label');
  }
  assert.deepEqual(rows[12], { key: 'future_counter', label: 'future_counter', value: 4 });
});

test('web text draft is a deep copy and dirty compares the payload, not the raw input text', () => {
  const base = wtConfig();
  assert.deepEqual(plain(base.models[0].candidates[1]), { model: '*_gate_*', 'thinking-effort': false, 'context-limit-tokens': 0, 'max-chars': -1 });
  const draft = wtl.cloneDraft(base);
  draft.models[0].candidates[0].model = 'changed';
  assert.equal(base.models[0].candidates[0].model, 'gpt-5-2');
  assert.equal(wtl.isDirty(draft, base), true);
  const same = wtl.cloneDraft(base);
  same['error-status'] = wtl.parseIntField(' 529 ');
  same.models[0].alias = ' gpt-web ';
  assert.equal(wtl.isDirty(same, base), false);
  same.enabled = false;
  assert.equal(wtl.isDirty(same, base), true);
  assert.equal(wtl.isDirty(null, base), false);
  assert.deepEqual(plain(wtl.toPayload(base)), {
    enabled: true, 'error-status': 529, 'discovery-interval': '30m', 'max-concurrency-per-account': 2,
    models: [{ alias: 'gpt-web', candidates: [{ model: 'gpt-5-2', 'thinking-effort': true }, { model: '*_gate_*', 'max-chars': -1 }] }],
  });
  assert.deepEqual(plain(wtl.toPayload(wtl.normalizeConfig({ enabled: false }))).models, []);
  assert.equal(wtl.normalizeConfig({})['error-status'], 529);
});

test('web text adds a catalog slug as the last candidate or as a new alias without touching the input draft', () => {
  const draft = wtConfig();
  const added = wtl.addSlugToAlias(draft, 0, 'gpt-6');
  assert.equal(added.ok, true);
  assert.deepEqual(plain(added.draft.models[0].candidates.map((c) => c.model)), ['gpt-5-2', '*_gate_*', 'gpt-6']);
  assert.equal(draft.models[0].candidates.length, 2);
  const dup = wtl.addSlugToAlias(added.draft, 0, 'GPT-6');
  assert.equal(dup.ok, false);
  assert.match(dup.message, /已在别名 gpt-web/);
  assert.equal(wtl.addSlugToAlias(draft, 5, 'x').ok, false);
  const created = wtl.newAliasFromSlug(draft, 'gpt-6');
  assert.equal(created.ok, true);
  assert.deepEqual(plain(created.draft.models[1]), { alias: 'gpt-6', candidates: [{ model: 'gpt-6', 'thinking-effort': false, 'context-limit-tokens': 0, 'max-chars': 0 }] });
  assert.equal(draft.models.length, 1);
  assert.equal(wtl.newAliasFromSlug(draft, 'GPT-WEB').ok, false);
  assert.deepEqual(plain(wtl.aliasesWithModel(added.draft, 'gpt-6')), ['gpt-web']);
  const list = ['a', 'b', 'c'];
  assert.equal(wtl.moveItem(list, 0, -1), false);
  assert.equal(wtl.moveItem(list, 2, 1), false);
  assert.equal(wtl.moveItem(list, 1, -1), true);
  assert.deepEqual(list, ['b', 'a', 'c']);
});

test('web text local validation mirrors the backend rules', () => {
  assert.deepEqual(plain(wtl.validateDraft(wtConfig())), []);
  const d = wtConfig();
  d['error-status'] = 302;
  d['discovery-interval'] = '30s';
  d['max-concurrency-per-account'] = -1;
  d.models.push({ alias: 'GPT-WEB', candidates: [{ model: ' ', 'context-limit-tokens': -5, 'max-chars': -2 }] });
  d.models.push({ alias: 'a/b', candidates: [] });
  d.models.push({ alias: 'x(high)', candidates: [{ model: 'm', 'context-limit-tokens': '1.5', 'max-chars': 0 }] });
  d.models.push({ alias: '', candidates: [{ model: 'm' }] });
  const problems = plain(wtl.validateDraft(d)).join('\n');
  for (const want of ['错误状态码', '不能小于 1m', '单号并发', '别名 GPT-WEB：与其他别名重复', '候选 1：模型不能为空', '候选 1：上下文上限', '候选 1：字数上限',
    '别名 a/b：名称不能包含 /', '别名 a/b：至少需要一个候选', '别名 x(high)：名称不能带思考后缀', '第 5 个别名：名称不能为空']) {
    assert.ok(problems.includes(want), 'missing problem ' + want + '\n' + problems);
  }
  const blank = wtConfig();
  blank['error-status'] = wtl.parseIntField('');
  blank['discovery-interval'] = '';
  blank['max-concurrency-per-account'] = wtl.parseIntField('');
  assert.deepEqual(plain(wtl.validateDraft(blank)), []);
  blank['discovery-interval'] = 'soon';
  assert.match(wtl.validateDraft(blank)[0], /格式不正确/);
  assert.equal(wtl.parseDuration('1h30m'), 5400000);
  assert.equal(wtl.parseDuration('1.5h'), 5400000);
  assert.equal(wtl.parseDuration('30'), null);
  assert.equal(wtl.parseIntField('abc'), 'abc');
  assert.equal(wtl.parseIntField('-1'), -1);
});

test('web text discovery wait ends on done, cancelled, expired and restarted', () => {
  const snap = (over) => ({ bootId: 'b1', discovery: Object.assign({ loopRunning: true, state: 'idle', currentRound: 0, latestRound: 8, recent: [] }, over) });
  const wait = { round: 8, bootId: 'b1' };
  assert.equal(wtl.discoveryWait(wait, snap({ state: 'queued', currentRound: 8 })).status, 'pending');
  // A snapshot taken before the round was allocated keeps waiting.
  assert.equal(wtl.discoveryWait(wait, snap({ latestRound: 7 })).status, 'pending');
  const done = plain(wtl.discoveryWait(wait, snap({ recent: [{ round: 8, outcome: 'no_auth', finishedAt: 't' }] })));
  assert.deepEqual(done, { status: 'done', outcome: 'no_auth', finishedAt: 't' });
  assert.equal(wtl.discoveryWaitText(wait, done), '第 8 轮发现结束：无可用账号');
  const cancelled = wtl.discoveryWait(wait, snap({ recent: [{ round: 8, outcome: 'cancelled' }] }));
  assert.equal(wtl.discoveryWaitText(wait, cancelled), '第 8 轮已取消（配置变化）');
  const expired = wtl.discoveryWait(wait, snap({ currentRound: 30, latestRound: 30, recent: [{ round: 29, outcome: 'succeeded' }] }));
  assert.equal(expired.status, 'expired');
  assert.equal(wtl.discoveryWaitText(wait, expired), '第 8 轮结果已过期');
  const restarted = wtl.discoveryWait(wait, { bootId: 'b2', discovery: snap({ recent: [{ round: 8, outcome: 'succeeded' }] }).discovery });
  assert.equal(restarted.status, 'restarted');
  assert.equal(wtl.discoveryWaitText(wait, restarted), '服务已重启，原轮次结果不可用');
});

test('web text apply wait confirms the saved etag or times out after 30 seconds', () => {
  const wait = { etag: 'new', startedAt: 1000 };
  assert.equal(wtl.applyWait(wait, 'old', 2000), 'pending');
  assert.equal(wtl.applyWait(wait, '', 2000), 'pending');
  assert.equal(wtl.applyWait(wait, 'new', 99999), 'applied');
  assert.equal(wtl.applyWait(wait, 'old', 31000), 'timeout');
});

test('web text config responses never overwrite a dirty or saving draft and stale reads are dropped', () => {
  assert.equal(wtl.configResponseAction(1, 2, false, false, false), 'drop');
  assert.equal(wtl.configResponseAction(1, 2, false, false, true), 'drop');
  assert.equal(wtl.configResponseAction(2, 2, true, false, false), 'keep');
  assert.equal(wtl.configResponseAction(2, 2, false, true, false), 'keep');
  assert.equal(wtl.configResponseAction(2, 2, false, false, false), 'replace');
  assert.equal(wtl.configResponseAction(2, 2, true, false, true), 'replace');
});

test('web text confirms enabling and disabling, and classifies save and restore failures', () => {
  assert.equal(wtl.enabledConfirm(true, true), '');
  assert.equal(wtl.enabledConfirm(true, false), '该实例所有 web 别名请求将不再走 Web 线');
  assert.equal(wtl.enabledConfirm(false, true), 'web 别名将开始占用 codex 账号的 Web 额度并启动发现');
  const conflict = plain(wtl.saveError(412, { error: 'web-text config was changed', etag: 'x' }));
  assert.equal(conflict.conflict, true);
  assert.match(conflict.message, /配置已被他人修改/);
  const bad = plain(wtl.saveError(400, { error: 'invalid web-text config', problems: ['alias X: conflicts'] }));
  assert.deepEqual(bad.problems, ['alias X: conflicts']);
  assert.equal(wtl.saveError(503, {}).conflict, false);
  assert.equal(wtl.restoreResult(200, {}), 'ok');
  assert.equal(wtl.restoreResult(404, { code: 'candidate_not_found' }), 'changed');
  assert.equal(wtl.restoreResult(404, {}), 'error');
  assert.equal(wtl.restoreResult(401, {}), 'auth');
});

test('web text counterRows skips map fields and tagRows sorts by count', () => {
  const rows = plain(wtl.counterRows({ requests: 3, ui_tags_removed: { badge: 2 }, future_count: 4 }));
  assert.ok(rows.some((r) => r.key === 'future_count' && r.value === 4));
  assert.ok(!rows.some((r) => r.key === 'ui_tags_removed'));
  assert.deepEqual(plain(wtl.tagRows({ box: 1, badge: 5, cite: 5, zero: 0 })), [
    { name: 'badge', count: 5 }, { name: 'cite', count: 5 }, { name: 'box', count: 1 }
  ]);
  assert.equal(plain(wtl.tagRows({ a: 1, b: 2, c: 3 }, 2)).length, 2);
  assert.deepEqual(plain(wtl.tagRows(undefined)), []);
});

test('web text messages-per-hour is sent when loaded or typed, null when cleared, omitted when absent and untouched', () => {
  const absent = wtConfig();
  assert.equal(absent.mphLoaded, false);
  assert.equal(absent['messages-per-hour'], '');
  assert.equal('messages-per-hour' in plain(wtl.toPayload(absent)), false);
  const typed = wtl.cloneDraft(absent);
  typed['messages-per-hour'] = wtl.mphField(' 120 ');
  assert.equal(wtl.toPayload(typed)['messages-per-hour'], 120);
  assert.equal(wtl.isDirty(typed, absent), true);
  typed['messages-per-hour'] = wtl.mphField('');
  assert.equal('messages-per-hour' in plain(wtl.toPayload(typed)), false);
  assert.equal(wtl.isDirty(typed, absent), false);

  const loaded = wtl.normalizeConfig({ enabled: true, 'messages-per-hour': 75 });
  assert.equal(loaded.mphLoaded, true);
  assert.equal(wtl.toPayload(loaded)['messages-per-hour'], 75);
  const zero = wtl.cloneDraft(loaded);
  zero['messages-per-hour'] = wtl.mphField('0');
  assert.equal(wtl.toPayload(zero)['messages-per-hour'], 0);
  assert.equal(wtl.isDirty(zero, loaded), true);
  const cleared = wtl.cloneDraft(loaded);
  cleared['messages-per-hour'] = wtl.mphField('');
  assert.equal(wtl.toPayload(cleared)['messages-per-hour'], null);
  assert.ok('messages-per-hour' in plain(wtl.toPayload(cleared)));
  assert.equal(wtl.normalizeConfig({ 'messages-per-hour': null }).mphLoaded, true);
  assert.equal(wtl.toPayload(wtl.normalizeConfig({ 'messages-per-hour': null }))['messages-per-hour'], null);
});

test('web text messages-per-hour validation accepts blank and 0–10000 only', () => {
  const d = wtConfig();
  for (const ok of ['', '0', '75', '10000']) {
    d['messages-per-hour'] = wtl.mphField(ok);
    assert.deepEqual(plain(wtl.validateDraft(d)), [], ok);
  }
  for (const bad of ['-1', '10001', '1.5', 'x']) {
    d['messages-per-hour'] = wtl.mphField(bad);
    assert.match(wtl.validateDraft(d).join('\n'), /每号每小时消息上限需为 0–10000/, bad);
  }
});

const wq = context.WebTextQuotaLogic;
const quotaBody = () => ({
  summary: {
    line_active: true, cap: 75, total: 120, available: 80, capped: 30, invalid: 5, disabled: 3, ineligible: 2,
    earliest_recover: '2026-12-09T10:30:00Z', messages_left: 4321, sent_last_hour: 900, capped429_last_hour: 12,
    trend: Array.from({ length: 1440 }, (_, i) => ({ minute: new Date(Date.UTC(2026, 11, 8, 10, 0) + i * 60000).toISOString(), sent: i % 3, capped429: i % 100 === 0 ? 1 : 0 })),
    scan: { running: true, started_at: '2026-12-09T09:00:00Z', finished_at: null, queued: 10, succeeded: 3, failed: 1, last_error: '' },
    settings: { scan_enabled: true, scan_concurrency: 5, scan_interval_minutes: 60 },
    generated_at: '2026-12-09T10:00:00Z',
  },
  accounts: [{
    key_hash: 'abcd1234', name: 'codex-a.json', credentials: 2, status: 'capped', used: 75, cap: 75, window_start: '2026-12-09T09:10:00Z',
    capped_until: '2026-12-09T10:10:00Z', cap_source: '429', last_429_at: '2026-12-09T09:50:00Z', count_429: 3, last_scan_at: null,
    image_gen_remaining: null, image_gen_reset_after: null,
  }],
  page: 1, size: 50, total_filtered: 30,
});

test('web text quota normalize is defensive and keeps null messages_left and image_gen as unknown', () => {
  const v = plain(wq.normalize(quotaBody()));
  assert.equal(v.summary.cap, 75);
  assert.equal(v.summary.messagesLeft, 4321);
  assert.equal(v.summary.trend.length, 1440);
  assert.deepEqual(v.summary.settings, { enabled: true, concurrency: 5, interval: 60 });
  assert.equal(v.summary.scan.finishedAt, '');
  const a = v.accounts[0];
  assert.deepEqual([a.name, a.credentials, a.status, a.used, a.cap, a.source, a.count429, a.imageGenRemaining, a.lastScanAt], ['codex-a.json', 2, 'capped', 75, 75, '429', 3, null, '']);
  assert.equal(v.totalFiltered, 30);
  const body = quotaBody();
  body.summary.messages_left = null;
  body.summary.cap = 0;
  const off = wq.normalize(body).summary;
  assert.equal(off.messagesLeft, null);
  assert.equal(wq.messagesLeftText(off), '未知');
  assert.equal(wq.capText(0), '不限');
  assert.equal(wq.messagesLeftText(wq.normalize(quotaBody()).summary), '4,321');
  const empty = plain(wq.normalize(null));
  assert.deepEqual([empty.accounts, empty.summary.trend, empty.page, empty.size], [[], [], 1, 50]);
  assert.deepEqual(empty.summary.settings, { enabled: false, concurrency: 3, interval: 30 });
});

test('web text quota labels status, source and counts per filter', () => {
  assert.deepEqual(plain(wq.FILTERS), ['all', 'capped', 'available', 'disabled', 'invalid', 'ineligible']);
  assert.deepEqual(plain(wq.statusLabel('capped')), { label: '被限', tone: 'warn' });
  assert.equal(wq.statusLabel('ineligible').label, '不可承接');
  assert.equal(wq.statusLabel('invalid').label, '失效');
  assert.equal(wq.statusLabel('weird').label, 'weird');
  assert.equal(wq.sourceLabel('429'), '上游 429');
  assert.equal(wq.sourceLabel('local'), '本地计数');
  assert.equal(wq.sourceLabel('init'), '上游校正');
  assert.equal(wq.sourceLabel('scan'), '扫描');
  assert.equal(wq.sourceLabel(''), '—');
  const s = wq.normalize(quotaBody()).summary;
  assert.equal(wq.statusCount(s, 'all'), 120);
  assert.equal(wq.statusCount(s, 'capped'), 30);
  assert.equal(wq.statusCount(s, 'ineligible'), 2);
  assert.equal(wq.query('capped', 2, 50), '?status=capped&page=2&size=50');
  assert.equal(wq.query('bogus', 0, 0), '?status=all&page=1&size=50');
});

test('web text quota recover formatting uses local time and a relative hint', () => {
  const now = Date.parse('2026-12-09T10:00:00Z');
  assert.equal(wq.relativeUntil('2026-12-09T10:12:00Z', now), '约 12 分钟后');
  assert.equal(wq.relativeUntil('2026-12-09T10:00:30Z', now), '约 1 分钟后');
  assert.equal(wq.relativeUntil('2026-12-09T11:05:00Z', now), '约 1 小时 5 分钟后');
  assert.equal(wq.relativeUntil('2026-12-09T12:00:00Z', now), '约 2 小时后');
  assert.equal(wq.relativeUntil('2026-12-09T09:00:00Z', now), '已到期');
  assert.equal(wq.relativeUntil('', now), '');
  const d = new Date('2026-12-09T10:12:00Z');
  const p = (n) => String(n).padStart(2, '0');
  const at = p(d.getMonth() + 1) + '-' + p(d.getDate()) + ' ' + p(d.getHours()) + ':' + p(d.getMinutes());
  assert.deepEqual(plain(wq.formatRecover('2026-12-09T10:12:00Z', now)), { at, rel: '约 12 分钟后', text: at + '（约 12 分钟后）' });
  assert.deepEqual(plain(wq.formatRecover('', now)), { at: '', rel: '', text: '—' });
});

test('web text quota trend becomes 60 one-minute bars or 144 ten-minute bars', () => {
  const trend = wq.normalize(quotaBody()).summary.trend;
  const hour = wq.trendBars(trend, '1h');
  assert.equal(hour.length, 60);
  assert.equal(hour[59].start, trend[1439].t);
  assert.equal(hour[59].end - hour[59].start, 60000);
  assert.equal(hour[0].sent, trend[1380].sent);
  const day = wq.trendBars(trend, '24h');
  assert.equal(day.length, 144);
  assert.equal(day[143].end, trend[1439].t + 60000);
  assert.equal(day[0].start, trend[0].t);
  assert.equal(day[0].points.length, 10);
  // sent = i % 3 over 0..9 -> 0+1+2+0+1+2+0+1+2+0 = 9; capped429 only at i = 0.
  assert.deepEqual([day[0].sent, day[0].capped429], [9, 1]);
  const total = day.reduce((n, b) => n + b.sent, 0);
  assert.equal(total, trend.reduce((n, p) => n + p.sent, 0));
  assert.equal(wq.findBar(day, day[7].start), 7);
  assert.equal(wq.findBar(day, 1), -1);
  // Short trends group from the newest point; the oldest bar may be partial.
  const short = wq.trendBars(trend.slice(0, 25), '24h');
  assert.deepEqual(plain(short.map((b) => b.points.length)), [5, 10, 10]);
  assert.deepEqual(plain(wq.trendBars([], '1h')), []);
  // An expanded 10-minute bar re-renders as its 10 minute points.
  assert.equal(wq.trendBars(day[3].points, '1h').length, 10);
  assert.match(wq.barTip(day[0]), /\n发送 9 · 上游 429 1 · 流内限额 0$/);
});

test('web text quota keeps in-stream usage limits apart from the 429s', () => {
  const body = quotaBody();
  body.summary.stream_limit_last_hour = 7;
  body.summary.trend = body.summary.trend.map((p, i) => ({ ...p, stream_limit: i % 5 === 0 ? 2 : 0 }));
  body.accounts[0].cap_source = 'stream_limit';
  body.accounts[0].last_stream_limit_at = '2026-12-09T09:55:00Z';
  body.accounts[0].count_stream_limit = 4;
  const v = wq.normalize(body);
  assert.equal(v.summary.streamLimitLastHour, 7);
  assert.equal(v.summary.capped429LastHour, 12);
  const a = v.accounts[0];
  assert.deepEqual([a.countStreamLimit, a.lastStreamLimitAt, a.count429], [4, '2026-12-09T09:55:00Z', 3]);
  assert.equal(wq.sourceLabel(a.source), '流内限额');
  const hour = wq.trendBars(v.summary.trend, '1h');
  assert.equal(hour[0].streamLimit, v.summary.trend[1380].streamLimit);
  const day = wq.trendBars(v.summary.trend, '24h');
  // stream_limit = 2 at i = 0 and 5 of the first ten minutes; 429 only at i = 0.
  assert.deepEqual([day[0].streamLimit, day[0].capped429], [4, 1]);
  assert.match(wq.barTip(day[0]), /· 上游 429 1 · 流内限额 4$/);
  // Older servers without the fields read as zero.
  const old = wq.normalize(quotaBody());
  assert.equal(old.summary.streamLimitLastHour, 0);
  assert.equal(old.summary.trend[0].streamLimit, 0);
  assert.equal(old.accounts[0].countStreamLimit, 0);
  const d = new Date('2026-12-09T09:55:00Z');
  const p = (n) => String(n).padStart(2, '0');
  const when = p(d.getMonth() + 1) + '-' + p(d.getDate()) + ' ' + p(d.getHours()) + ':' + p(d.getMinutes());
  assert.deepEqual(plain(wq.lastLimitText('2026-12-09T09:55:00Z', 4)), { when, total: '共 4 次', text: when + ' 共 4 次' });
  assert.deepEqual(plain(wq.lastLimitText('', 2)), { when: '', total: '共 2 次', text: '共 2 次' });
  assert.deepEqual(plain(wq.lastLimitText('', 0)), { when: '', total: '', text: '—' });
});

test('web text quota chart scale and pager math', () => {
  assert.deepEqual(plain(wq.niceScale(0)), { max: 4, step: 1 });
  assert.deepEqual(plain(wq.niceScale(7)), { max: 8, step: 2 });
  assert.deepEqual(plain(wq.niceScale(37)), { max: 40, step: 10 });
  assert.deepEqual(plain(wq.niceScale(130)), { max: 200, step: 50 });
  assert.deepEqual(plain(wq.pageInfo(1, 50, 30)), { page: 1, pages: 1, hasPrev: false, hasNext: false, text: '第 1 / 1 页，共 30 个' });
  assert.deepEqual(plain(wq.pageInfo(2, 50, 120)), { page: 2, pages: 3, hasPrev: true, hasNext: true, text: '第 2 / 3 页，共 120 个' });
  assert.equal(wq.pageInfo(5, 50, 120).page, 3);
  assert.equal(wq.pageInfo(3, 50, 0).text, '第 1 / 1 页，共 0 个');
  assert.equal(wq.usedText({ used: 12, cap: 75 }), '12 / 75');
  assert.equal(wq.usedText({ used: 12, cap: 0 }), '12 / 不限');
  assert.equal(wq.usedRatio({ used: 90, cap: 75 }), 1);
});

test('web text quota scan progress, settings validation and action results', () => {
  const s = wq.normalize(quotaBody()).summary;
  assert.deepEqual(plain(wq.scanProgress(s.scan)), { state: 'running', done: 4, ratio: 0.4, text: '扫描中 4 / 10（成功 3 · 失败 1）' });
  assert.equal(wq.scanProgress(wq.normalize({}).summary.scan).text, '尚未扫描');
  assert.equal(wq.scanProgress({ running: false, finishedAt: 'x', startedAt: 'x', queued: 2, succeeded: 2, failed: 0 }).state, 'done');
  assert.deepEqual(plain(wq.validateSettings({ enabled: true, concurrency: '3', interval: ' 30 ' })), {
    problems: [], body: { scan_enabled: true, scan_concurrency: 3, scan_interval_minutes: 30 },
  });
  for (const [conc, interval, want] of [['0', '30', /并发需为 1–20/], ['21', '30', /并发/], ['2.5', '30', /并发/], ['3', '4', /间隔需为 5–1440/], ['3', '1441', /间隔/], ['3', '', /间隔/]]) {
    const r = wq.validateSettings({ enabled: false, concurrency: conc, interval });
    assert.equal(r.body, null);
    assert.match(r.problems.join(';'), want);
  }
  assert.deepEqual(plain(wq.scanResult(202, { queued: 7 })), { text: '已排队 7 个账号', tone: 'ok' });
  assert.equal(wq.scanResult(202, { queued: 0 }).tone, 'warn');
  assert.deepEqual(plain(wq.scanResult(409, { error: 'scan already running' })), { text: '扫描进行中', tone: 'warn' });
  assert.equal(wq.scanResult(503, {}).text, '额度服务未启动');
  assert.equal(wq.scanResult(500, { error: 'boom' }).text, '扫描失败：boom');
  assert.equal(wq.settingsResult(200, {}).tone, 'ok');
  assert.equal(wq.settingsResult(400, { error: 'scan_concurrency must be 1-20' }).text, '设置被拒绝：scan_concurrency must be 1-20');
  assert.equal(wq.settingsResult(503, {}).text, '额度服务未启动');
});

test('web text tool protocol is kept from the loaded config, sent back, and omitted when auto was never set', () => {
  const base = wtl.normalizeConfig({
    enabled: true,
    models: [
      { alias: 'plain', candidates: [{ model: 'm1' }] },
      { alias: 'act', 'tool-protocol': 'action', candidates: [{ model: 'm2' }] },
      { alias: 'auto-set', 'tool-protocol': 'auto', candidates: [{ model: 'm3' }] },
    ],
  });
  const models = plain(wtl.toPayload(base)).models;
  assert.equal('tool-protocol' in models[0], false);
  assert.equal(models[1]['tool-protocol'], 'action');
  assert.equal(models[2]['tool-protocol'], 'auto');
  assert.deepEqual(base.models.map((m) => wtl.toolProtocolChoice(m)), ['auto', 'action', 'auto']);
  assert.deepEqual(plain(wtl.TOOL_PROTOCOLS).map((o) => o.label), ['自动', 'tool_call', 'action']);

  // An alias loaded without a value: picking a protocol sends it, going back to 自动 omits the key again.
  const draft = wtl.cloneDraft(base);
  wtl.setToolProtocol(draft.models[0], 'tool_call');
  assert.equal(wtl.toPayload(draft).models[0]['tool-protocol'], 'tool_call');
  assert.equal(wtl.isDirty(draft, base), true);
  wtl.setToolProtocol(draft.models[0], 'auto');
  assert.equal('tool-protocol' in plain(wtl.toPayload(draft)).models[0], false);
  assert.equal(wtl.isDirty(draft, base), false);

  // An alias loaded with a value: 自动 is sent explicitly so the server clears it.
  wtl.setToolProtocol(draft.models[1], 'auto');
  assert.equal(wtl.toPayload(draft).models[1]['tool-protocol'], 'auto');
  assert.equal(wtl.toolProtocolChoice(draft.models[1]), 'auto');

  // New aliases (catalog or 新增别名) start at 自动 and omit the key.
  const added = wtl.newAliasFromSlug(base, 'gpt-6').draft;
  assert.equal(wtl.toolProtocolChoice(added.models[3]), 'auto');
  assert.equal('tool-protocol' in plain(wtl.toPayload(added)).models[3], false);
  wtl.setToolProtocol(added.models[3], 'action');
  assert.equal(wtl.toPayload(added).models[3]['tool-protocol'], 'action');
});

test('web text quota capacity card: used / total, cap 0 last-hour sends, empty pool, older server', () => {
  const withCap = (total, used, cap = 75) => {
    const body = quotaBody();
    body.summary.cap = cap;
    body.summary.capacity_total = total;
    body.summary.capacity_used = used;
    return wq.normalize(body).summary;
  };
  const full = plain(wq.capacityView(withCap(75, 75)));
  assert.deepEqual([full.mode, full.text, full.percent, full.ratio, full.full], ['capped', '75 / 75', 100, 1, true]);
  const pool = plain(wq.capacityView(withCap(9000, 4321)));
  assert.deepEqual([pool.text, pool.percent, pool.full], ['4,321 / 9,000', 48, false]);
  const empty = plain(wq.capacityView(withCap(0, 0)));
  assert.deepEqual([empty.mode, empty.text, empty.percent, empty.ratio], ['capped', '0 / 0', null, 0]);
  const unlimited = plain(wq.capacityView(withCap(null, 1234, 0)));
  assert.deepEqual([unlimited.mode, unlimited.text, unlimited.percent], ['unlimited', '最近 1 小时发送 1,234 · 不限', null]);
  const old = plain(wq.capacityView(wq.normalize(quotaBody()).summary));
  assert.deepEqual([old.mode, old.text], ['unknown', '—']);
  // Defensive: used above total never draws past 100%.
  assert.equal(wq.capacityView(withCap(75, 90)).percent, 100);
});

test('web text live state normalizes snapshot.live, builds cards and tips', () => {
  assert.equal(wtl.normalizeLive(undefined), null);
  assert.equal(wtl.normalizeSnapshot({}).live, null);
  const live = wtl.normalizeSnapshot({ live: {
    inflight_requests: 3, inflight_accounts: 2, inflight_credentials: 3, max_concurrency_per_account: 2,
    rpm_requests: 12, rpm_sends: 15, rpm_errors: 1,
    series: [
      { minute: 1800000060, requests: 2, sends: 3, errors: 0 },
      { minute: 1800000000, requests: 1, sends: 1, errors: 1 },
      { minute: 0, requests: 9 },
      { minute: 1800000120, requests: -4, sends: 'x' },
    ],
  } }).live;
  assert.equal(live.inflightRequests, 3);
  assert.equal(live.inflightAccounts, 2);
  assert.equal(live.inflightCredentials, 3);
  assert.equal(live.maxPerAccount, 2);
  assert.deepEqual(plain(live.series.map((p) => p.minute)), [1800000000000, 1800000060000, 1800000120000]);
  assert.deepEqual(plain(live.series[2]), { minute: 1800000120000, requests: 0, sends: 0, errors: 0 });
  assert.deepEqual(plain(wtl.liveTotals(live)), { requests: 3, sends: 4, errors: 1 });

  const cards = plain(wtl.liveCards(live));
  assert.deepEqual(cards.map((c) => c.key), ['inflight_requests', 'inflight_accounts', 'rpm_requests', 'rpm_sends', 'rpm_errors']);
  assert.equal(cards[1].sub, '凭据 3 · 每号上限 2');
  assert.equal(cards[4].tone, 'bad');
  const idle = plain(wtl.liveCards(wtl.normalizeLive({ max_concurrency_per_account: 1, series: [] })));
  assert.equal(idle[0].tone, 'muted');
  assert.equal(idle[4].tone, '');
  assert.deepEqual(plain(wtl.liveCards(null)), []);

  const tip = wtl.liveTip({ minute: new Date(2026, 11, 9, 8, 5).getTime(), requests: 1200, sends: 3, errors: 0 });
  assert.equal(tip, '08:05\n请求 1,200 · 上游发送 3 · 失败 0');
});

test('accountCategory reads the cause from status_message before last_error', () => {
  const invalidated = '{"error":{"message":"Encountered invalidated oauth token for user, failing request","type":"authentication_error","code":"auth_unavailable"}}';
  const cases = [
    [{ status: 'active' }, 'ok'],
    [{ status: 'error', disabled: true, last_error: { http_status: 401 } }, 'disabled'],
    [{ status: 'error', status_message: invalidated, last_error: { http_status: 401 } }, 'relogin'],
    // refresh later failed with a 429 and no HTTP status: still a dead token
    [{ status: 'error', status_message: invalidated, last_error: { http_status: 0, message: 'token refresh failed with status 429' } }, 'relogin'],
    [{ status: 'error', status_message: 'web image credential was rejected (token_revoked)', last_error: { http_status: 0 } }, 'relogin'],
    [{ status: 'error', status_message: 'unauthorized', last_error: { code: 'unauthorized', http_status: 401 } }, 'relogin'],
    [{ status: 'error', status_message: 'credential invalidated: 3 consecutive 401 responses, re-login required' }, 'relogin'],
    [{ status: 'error', status_message: '{"error":{"type":"usage_limit_reached","message":"limit"}}', last_error: { http_status: 429 } }, 'limited'],
    [{ status: 'error', status_message: 'web image upstream rate limit reached', last_error: { http_status: 429 } }, 'limited'],
    [{ status: 'error', status_message: 'web image conversation prepare token missing', last_error: { http_status: 502 } }, 'upstream'],
    [{ status: 'error', status_message: 'something odd', last_error: { http_status: 401 } }, 'relogin'],
    [{ status: 'error', status_message: '' }, 'upstream'],
    [{ status: 'refreshing' }, 'other'],
    [{}, 'other'],
  ];
  for (const [entry, want] of cases) assert.equal(logic.accountCategory(entry), want, JSON.stringify(entry));
});

test('statusSummary counts every category and groups error labels under them', () => {
  const invalidated = '{"error":{"message":"Encountered invalidated oauth token for user, failing request","type":"authentication_error","code":"auth_unavailable"}}';
  const summary = plain(logic.statusSummary([
    { status: 'active' }, { status: 'active' },
    { status: 'error', status_message: invalidated, last_error: { http_status: 401 } },
    { status: 'error', status_message: invalidated, last_error: { http_status: 0 } },
    { status: 'error', status_message: 'web image credential was rejected (token_revoked)' },
    { status: 'error', status_message: '{"error":{"type":"usage_limit_reached"}}', last_error: { http_status: 429 } },
  ]));
  assert.equal(summary.total, 6);
  const counts = Object.fromEntries(summary.categories.map((c) => [c.key, c.count]));
  assert.deepEqual(counts, { ok: 2, relogin: 3, limited: 1, upstream: 0, disabled: 0, other: 0 });
  assert.deepEqual(summary.errors, [
    { category: 'relogin', text: 'auth_unavailable', count: 2 },
    { category: 'relogin', text: 'web image credential was rejected (token_revoked)', count: 1 },
    { category: 'limited', text: 'usage_limit_reached', count: 1 },
  ].map((e) => e));
});

test('filterAccounts filters by status category', () => {
  const rows = logic.filterAccounts([
    { name: 'a', status: 'active' },
    { name: 'b', status: 'error', status_message: 'web image credential was rejected (token_revoked)' },
  ], { category: 'relogin' });
  assert.deepEqual(Array.from(rows, (row) => row.name), ['b']);
});
