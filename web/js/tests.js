import { h, mount, modal, menu, toast, confirmDialog, select, kvEditor, numField, checkField, segmented, copyText, debounce, fmtMs, fmtNum, fmtTime, prettyMaybeJson, readFileText, storageGet, storageSet } from './dom.js';
import { api } from './api.js';
import { askProduction } from './saving.js';
import { saveOrAsk } from './saving.js';
import { state, on, emit, has, canEdit, activeEnvId, findCollection, saveRequest } from './state.js';
import { revisionsDialog } from './admin.js';
import { smppInfo } from './smpp.js';

const tv = { root: null, tab: storageGet('apistorm.testsTab', 'results'), suites: [], targets: [], active: [], results: [], current: null, cell: null, filter: 'all' };
const attempt = async (fn) => { try { return await fn(); } catch (e) { toast(e.message, 'error', 7000); return null; } };

/* ------------------------------------------------------------------- data */

export async function loadLists() {
  const [suites, targets, tests] = await Promise.all([api.get('/api/suites'), api.get('/api/targets'), api.get('/api/tests')]);
  Object.assign(tv, { suites, targets, active: tests.active, results: tests.tests });
}
export const knownTargets = () => tv.targets;
export const refreshTests = () => attempt(async () => { await loadLists(); render(); });

const reloadCurrent = debounce(async () => {
  const id = tv.current?.id;
  if (!id) return;
  const r = await attempt(() => api.get(`/api/tests/${id}`));
  if (r && tv.current?.id === id) { tv.current = r; renderMain(); }
}, 300);

export function onTestEvent(type, p) {
  if (p.id && p.id === tv.opening) tv.missed = true; // arrived while the result is being loaded
  if (type === 'test-step') {
    const c = tv.current;
    if (c?.id !== p.id || c.steps.some((s) => s.n === p.step.n)) return;
    const old = findCollection(c.collectionId)?.requests.find((r) => r.id === p.step.requestId);
    c.steps.push({ ...p.step, url: p.step.url || old?.url || '' });
    p.step.cells.forEach((x, i) => { const t = c.targets[i]; if (x.verdict === 'pass') t.passed++; else if (x.verdict === 'fail') t.failed++; else t.skipped++; });
    if (state.view === 'tests') renderMain();
    return;
  }
  if (type === 'test-finished') {
    if (tv.current?.id !== p.id || state.view !== 'tests') toast(`Test "${p.name}" ${p.status}`, p.status === 'passed' ? 'ok' : 'warn', 5000);
    if (tv.current?.id === p.id) reloadCurrent();
  }
  if (state.view === 'tests') refreshTests();
}

/** Starts a test. Production targets are confirmed first. */
export async function startTest(body) {
  const out = await attempt(() => askProduction((confirmed) => api.post('/api/tests/run', { ...body, confirmed }), ({ requests, changing }, names) =>
    h('span', 'This sends ', h('b', `${fmtNum(requests)} request${requests === 1 ? '' : 's'}`), ' to ', names, ', which is marked as production.', changing ? ` ${fmtNum(changing)} of them can change data or send real messages.` : ' They only read data.')));
  if (!out) return null;
  await showTest(out.id);
  return out;
}

export async function showTest(id) {
  tv.cell = null;
  Object.assign(tv, { opening: id, missed: false, tab: 'results' });
  const r = await attempt(() => api.get(`/api/tests/${id}`));
  if (tv.opening !== id) return; // another one was opened meanwhile
  Object.assign(tv, { current: r, opening: null });
  emit('show-view', 'tests');
  if (tv.missed) reloadCurrent();
}

/* ----------------------------------------------------------------- layout */

export function initTests(root) {
  tv.root = root;
  tv.side = h('aside.sidebar', { 'aria-label': 'Tests' });
  tv.main = h('div.tests-main');
  mount(root, h('div.ws', tv.side, tv.main));
  on('workspace', () => { if (state.view === 'tests') render(); });
  on('tests:show', (id) => { emit('show-view', 'tests'); showTest(id); });
  refreshTests();
}

function render() { renderSide(); renderMain(); }

function renderSide() {
  const tab = (id, label) => h(`button.sb-tab${tv.tab === id ? '.on' : ''}`, { type: 'button', role: 'tab', 'aria-selected': String(tv.tab === id), onclick: () => { tv.tab = id; storageSet('apistorm.testsTab', id); render(); } }, label);
  const list = h('div.sb-list');
  const actions = h('div.sb-actions');
  if (tv.tab === 'results') {
    if (canEdit()) actions.append(h('button.btn.btn-sm', { type: 'button', onclick: async () => {
      if (await confirmDialog('Delete all results? Results marked as "keep" stay.', { danger: true, okLabel: 'Delete' })) { await attempt(() => api.del('/api/tests')); tv.current = null; refreshTests(); }
    } }, 'Clear results'));
    for (const r of [...tv.active, ...tv.results]) list.append(resultRow(r));
    if (!list.firstChild) list.append(h('div.empty', h('p', 'No results yet.'), h('p.muted', 'Open a request and choose "Compare", or create a test.')));
  } else if (tv.tab === 'suites') {
    if (canEdit()) actions.append(h('button.btn.btn-sm', { type: 'button', onclick: () => editSuite() }, '+ Test'));
    for (const s of tv.suites) list.append(h('div.tree-row', { tabindex: 0, onclick: () => editSuite(s) }, h('span.tree-name', s.name), h('span.count', { title: 'Targets' }, s.targetIds?.length || 1),
      canEdit() ? h('button.icon-btn', { type: 'button', title: `Run ${s.name}`, 'aria-label': `Run ${s.name}`, onclick: (e) => { e.stopPropagation(); startTest({ suiteId: s.id }); } }, '▶') : null));
    if (!tv.suites.length) list.append(h('div.empty', h('p', 'No tests yet.'), h('p.muted', 'A test sends the requests of a collection to one or several hosts, checks the replies and compares them.')));
  } else {
    if (canEdit()) actions.append(h('button.btn.btn-sm', { type: 'button', onclick: () => editTarget() }, '+ Target'));
    const groups = Map.groupBy(tv.targets, (t) => t.group || '');
    for (const [g, l] of [...groups].sort(([a], [b]) => a.localeCompare(b))) {
      if (g) list.append(h('div.tree-day', g));
      for (const t of l) list.append(h('div.tree-row', { tabindex: 0, title: t.url, onclick: () => editTarget(t) }, h('span.swatch', { style: t.color ? { background: t.color } : {} }), h('span.tree-name', t.name), t.production ? h('span.badge.bad', 'production') : null));
    }
    if (!tv.targets.length) list.append(h('div.empty', h('p', 'No targets yet.'), h('p.muted', 'A target is one host, version or variation of your application, with its own address and credentials.')));
  }
  mount(tv.side, h('div.sb-tabs', { role: 'tablist' }, tab('results', 'Results'), tab('suites', 'Tests'), tab('targets', 'Targets')), h('div.sb-tools', actions), list);
}

function resultRow(r) {
  const failed = r.targets.reduce((a, t) => a + t.failed, 0);
  return h(`div.tree-row${tv.current?.id === r.id ? '.on' : ''}`, { tabindex: 0, title: `${r.name}\n${fmtTime(r.startedAt)}${r.by ? `, ${r.by}` : ''}`, onclick: () => showTest(r.id), onkeydown: (e) => { if (e.key === 'Enter') showTest(r.id); } },
    h(`span.verdict.${r.status}`, r.status === 'passed' ? '✔' : r.status === 'running' ? '●' : r.status === 'stopped' ? '■' : '✖'),
    h('span.tree-name', r.name, h('span.muted.small', ` ${fmtTime(r.startedAt)}`)), r.keep ? h('span', { title: 'Kept: cleanup does not delete it' }, '📌') : null, failed ? h('span.badge.bad', failed) : null);
}

/* ----------------------------------------------------------------- result */

const failedStep = (s) => s.cells.some((c) => c.verdict === 'fail');

function renderMain() {
  const r = tv.current;
  if (!r) { mount(tv.main, h('div.resp-empty', h('p.muted', 'Select a result, or start a test.'))); return; }
  const live = r.status === 'running';
  const steps = tv.filter === 'failed' ? r.steps.filter(failedStep) : r.steps;
  const scroll = tv.main.querySelector('.grid-wrap')?.scrollTop || 0;
  const kept = tv.results.find((x) => x.id === r.id)?.keep;
  const picked = tv.cell && r.steps.find((s) => s.n === tv.cell.n);
  mount(tv.main,
    h('div.resp-status',
      h(`span.status-pill.${r.status === 'passed' ? 'st-2' : live ? '' : 'st-err'}`, live ? `${r.steps.length}${r.total ? ` of ${r.total}` : ''} running…` : r.status), h('strong', r.name),
      h('span.muted', `${fmtTime(r.startedAt)}${r.by ? ` · ${r.by}` : ''}${r.durationMs ? ` · ${fmtMs(r.durationMs)}` : ''}${r.golden ? ' · compared with saved replies' : ''}`), h('span.spacer'),
      segmented([['all', 'All'], ['failed', 'Failed only']], tv.filter, (v) => { tv.filter = v; renderMain(); }, { label: 'Filter' }),
      live ? (canEdit() ? h('button.btn.btn-sm.btn-danger', { type: 'button', onclick: () => attempt(() => api.post(`/api/tests/${r.id}/stop`)) }, 'Stop') : null)
        : [r.suiteId && canEdit() ? h('button.btn.btn-sm', { type: 'button', onclick: () => startTest({ suiteId: r.suiteId }) }, 'Run again') : null,
          h('button.btn.btn-sm', { type: 'button', onclick: (e) => menu(e.currentTarget, [
            { label: 'Report (HTML)', icon: '⇩', onClick: () => location.assign(`/api/tests/${r.id}/export?format=html`) },
            { label: 'JUnit (XML) for CI', icon: '⇩', onClick: () => location.assign(`/api/tests/${r.id}/export?format=junit`) },
            { label: 'Everything (JSON)', icon: '⇩', onClick: () => location.assign(`/api/tests/${r.id}/export?format=json`) },
            canEdit() && { sep: true },
            ...(canEdit() ? r.targets.map((t, i) => ({ label: `Save replies of ${t.name} as expected`, icon: '★', onClick: () => saveExpected(r, i) })) : []),
            canEdit() && { sep: true },
            canEdit() && { label: kept ? 'Allow cleanup' : 'Keep (never clean up)', icon: '📌', onClick: async () => { await attempt(() => api.post(`/api/tests/${r.id}/keep`, { keep: !kept })); refreshTests(); } },
            canEdit() && { label: 'Delete', icon: '🗑', danger: true, onClick: async () => { await attempt(() => api.del(`/api/tests/${r.id}`)); tv.current = null; refreshTests(); } },
          ]) }, 'Export ▾')]),
    h('div.tests-split',
      h('div.grid-wrap', h('table.table.grid', h('thead', h('tr', h('th', 'Request'), r.targets.map((t, i) => h('th', h('span.swatch', { style: t.color ? { background: t.color } : {} }), t.name, i === r.baseline && !r.golden ? h('span.badge', 'baseline') : null, t.production ? h('span.badge.bad', 'production') : null,
        h('div.muted.small', `${t.passed} passed, ${t.failed} failed`))))),
      h('tbody', steps.map((s) => h('tr', h('td', s.folder && !state.collections.some((x) => x.requests.some((q) => q.id === s.requestId)) ? h('span.muted', `${s.folder}: `) : null, h('b', s.name), s.row ? h('span.badge', `row ${s.row}`) : null, s.phase !== 'test' ? h('span.badge', s.phase) : null, h('div.muted.small.mono', `${s.method} ${s.url}`)),
        s.cells.map((c, i) => h(`td.cell.${c.verdict}${tv.cell?.n === s.n && tv.cell.i === i ? '.on' : ''}`, { tabindex: 0, role: 'button', 'aria-label': `${s.name} on ${r.targets[i].name}: ${c.verdict}`, onclick: () => pick(s, i), onkeydown: (e) => { if (e.key === 'Enter') pick(s, i); } },
          h('span', c.verdict === 'pass' ? '✔ ' : c.verdict === 'fail' ? '✖ ' : '– '), c.status || (c.verdict === 'skipped' ? 'skipped' : 'error'), c.diff?.count ? h('span.badge.bad', `${c.diff.count} different`) : null, c.delivery?.report ? h(`span.badge.${c.delivery.report.status === 'DELIVRD' ? 'ok' : 'bad'}`, c.delivery.report.status) : null, c.delivery?.arrival ? h('span.badge', { title: 'Reached the message centre' }, `${c.delivery.arrival.parts} × ${c.delivery.arrival.encoding}`) : null, h('div.muted.small', fmtMs(c.timeMs)))))))),
      r.coverage ? coverageView(r.coverage) : null),
      picked && !live ? h('div.cell-detail', detail(r, picked, tv.cell.i)) : live && tv.cell ? h('div.cell-detail', h('p.muted', 'Details are available when the test has finished.')) : null));
  const g = tv.main.querySelector('.grid-wrap');
  if (g) g.scrollTop = scroll;
}

function pick(s, i) { tv.cell = tv.cell?.n === s.n && tv.cell.i === i ? null : { n: s.n, i }; renderMain(); }

async function saveExpected(r, target, steps) {
  const out = await attempt(() => api.post('/api/golden', { testId: r.id, target, steps }));
  if (out) toast(`${out.saved} replies saved as expected${out.skipped ? `, ${out.skipped} without a complete reply skipped` : ''}`, 'ok', 5000);
}

const show = (v) => (v === undefined || v === null ? h('span.muted', 'nothing') : typeof v === 'object' ? JSON.stringify(v) : JSON.stringify(v));

function detail(r, s, i) {
  const c = s.cells[i];
  const t = r.targets[i];
  const base = r.baseline >= 0 && r.baseline !== i ? s.cells[r.baseline] : null;
  const req = state.collections.flatMap((x) => x.requests.map((q) => [x, q])).find(([, q]) => q.id === s.requestId);
  const rule = (kind, path) => attempt(async () => {
    const [col, q] = req;
    const compare = structuredClone(q.compare || {});
    const rules = (compare.rules ||= {});
    rules[kind] = [...new Set([...(rules[kind] || []), path.replace(/\[\d+\]/g, '[*]')])];
    const was = q.rev;
    const out = await saveRequest(col.id, { ...q, compare });
    if (!out || out.theirs) return;
    emit('request-rules', { request: out.request, was });
    toast(`Rule saved with "${q.name}". It applies from the next run on.`, 'ok', 5000);
  });
  const bad = (c.checks || []).filter((k) => !k.pass && !k.skipped);
  return [
    h('div.row-gap', h('h3', `${s.name} on ${t.name}`), h('span.spacer'),
      h('button.btn.btn-sm', { type: 'button', onclick: () => attempt(async () => copyText((await api.get(`/api/tests/${r.id}/bug?step=${s.n}&target=${i}`)).markdown, 'Bug report copied (credentials are hidden)')) }, 'Copy as bug report'),
      canEdit() && s.phase === 'test' ? h('button.btn.btn-sm', { type: 'button', onclick: () => saveExpected(r, i, [s.n]) }, 'Save as expected') : null,
      req ? h('button.btn.btn-sm', { type: 'button', onclick: () => emit('open-saved', { request: req[1], collectionId: req[0].id }) }, 'Open request') : null,
      h('button.icon-btn', { type: 'button', 'aria-label': 'Close details', onclick: () => { tv.cell = null; renderMain(); } }, '✕')),
    c.error ? h('div.error-box', h('p.mono', c.error)) : null,
    c.diff?.differences?.length ? h('div', h('h4', `Differences to ${r.golden ? 'the saved reply' : r.targets[r.baseline]?.name}`), h('table.table', h('thead', h('tr', ['Field', 'Expected', 'Got', ''].map((x) => h('th', x)))), h('tbody', c.diff.differences.map((d) => h(`tr${d.allowed ? '.allowed' : ''}`,
      h('td.mono', d.path, d.kind !== 'value' ? h('span.badge', d.kind) : null), h('td.mono', show(d.want)), h('td.mono', show(d.got)),
      h('td.num', d.allowed ? h('span.muted', d.allowed) : req && canEdit() && d.path.startsWith('$') ? [h('button.btn.btn-sm', { type: 'button', title: 'Never report this field again', onclick: () => rule('ignore', d.path) }, 'Ignore'), ' ', d.kind === 'value' ? h('button.btn.btn-sm', { type: 'button', title: 'The value may differ, the type may not', onclick: () => rule('typeOnly', d.path) }, 'Type only') : null] : null)))))) : c.diff ? h('p.ok', '✔ No differences') : null,
    s.noise ? h('p.muted.small', 'These fields changed between two calls to the baseline, so their values are not compared: ', h('code', [...(s.noise.typeOnly || []), ...(s.noise.ignore || [])].join('  '))) : null,
    deliveryView(c.delivery),
    c.contract?.length ? h('div', h('h4', 'Does not match the API description'), h('ul', c.contract.map((x) => h('li.mono.bad', x)))) : null,
    bad.length ? h('div', h('h4', 'Failed checks'), h('ul', bad.map((k) => h('li.bad', k.name, k.error ? ` (${k.error})` : k.actual !== undefined || k.expected ? ` (${[k.expected ? `expected: ${k.expected}` : '', k.actual !== undefined ? `got: ${JSON.stringify(k.actual)}` : ''].filter(Boolean).join(', ')})` : '')))) : null,
    h('h4', base ? `Replies: ${r.targets[r.baseline].name} (left), ${t.name} (right)` : 'Reply'),
    c.cut ? h('p.muted', 'The reply was too large to keep completely.') : null,
    base ? sideBySide(base, c) : h('pre.code', c.encoding ? `(binary, ${c.size} bytes)` : prettyMaybeJson(c.body || '').pretty),
    c.sent ? h('details', h('summary', 'Sent request'), h('pre.code', `${c.sent.method} ${c.sent.url}\n${(c.sent.headers || []).map(([k, v]) => `${k}: ${v}`).join('\n')}${c.sent.body ? `\n\n${c.sent.body}` : ''}`)) : null,
  ];
}

/** The way of a message after the API accepted it. */
function deliveryView(d) {
  if (!d) return null;
  const { arrival: a, report: r } = d;
  return h('div', h('h4', 'Way of the message'),
    d.problems?.length ? h('ul', d.problems.map((x) => h('li.bad', x))) : null,
    h('table.table', h('tbody',
      a ? h('tr', h('td', 'Message centre'), h('td', `after ${fmtMs(a.tookMs)}`), h('td', { dir: 'auto' }, h('div', `${a.from} → ${a.to}${a.systemId ? ` (account ${a.systemId})` : ''}`), h('div.msg-text', a.text), h('div.muted.small', `${a.parts} × ${a.encoding}${a.state ? `, report ${a.state}` : ''}`))) : null,
      r ? h('tr', h('td', 'Delivery report'), h('td', `after ${fmtMs(r.tookMs)}`), h('td', h(`span.badge.${r.status === 'DELIVRD' ? 'ok' : 'bad'}`, r.status || 'no status'), r.body ? h('details', h('summary.small', 'Contents'), h('pre.code.small', prettyMaybeJson(r.body).pretty)) : null)) : null)));
}

/** What a test checks after the reply of the API. */
function deliveryEditor(d) {
  const x = d.delivery = { report: false, timeoutMs: 30000, expect: '', ignore: 'ACCEPTED, ACCEPTD, QUEUED, SUBMITTED, SENT, ENROUTE, PENDING', compare: true, centreId: '', number: 'to', text: 'text', sender: 'from', ...(d.delivery?.timeoutMs ? d.delivery : {}) };
  const el = h('div');
  const text = (label, k, ph, hint) => h('label.field', h('span', label), h('input.input.mono', { value: x[k] || '', placeholder: ph, oninput: (e) => { x[k] = e.target.value.trim(); } }), hint ? h('span.muted.small', hint) : null);
  const draw = (centres) => mount(el,
    checkField('Wait for the delivery report (callback)', x.report, (v) => { x.report = v; draw(centres); }, 'The request must contain {{$callbackUrl}} or have a callback rule.'),
    has('smpp') ? h('label.field', h('span', 'The message must arrive at this simulated message centre'), select([['', 'Do not check'], ...centres.map((c) => [c.id, `${c.name} (:${c.port})`]), ...(x.centreId && !centres.some((c) => c.id === x.centreId) ? [[x.centreId, '(deleted)']] : [])], x.centreId, (v) => { x.centreId = v; draw(centres); }), h('span.muted.small', 'Your application must be connected to it over SMPP. Text, number of parts, encoding and sender are checked.')) : null,
    x.report || x.centreId ? h('div.form-grid.top', numField('Wait at most', x.timeoutMs, (v) => { x.timeoutMs = v || 0; }, { min: 100, step: 1000, suffix: 'ms' }),
      x.report ? [text('Correct results', 'expect', 'DELIVRD', 'Separated by commas. Empty accepts every result.'), text('On the way', 'ignore', '', 'After these, wait for the next callback.')] : null,
      x.centreId ? [text('Number in the request', 'number', 'to', 'A field or path, e.g. message.recipient'), text('Text in the request', 'text', 'text'), text('Sender in the request', 'sender', 'from')] : null) : null,
    x.report || x.centreId ? checkField('Every target must have the same outcome as the baseline', x.compare, (v) => { x.compare = v; }) : null);
  draw([]);
  if (has('smpp')) smppInfo().then((i) => draw(i.centres)).catch(() => {});
  return el;
}

function sideBySide(a, b) {
  const [x, y] = [a, b].map((c) => (c.encoding ? ['(binary)'] : prettyMaybeJson(c.body || '').pretty.split('\n')));
  const table = h('div.sbs');
  for (const [l, r] of alignLines(x, y)) {
    const k = l === undefined ? 'add' : r === undefined ? 'del' : l !== r ? 'chg' : '';
    table.append(h(`pre${k ? `.${k}` : ''}`, l ?? ''), h(`pre${k ? `.${k}` : ''}`, r ?? ''));
  }
  return table;
}

/** Pairs equal lines (longest common subsequence); lines without a partner stand opposite each other. */
export function alignLines(a, b) {
  const out = [];
  const gap = (i, ie, j, je) => { while (i < ie || j < je) out.push([i < ie ? a[i++] : undefined, j < je ? b[j++] : undefined]); };
  let s = 0;
  while (s < a.length && s < b.length && a[s] === b[s]) out.push([a[s], b[s++]]);
  let ea = a.length, eb = b.length;
  while (ea > s && eb > s && a[ea - 1] === b[eb - 1]) { ea--; eb--; }
  const n = ea - s, m = eb - s;
  if (n * m > 4e6) gap(s, ea, s, eb);
  else {
    const w = m + 1, t = new Uint32Array((n + 1) * w);
    for (let i = n - 1; i >= 0; i--) for (let j = m - 1; j >= 0; j--) t[i * w + j] = a[s + i] === b[s + j] ? t[(i + 1) * w + j + 1] + 1 : Math.max(t[(i + 1) * w + j], t[i * w + j + 1]);
    let i = 0, j = 0, gi = 0, gj = 0;
    while (i < n && j < m) {
      if (a[s + i] === b[s + j]) { gap(s + gi, s + i, s + gj, s + j); out.push([a[s + i], b[s + j]]); gi = ++i; gj = ++j; } else if (t[(i + 1) * w + j] >= t[i * w + j + 1]) i++; else j++;
    }
    gap(s + gi, ea, s + gj, eb);
  }
  for (let k = 0; k < a.length - ea; k++) out.push([a[ea + k], b[eb + k]]);
  return out;
}

function coverageView(c) {
  return h('details.coverage', h('summary', `API description: ${c.covered} of ${c.total} operations tested`),
    h('table.table', h('tbody', c.operations.map((o) => h('tr', h('td.mono', `${o.method} ${o.path}`), h('td', o.tested.map((x) => h('span.badge.ok', x)), o.untested.map((x) => h('span.badge', { title: 'Not seen in this test' }, x))), h('td.num', o.calls ? `${o.calls} calls` : h('span.muted', 'not tested')))))));
}

/* ---------------------------------------------------------------- targets */

const COLORS = ['#3987e5', '#d95926', '#199e70', '#c98500', '#d55181', '#0ca30c', '#9085e9', '#e66767']; // the chart colours
function editTarget(t) {
  const d = structuredClone(t || { name: '', group: '', url: '', environmentId: '', variables: [], headers: [], production: false, insecure: false, color: COLORS[tv.targets.length % COLORS.length] });
  d.variables ||= []; d.headers ||= [];
  const text = (label, k, ph, hint) => h('label.field', h('span', label), h('input.input', { value: d[k] || '', placeholder: ph, oninput: (e) => { d[k] = e.target.value; } }), hint ? h('span.muted.small', hint) : null);
  modal({
    title: t ? `Target: ${t.name}` : 'New target', wide: true,
    body: h('div',
      h('div.form-grid', text('Name', 'name', 'e.g. QA v2.4'), text('Group (optional)', 'group', 'e.g. EU, v2, Reseller build'), h('label.field', h('span', 'Colour'), h('input.input', { type: 'color', value: d.color || '#3987e5', oninput: (e) => { d.color = e.target.value; } }))),
      text('Address', 'url', 'https://qa2.example.com/api', 'Replaces the leading {{variable}} or https://host of every request. Leave it empty if the environment below contains the address.'),
      h('label.field', h('span', 'Environment with the credentials of this target'), select([['', 'Use the selected environment'], ...state.environments.map((e) => [e.id, e.name])], d.environmentId || '', (v) => { d.environmentId = v; })),
      h('h3', 'Variables only for this target'), kvEditor(d.variables, null, { keyPh: 'Variable', valPh: 'Value', secrets: true }),
      h('h3', 'Extra headers'), kvEditor(d.headers, null, { keyPh: 'Header', valPh: 'Value' }),
      has('smpp') ? text('SMPP system id of this target (optional)', 'systemId', '', 'When several versions send to the same simulated message centre, this tells their messages apart.') : null,
      checkField('This is production: ask before every run', d.production, (v) => { d.production = v; }), checkField('Skip TLS certificate verification', d.insecure, (v) => { d.insecure = v; })),
    actions: !canEdit() ? [{ label: 'Close' }] : [t ? { label: 'Delete', danger: true, onClick: async () => { if (!(await confirmDialog(`Delete the target "${t.name}"?`, { danger: true, okLabel: 'Delete' }))) return false; await api.del(`/api/targets/${t.id}`); refreshTests(); } } : null, { label: 'Cancel' }, { label: 'Save', primary: true, onClick: async () => {
      d.variables = d.variables.filter((v) => v.key); d.headers = d.headers.filter((v) => v.key);
      const out = t ? await saveOrAsk(d.name, d, (x) => api.put(`/api/targets/${t.id}`, x)) : await api.post('/api/targets', d);
      if (!out) return false;
      refreshTests();
    } }].filter(Boolean),
  });
}

/** Checkboxes for the targets and, when comparing, the choice of the baseline. */
export function targetPicker(d, changed) {
  const el = h('div');
  const draw = () => {
    if (!tv.targets.length) { mount(el, h('p.muted', 'No targets yet, so the selected environment is used. '), h('button.link', { type: 'button', onclick: () => { editTarget(); } }, 'Create a target')); return; }
    const compare = d.compare === 'baseline';
    if (compare && !d.targetIds.includes(d.baselineId)) d.baselineId = d.targetIds[0] || '';
    mount(el, h('table.table', h('tbody', tv.targets.map((t) => h('tr',
      h('td', h('label.check', h('input', { type: 'checkbox', checked: d.targetIds.includes(t.id), onchange: (e) => { d.targetIds = e.target.checked ? tv.targets.map((x) => x.id).filter((x) => x === t.id || d.targetIds.includes(x)) : d.targetIds.filter((x) => x !== t.id); draw(); changed?.(); } }), h('span', t.name))),
      h('td.muted', t.group), h('td', t.production ? h('span.badge.bad', 'production') : null),
      h('td', compare && d.targetIds.includes(t.id) ? h('label.check', h('input', { type: 'radio', name: 'baseline', checked: d.baselineId === t.id, onchange: () => { d.baselineId = t.id; } }), h('span', 'baseline')) : null))))));
  };
  draw();
  el.redraw = draw;
  return el;
}

const listArea = (label, list, set, ph, hint) => h('label.field', h('span', label), h('textarea.input.mono', { rows: 2, placeholder: ph, value: (list || []).join('\n'), oninput: (e) => set(e.target.value.split('\n').map((x) => x.trim()).filter(Boolean)) }), hint ? h('span.muted.small', hint) : null);

export function rulesEditor(rules, changed) {
  const set = (k) => (v) => { if (Array.isArray(v) ? v.length : v) rules[k] = v; else delete rules[k]; changed?.(); };
  const tol = (rules.tolerance || []).map((t) => `${t.path} ${t.pct ? `${t.pct}%` : t.abs || 0}`);
  const uno = (rules.unordered || []).map((u) => `${u.path}${u.key ? ` ${u.key}` : ''}`);
  return h('div.rules',
    h('p.muted.small', 'One per line. A name like ', h('code', 'messageId'), ' applies everywhere, a path like ', h('code', '$.data[*].id'), ' only there.'),
    h('div.two-col',
      listArea('Ignore these fields', rules.ignore, set('ignore'), 'timestamp\n$.meta.requestId'),
      listArea('Compare only the type', rules.typeOnly, set('typeOnly'), 'messageId'),
      listArea('Numbers may differ by', tol, (l) => set('tolerance')(l.map((x) => { const [, path, n, p] = /^(.*?)\s+([\d.]+)(%?)$/.exec(x) || [null, x, '0', '']; return p ? { path, pct: Number(n) } : { path, abs: Number(n) }; })), '$.cost 0.01\n$.balance 5%'),
      listArea('Lists in any order', uno, (l) => set('unordered')(l.map((x) => { const [path, key] = x.split(/\s+/); return key ? { path, key } : { path }; })), '$.messages id', 'The optional second word is the field that identifies an item.'),
      listArea('Compare these response headers', rules.headers, set('headers'), 'Content-Type'),
      listArea('Hide in plain text (regular expressions)', rules.mask, set('mask'), 'id:\\s*\\d+')),
    h('div.form-grid', checkField('Ignore upper and lower case', rules.ignoreCase, set('ignoreCase')), checkField('Do not compare the status', rules.skipStatus, set('skipStatus')),
      numField('Fail when slower by more than', rules.maxSlowerPct || '', set('maxSlowerPct'), { suffix: '%', hint: 'Empty: the time is not compared' }), numField('but only above', rules.maxSlowerMs || '', set('maxSlowerMs'), { suffix: 'ms' })));
}

const NOISE = [['safe', 'Only for GET requests (sends nothing twice that changes data)'], ['all', 'For every request (messages are sent twice to the baseline!)'], ['off', 'Off']];
const noiseField = (d) => h('label.field', h('span', 'Find fields that change by themselves by calling the baseline twice'), select(NOISE, d.noise || 'safe', (v) => { d.noise = v; }));

/** The Compare button of a request. */
export async function compareDialog(tab, { rulesChanged } = {}) {
  await attempt(loadLists);
  const saved = storageGet('apistorm.compare', { targetIds: [], baselineId: '', noise: 'safe' });
  const d = { compare: 'baseline', ...saved, targetIds: saved.targetIds.filter((id) => tv.targets.some((t) => t.id === id)) };
  const r = tab.request;
  r.compare ||= {}; r.compare.rules ||= {};
  modal({
    title: `Compare: ${r.name}`, wide: true,
    body: h('div', h('p', 'Sends this request to several hosts at the same time and compares the replies. Generated values such as {{$uuid}} are the same for all of them.'),
      targetPicker(d), h('button.btn.btn-sm', { type: 'button', onclick: () => editTarget() }, '+ Target'), noiseField(d),
      h('details', { open: Object.keys(r.compare.rules).length > 0 }, h('summary', 'Expected differences (saved with the request)'), rulesEditor(r.compare.rules, rulesChanged))),
    actions: [{ label: 'Cancel' }, { label: 'Compare', primary: true, onClick: async () => {
      if (d.targetIds.length < 2) { toast('Choose at least two targets', 'warn'); return false; }
      storageSet('apistorm.compare', { targetIds: d.targetIds, baselineId: d.baselineId, noise: d.noise });
      return !!(await startTest({ ...d, request: r, collectionId: tab.collectionId, environmentId: activeEnvId(), name: r.name }));
    } }],
  });
}

/* ----------------------------------------------------------------- suites */

/** Reads CSV with quotes; the first line contains the names. */
export function parseCsv(text) {
  const rows = [[]];
  let v = '', quoted = false;
  const t = text.replace(/^\ufeff/, '').replace(/\r\n?/g, '\n');
  const sep = [',', ';', '\t'].map((s) => [s, t.split('\n')[0].split(s).length]).sort((a, b) => b[1] - a[1])[0][0];
  for (let i = 0; i < t.length; i++) {
    const c = t[i];
    if (quoted) { if (c !== '"') v += c; else if (t[i + 1] === '"') { v += '"'; i++; } else quoted = false; } else if (c === '"' && v === '') quoted = true;
    else if (c === sep) { rows.at(-1).push(v); v = ''; } else if (c === '\n') { rows.at(-1).push(v); v = ''; rows.push([]); } else v += c;
  }
  rows.at(-1).push(v);
  const [head, ...rest] = rows.filter((r) => r.length > 1 || r[0] !== '');
  return head ? rest.map((r) => Object.fromEntries(head.map((k, i) => [k.trim(), r[i] ?? '']))) : [];
}

function editSuite(s) {
  const d = structuredClone(s || { name: '', collectionId: state.collections[0]?.id || '', setup: [], requests: [], cleanup: [], environmentId: activeEnvId() || '', targetIds: [], compare: '', baselineId: '', noise: 'safe', rules: {}, rows: [], stopOnFail: false, delayMs: 0, contract: false });
  for (const k of ['setup', 'requests', 'cleanup', 'targetIds', 'rows']) d[k] ||= [];
  d.rules ||= {};
  let rowsText = null;
  const phaseOf = (id) => (d.setup.includes(id) ? 'setup' : d.cleanup.includes(id) ? 'cleanup' : !d.requests.length || d.requests.includes(id) ? 'test' : 'skip');
  const save = async () => {
    if (rowsText !== null) d.rows = parseCsv(rowsText);
    if (d.targetIds.length < 2 && d.compare === 'baseline') { toast('Choose at least two targets to compare', 'warn'); return null; }
    const out = s ? (await saveOrAsk(d.name, d, (x) => api.put(`/api/suites/${s.id}`, x)))?.doc : await api.post('/api/suites', d);
    if (out) refreshTests();
    return out;
  };
  modal({
    title: s ? `Test: ${s.name}` : 'New test', wide: true,
    body: (el) => {
      const reqs = h('div'), spec = h('div'), picker = targetPicker(d);
      const drawReqs = () => {
        const c = findCollection(d.collectionId);
        const phases = new Map((c?.requests || []).filter((r) => !r.protocol || r.protocol === 'http').map((r) => [r.id, phaseOf(r.id)]));
        const apply = () => {
          const of = (p) => [...phases].filter(([, x]) => x === p).map(([id]) => id);
          Object.assign(d, { setup: of('setup'), cleanup: of('cleanup'), requests: of('skip').length ? of('test') : [] });
        };
        mount(reqs, h('table.table', h('tbody', (c?.requests || []).filter((r) => phases.has(r.id)).map((r) => h('tr', h('td', h('b', r.name), h('span.muted.small', ` ${r.folder || ''}`)), h('td.num', select([['test', 'Test'], ['setup', 'Setup (once before)'], ['cleanup', 'Cleanup (always at the end)'], ['skip', 'Leave out']], phases.get(r.id), (v) => { phases.set(r.id, v); apply(); }, { 'aria-label': `Use of ${r.name}` })))))));
        drawSpec();
      };
      const drawSpec = () => attempt(async () => {
        if (!d.collectionId) return;
        const { spec: x } = await api.get(`/api/collections/${d.collectionId}/spec`);
        const file = h('input', { type: 'file', hidden: true, accept: '.json,.yaml,.yml', onchange: (e) => attempt(async () => { await api.put(`/api/collections/${d.collectionId}/spec`, { text: await readFileText(e.target.files[0]) }); drawSpec(); }) });
        mount(spec, x ? checkField(`Check replies against the API description (${x.total} operations)`, d.contract, (v) => { d.contract = v; }) : h('p.muted', 'No API description (OpenAPI) for this collection yet.'), h('label.btn.btn-sm', file, x ? 'Replace description…' : 'Upload OpenAPI file…'));
      });
      mount(el,
        h('div.form-grid', h('label.field', h('span', 'Name'), h('input.input', { value: d.name, placeholder: 'e.g. Smoke test', oninput: (e) => { d.name = e.target.value; } })),
          h('label.field', h('span', 'Collection'), select(state.collections.map((c) => [c.id, c.name]), d.collectionId, (v) => { Object.assign(d, { collectionId: v, setup: [], requests: [], cleanup: [] }); drawReqs(); })),
          h('label.field', h('span', 'Environment'), select([['', 'None'], ...state.environments.map((e) => [e.id, e.name])], d.environmentId, (v) => { d.environmentId = v; }))),
        h('h3', 'Send to'), picker,
        h('label.field', h('span', 'Replies'), select([['', 'Run the checks of the requests'], ['baseline', 'Also compare all targets with the baseline'], ['golden', 'Also compare with the saved replies']], d.compare, (v) => { d.compare = v; picker.redraw(); })),
        h('h3', 'Requests'), reqs,
        h('details', { open: !!d.rows.length }, h('summary', `Data rows (${d.rows.length})`), h('p.muted.small', 'CSV with names in the first line. Every row runs all test requests; use the columns as {{name}}.'),
          h('textarea.input.mono', { rows: 5, placeholder: 'to,text\n+491701234567,Hello', value: d.rows.length ? toCsv(d.rows) : '', oninput: (e) => { rowsText = e.target.value; } }),
          has('generator') ? generatedRows((t) => { rowsText = t; el.querySelector('textarea').value = t; }) : null,
          h('input', { type: 'file', accept: '.csv,.txt', 'aria-label': 'Load a CSV file', onchange: async (e) => { rowsText = await readFileText(e.target.files[0]); el.querySelector('textarea').value = rowsText; } })),
        h('details', { open: !!Object.keys(d.rules).length }, h('summary', 'Expected differences for all requests'), rulesEditor(d.rules), noiseField(d)),
        h('details', { open: !!(d.delivery?.report || d.delivery?.centreId) }, h('summary', 'Delivery of the message (report, SMPP)'), deliveryEditor(d)),
        h('details', { open: d.contract }, h('summary', 'API description'), spec),
        h('div.form-grid', checkField('Stop at the first failure', d.stopOnFail, (v) => { d.stopOnFail = v; }), numField('Pause between requests', d.delayMs, (v) => { d.delayMs = v || 0; }, { suffix: 'ms' })));
      drawReqs();
    },
    actions: !canEdit() ? [{ label: 'Close' }] : [
      s ? { label: 'Delete', danger: true, onClick: async () => { if (!(await confirmDialog(`Delete the test "${s.name}"? Its results stay.`, { danger: true, okLabel: 'Delete' }))) return false; await api.del(`/api/suites/${s.id}`); refreshTests(); } } : null,
      s ? { label: 'Change history…', onClick: () => { revisionsDialog({ kind: 'suite', id: s.id, name: s.name }, refreshTests); } } : null,
      { label: 'Cancel' }, { label: 'Save', onClick: async () => !!(await save()) },
      { label: 'Save and run', primary: true, onClick: async () => { const out = await save(); if (!out) return false; startTest({ suiteId: out.id }); } }].filter(Boolean),
  });
}

/** Rows from a preset of the number generator. */
function generatedRows(use) {
  const el = h('div.row-gap');
  let count = 10, id = '';
  api.get('/api/generator/presets').then((l) => { if (l.length) mount(el, select([['', 'Preset of the number generator…'], ...l.map((p) => [p.id, p.name])], '', (v) => { id = v; }, { 'aria-label': 'Preset of the number generator' }), h('input.input.short', { type: 'number', min: 1, max: 10000, value: count, 'aria-label': 'Number of rows', oninput: (e) => { count = Number(e.target.value); } }),
    h('button.btn.btn-sm', { type: 'button', onclick: () => attempt(async () => { const p = l.find((x) => x.id === id); if (!p) { toast('Choose a preset first', 'warn'); return; } const r = await api.post('/api/generator/rows', { ...p.spec, count }); use(toCsv(r.rows.map((x) => Object.fromEntries(r.headers.map((k, i) => [k, x[i]]))))); }) }, 'Fill in rows')); }).catch(() => {});
  return el;
}

function toCsv(rows) {
  const keys = Object.keys(rows[0]);
  const q = (v) => (/[",;\n\t]/.test(String(v ?? '')) ? `"${String(v).replaceAll('"', '""')}"` : String(v ?? ''));
  return [keys, ...rows.map((r) => keys.map((k) => r[k]))].map((l) => l.map(q).join(',')).join('\n');
}

