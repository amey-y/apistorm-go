/* Mock servers view: create from OpenAPI (JSON/YAML), edit routes, latency, error injection, start/stop. */
import { h, uuid, clear, mount, toast, modal, confirmDialog, select, kvEditor, numField, checkField, copyText, readFileText, methodClass } from './dom.js';
import { api } from './api.js';
import { emit, loadWorkspace, canEdit, has } from './state.js';
import { smppInfo } from './smpp.js';

const mv = { list: [], current: null, route: null, el: null };

export function initMocks(root) { mv.el = root; }

export async function refreshMocks() {
  mv.list = await api.get('/api/mocks');
  if (!mv.list.some((m) => m.id === mv.current)) mv.current = mv.list[0]?.id || null;
  render();
}

function render() {
  if (!mv.el) return;
  const m = mv.list.find((x) => x.id === mv.current);
  mount(mv.el, h('div.cb',
    h('aside.cb-side',
      h('div.cb-side-head', h('h2', 'Mock servers')),
      h('p.muted.small', 'Fake APIs on their own ports: develop and test before the real service exists, or load test your client without hitting production. Every request is logged in the Callbacks tab.'),
      canEdit() ? h('div.row-gap', h('button.btn.btn-sm.btn-primary', { type: 'button', onclick: smsMock, title: 'An SMS API with delivery reports, and a collection, a test and a load test for it' }, '+ Mock SMS API'), h('button.btn.btn-sm', { type: 'button', onclick: fromOpenApi }, '+ From OpenAPI'), h('button.btn.btn-sm', { type: 'button', onclick: emptyMock }, '+ Empty mock')) : null,
      h('div.bin-list', mv.list.map((x) => h(`button.bin-item${x.id === mv.current ? '.on' : ''}`, { type: 'button', onclick: () => { mv.current = x.id; mv.route = null; render(); } },
        h(`span.chip-dot.${x.running ? 'rs-dot-running' : x.error ? 'rs-dot-failed' : 'rs-dot-stopped'}`, { 'aria-hidden': 'true' }), h('span.bin-name', x.name), h('span.count', `:${x.port}`)))),
      !mv.list.length ? h('p.muted.small', 'No mocks yet.') : null),
    h('section.cb-main.mock-main', m ? mockDetail(m) : h('div.lt-empty', h('h2', 'No mock selected'), h('p.muted', 'Start with the mock SMS API, which sends delivery reports, or create one from an OpenAPI spec (JSON or YAML): every operation becomes a route that answers with the example from the spec, or a generated sample.')))));
}

function mockDetail(m) {
  const d = structuredClone(m);
  const saveSettings = async () => {
    try {
      await api.put(`/api/mocks/${m.id}`, { name: d.name, port: Number(d.port), host: d.host, delayMs: Number(d.delayMs) || 0, jitterMs: Number(d.jitterMs) || 0, errorRate: Number(d.errorRate) || 0, errorStatus: Number(d.errorStatus) || 500, rateLimit: Number(d.rateLimit) || 0, publicBase: d.publicBase || '', validate: d.validate, cors: d.cors, record: d.record });
      toast('Mock settings saved', 'ok', 1500);
      refreshMocks();
    } catch (e) { toast(e.message, 'error'); }
  };
  const routes = h('div.table-scroll', h('table.table.routes-table', h('thead', h('tr', h('th', ''), h('th', 'Method'), h('th', 'Path'), h('th.num', 'Status'), h('th.num', 'Delay'), h('th', 'Validation'), h('th', ''))),
    h('tbody', m.routes.map((r) => h(`tr.clickable${mv.route === r.id ? '.sel' : ''}`, { onclick: (e) => { if (e.target.closest('input,button')) return; mv.route = r.id; render(); } },
      h('td', h('input', { type: 'checkbox', checked: r.enabled !== false, 'aria-label': `Enable ${r.method} ${r.path}`, onchange: async (e) => { r.enabled = e.target.checked; await api.put(`/api/mocks/${m.id}`, { routes: m.routes }); refreshMocks(); } })),
      h('td', h(`span.method.${methodClass(r.method)}`, r.method)), h('td.mono.small', r.path, r.name ? h('div.muted', r.name) : null), h('td.num', r.status), h('td.num', r.delayMs ? `${r.delayMs} ms` : '–'),
      h('td.small', r.requestSchema ? '✔ schema' : '–', r.callback?.enabled ? h('div', '↩ callback') : null),
      h('td.right', h('button.icon-btn', { type: 'button', 'aria-label': 'Delete route', onclick: async () => { if (!(await confirmDialog(`Delete route ${r.method} ${r.path}?`, { danger: true, okLabel: 'Delete' }))) return; await api.put(`/api/mocks/${m.id}`, { routes: m.routes.filter((x) => x.id !== r.id) }); refreshMocks(); } }, '🗑')))))));
  const route = m.routes.find((r) => r.id === mv.route);
  return h('div.mock-detail',
    h('div.dash-title', h('h2', m.name), h(`span.run-status.${m.running ? 'rs-completed' : m.error ? 'rs-failed' : 'rs-stopped'}`, m.running ? '● running' : m.error ? `✖ ${m.error}` : 'stopped'), h('span.spacer'),
      m.running ? h('button.btn', { type: 'button', onclick: async () => { await api.post(`/api/mocks/${m.id}/stop`); refreshMocks(); } }, '■ Stop')
        : h('button.btn.btn-primary', { type: 'button', onclick: async () => { try { await api.post(`/api/mocks/${m.id}/start`); } catch (e) { toast(e.message, 'error'); } refreshMocks(); } }, '▶ Start'),
      h('button.btn', { type: 'button', onclick: () => emit('callbacks:open-bin', m.bin) }, 'Request log'),
      h('button.btn.btn-danger', { type: 'button', onclick: async () => { if (!(await confirmDialog(`Delete mock server "${m.name}" and its request log?`, { danger: true, okLabel: 'Delete' }))) return; await api.del(`/api/mocks/${m.id}`); mv.current = null; refreshMocks(); } }, 'Delete')),
    h('div.cb-url', h('span.muted.small', 'Base URL'), h('code.mono', m.baseUrl), h('button.btn.btn-sm', { type: 'button', onclick: () => copyText(m.baseUrl, 'Mock URL copied') }, 'Copy')),
    h('details.card', { open: false }, h('summary', 'Settings: latency, errors, validation'),
      h('div.form-grid',
        h('label.field', h('span', 'Name'), h('input.input', { value: d.name, oninput: (e) => { d.name = e.target.value; } })),
        numField('Port', d.port, (v) => { d.port = v; }, { min: 1, max: 65535, hint: 'In Docker use 7100-7110 (published by docker-compose).' }),
        h('label.field', h('span', 'Listen on'), select([['127.0.0.1', 'This computer only'], ['0.0.0.0', 'All network interfaces']], d.host || '127.0.0.1', (v) => { d.host = v; })),
        numField('Latency', d.delayMs, (v) => { d.delayMs = v; }, { min: 0, step: 10, suffix: 'ms', hint: 'Added to every response (a route can set its own).' }),
        numField('Random jitter', d.jitterMs, (v) => { d.jitterMs = v; }, { min: 0, step: 10, suffix: 'ms' }),
        numField('Error rate', d.errorRate, (v) => { d.errorRate = v; }, { min: 0, max: 100, step: 0.5, suffix: '%', hint: 'Share of requests that get the error status instead (chaos testing).' }),
        numField('Error status', d.errorStatus, (v) => { d.errorStatus = v; }, { min: 400, max: 599 }),
        numField('Rate limit', d.rateLimit, (v) => { d.rateLimit = v; }, { min: 0, suffix: '/s', hint: 'More requests per second are answered with 429. 0 = no limit.' }),
        h('label.field', h('span', 'Public address (optional)'), h('input.input.mono', { value: d.publicBase || '', placeholder: 'https://sms-mock.example.com', oninput: (e) => { d.publicBase = e.target.value.trim(); } }))),
      h('div.row-gap',
        checkField('Validate request bodies against the spec (400 on mismatch)', d.validate !== false, (v) => { d.validate = v; }),
        checkField('CORS headers', d.cors !== false, (v) => { d.cors = v; }),
        checkField('Log requests', d.record !== false, (v) => { d.record = v; })),
      h('div.row-gap', h('button.btn.btn-primary.btn-sm', { type: 'button', onclick: saveSettings }, 'Save settings'))),
    h('div.row-gap', h('h3', `Routes (${m.routes.length})`), h('span.spacer'), h('button.btn.btn-sm', { type: 'button', onclick: () => { const r = { id: uuid().slice(0, 10), enabled: true, method: 'GET', path: '/new', status: 200, headers: [{ key: 'Content-Type', value: 'application/json', enabled: true }], body: '{"ok": true}', delayMs: 0 }; api.put(`/api/mocks/${m.id}`, { routes: [...m.routes, r] }).then(() => { mv.route = r.id; refreshMocks(); }); } }, '+ Route')),
    routes,
    route ? routeEditor(m, route) : h('p.muted.small', 'Click a route to edit its response. Paths support {param} and *; the body can use {{request.params.id}}, {{request.query.x}}, {{request.body.field}}, {{request.headers.name}} and dynamic values like {{$uuid}}.'));
}

function routeEditor(m, route) {
  const r = structuredClone(route);
  r.headers ||= [];
  return h('div.card.route-editor',
    h('h3', 'Route'),
    h('div.form-grid',
      h('label.field', h('span', 'Method'), select(['GET', 'POST', 'PUT', 'PATCH', 'DELETE', 'HEAD', 'OPTIONS', 'ANY'].map((x) => [x, x]), r.method, (v) => { r.method = v; })),
      h('label.field', h('span', 'Path'), h('input.input.mono', { value: r.path, oninput: (e) => { r.path = e.target.value; } })),
      numField('Status', r.status, (v) => { r.status = v; }, { min: 100, max: 599 }),
      numField('Delay', r.delayMs, (v) => { r.delayMs = v; }, { min: 0, step: 10, suffix: 'ms' })),
    h('h4', 'Response headers'), kvEditor(r.headers, null, { keyPh: 'Header', valPh: 'Value', bulk: false }),
    h('label.field', h('span', 'Response body (template)'), h('textarea.input.mono', { rows: 10, spellcheck: false, value: r.body || '', oninput: (e) => { r.body = e.target.value; } })),
    callbackEditor(r),
    r.requestSchema ? h('details', h('summary.small', 'Request body schema used for validation'), h('pre.code.small', JSON.stringify(r.requestSchema, null, 2))) : null,
    h('div.row-gap',
      h('button.btn.btn-primary.btn-sm', { type: 'button', onclick: async () => { r.headers = r.headers.filter((x) => x.key); if (r.callback) { r.callback.headers = r.callback.headers.filter((x) => x.key); r.callback.outcomes = r.callback.outcomes.filter((x) => x.value); } try { await api.put(`/api/mocks/${m.id}`, { routes: m.routes.map((x) => (x.id === r.id ? r : x)) }); toast('Route saved', 'ok', 1500); refreshMocks(); } catch (e) { toast(e.message, 'error'); } } }, 'Save route'),
      h('button.btn.btn-sm', { type: 'button', onclick: () => { mv.route = null; render(); } }, 'Close')));
}

/** A callback the mock sends after its reply, for example a delivery report. */
function callbackEditor(r) {
  const c = r.callback ||= { enabled: false, url: '{{request.body.callbackUrl}}', method: 'POST', headers: [{ key: 'Content-Type', value: 'application/json', enabled: true }], body: '{"messageId": "{{reply.messageId}}", "status": "{{outcome}}"}', delayMs: 1000, jitterMs: 0, outcomes: [{ value: 'DELIVRD', weight: 95 }, { value: 'UNDELIV', weight: 5 }], id: 'messageId' };
  c.headers ||= []; c.outcomes ||= [];
  const box = h('div');
  const draw = () => {
    if (!c.enabled) { clear(box); return; }
    const via = h('div');
    if (has('smpp')) smppInfo().then(({ connections }) => {
      if (!connections.length && !c.via) return;
      const field = (label, k) => h('label.field', h('span', label), h('input.input.mono', { value: c[k] || '', placeholder: `{{request.body.${k}}}`, oninput: (e) => { c[k] = e.target.value; } }));
      const drawVia = () => mount(via, h('label.field', h('span', 'Send the message over SMPP'), select([['', 'No, choose a result by weight'], ...connections.map((x) => [x.id, x.name]), ...(c.via && !connections.some((x) => x.id === c.via) ? [[c.via, '(deleted connection)']] : [])], c.via || '', (v) => { c.via = v; drawVia(); }), h('span.muted.small', 'Then the delivery report of the message decides the result.')),
        c.via ? h('div.form-grid', field('Number', 'to'), field('Sender', 'from'), field('Text', 'text')) : null);
      drawVia();
    }).catch(() => {});
    const total = c.outcomes.reduce((a, o) => a + (Number(o.weight) || 0), 0) || 1;
    mount(box,
      h('div.form-grid',
        h('label.field', h('span', 'Send to (nothing is sent when this is empty)'), h('input.input.mono', { value: c.url || '', oninput: (e) => { c.url = e.target.value.trim(); } })),
        h('label.field', h('span', 'Method'), select(['POST', 'PUT', 'GET'].map((x) => [x, x]), c.method, (v) => { c.method = v; })),
        numField('Delay', c.delayMs, (v) => { c.delayMs = v; }, { min: 0, step: 100, suffix: 'ms' }),
        numField('Random extra delay', c.jitterMs, (v) => { c.jitterMs = v; }, { min: 0, step: 100, suffix: 'ms' }),
        h('label.field', h('span', 'Message id in the reply'), h('input.input.mono', { value: c.id || '', placeholder: 'messageId', oninput: (e) => { c.id = e.target.value.trim(); } }))),
      via, h('h4', 'Results, by weight: {{outcome}}'),
      c.outcomes.map((o, i) => h('div.thr-row.outcome',
        h('input.input.mono', { value: o.value, 'aria-label': `Result ${i + 1}`, oninput: (e) => { o.value = e.target.value.trim(); } }),
        h('input.input', { type: 'number', min: 0, value: o.weight, 'aria-label': `Weight of result ${i + 1}`, onchange: (e) => { o.weight = Math.max(0, Number(e.target.value) || 0); draw(); } }),
        h('span.muted.small', `${Math.round((o.weight / total) * 1000) / 10}%`),
        h('button.icon-btn', { type: 'button', 'aria-label': `Remove result ${i + 1}`, onclick: () => { c.outcomes.splice(i, 1); draw(); } }, '✕'))),
      h('button.btn.btn-sm', { type: 'button', onclick: () => { c.outcomes.push({ value: '', weight: 1 }); draw(); } }, '+ Result'),
      h('h4', 'Headers'), kvEditor(c.headers, null, { keyPh: 'Header', valPh: 'Value', bulk: false }),
      h('label.field', h('span', 'Body (template)'), h('textarea.input.mono', { rows: 5, spellcheck: false, value: c.body || '', oninput: (e) => { c.body = e.target.value; } })),
      h('p.muted.small', '{{reply.messageId}} is a field of the reply, {{request.body.to}} one of the request.'));
  };
  draw();
  return h('details', { open: c.enabled }, h('summary', 'Callback after the reply (delivery report)'), checkField('Send a callback', c.enabled, (v) => { c.enabled = v; draw(); }), box);
}

function smsMock() {
  const used = new Set(mv.list.map((m) => m.port));
  let port = 7100;
  while (used.has(port)) port++;
  modal({
    title: 'Mock SMS API',
    body: (el) => el.append(
      h('p', 'Creates an SMS API that accepts messages, counts segments and sends delivery reports, together with:'),
      h('ul', h('li', 'the collection "SMS API" with six example requests'), h('li', 'the test "SMS API smoke test"'), h('li', 'a load test that waits for the delivery reports'), h('li', 'the callback bin "dlr"')),
      numField('Port', port, (v) => { port = v; }, { min: 1, max: 65535, hint: 'In Docker use 7100-7110.' })),
    actions: [{ label: 'Cancel' }, { label: 'Create', primary: true, onClick: async () => {
      try {
        const out = await api.post('/api/mocks/sms', { port: Number(port) });
        mv.current = out.mock.id;
        toast(out.mock.running ? `The mock SMS API runs on ${out.mock.baseUrl}. Its requests are in the collection "${out.collection.name}".` : `Created, but it is not running: ${out.mock.error}`, out.mock.running ? 'ok' : 'warn', 7000);
        await loadWorkspace(); refreshMocks();
      } catch (e) { toast(e.message, 'error', 6000); return false; }
    } }],
  });
}

function fromOpenApi() {
  const d = { name: '', port: 7100, text: '', url: '', createCollection: true, validate: true, delayMs: 0, errorRate: 0 };
  let ta;
  modal({
    title: 'Mock server from OpenAPI', wide: true,
    body: (el) => el.append(
      h('div.form-grid',
        h('label.field', h('span', 'Name (optional)'), h('input.input', { placeholder: 'Taken from the spec title', oninput: (e) => { d.name = e.target.value; } })),
        numField('Port', d.port, (v) => { d.port = v; }, { min: 1, max: 65535, hint: 'In Docker use 7100-7110.' }),
        numField('Latency', d.delayMs, (v) => { d.delayMs = v; }, { min: 0, step: 10, suffix: 'ms' }),
        numField('Error rate', d.errorRate, (v) => { d.errorRate = v; }, { min: 0, max: 100, suffix: '%' })),
      h('label.field', h('span', 'Spec URL (JSON or YAML)'), h('input.input.mono', { placeholder: 'https://example.com/openapi.yaml', oninput: (e) => { d.url = e.target.value.trim(); } })),
      h('div.or', 'or'),
      h('div.row-gap', h('label.btn.btn-sm', 'Choose file', h('input', { type: 'file', accept: '.json,.yaml,.yml', hidden: true, onchange: async (e) => { const f = e.target.files[0]; if (f) { d.text = await readFileText(f); ta.value = d.text; } } }))),
      (ta = h('textarea.input.mono', { rows: 10, placeholder: 'or paste the OpenAPI 3 / Swagger 2 document here', oninput: (e) => { d.text = e.target.value; } })),
      checkField('Also create a collection whose requests go to the mock', d.createCollection, (v) => { d.createCollection = v; }),
      checkField('Validate request bodies against the spec', d.validate, (v) => { d.validate = v; })),
    actions: [{ label: 'Cancel' }, { label: 'Create mock', primary: true, onClick: async () => {
      if (!d.url && !d.text.trim()) { toast('Give a spec URL, file or text', 'warn'); return false; }
      try {
        const out = await api.post('/api/mocks/from-openapi', { name: d.name, port: Number(d.port), url: d.url || undefined, text: d.url ? undefined : d.text, createCollection: d.createCollection, validate: d.validate, delayMs: d.delayMs, errorRate: d.errorRate });
        mv.current = out.mock.id;
        toast(`Mock "${out.mock.name}" ${out.mock.running ? `is running on ${out.mock.baseUrl}` : `created (${out.mock.error || 'not started'})`}${out.collection ? `; collection "${out.collection.name}" created` : ''}`, out.mock.running ? 'ok' : 'warn', 6000);
        if (out.collection) loadWorkspace();
        refreshMocks();
      } catch (e) { toast(e.message, 'error', 6000); return false; }
    } }],
  });
}

function emptyMock() {
  const d = { name: 'My mock', port: 7101 };
  modal({
    title: 'New mock server',
    body: (el) => el.append(h('label.field', h('span', 'Name'), h('input.input', { value: d.name, oninput: (e) => { d.name = e.target.value; } })), numField('Port', d.port, (v) => { d.port = v; }, { min: 1, max: 65535 })),
    actions: [{ label: 'Cancel' }, { label: 'Create', primary: true, onClick: async () => {
      try {
        const m = await api.post('/api/mocks', { name: d.name, port: Number(d.port), routes: [{ method: 'GET', path: '/health', status: 200, headers: [{ key: 'Content-Type', value: 'application/json', enabled: true }], body: '{"status":"ok","at":"{{$isoTimestamp}}"}' }] });
        mv.current = m.id; refreshMocks();
      } catch (e) { toast(e.message, 'error'); return false; }
    } }],
  });
}
