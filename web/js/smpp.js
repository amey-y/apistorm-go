/* SMPP view: connections (send, sent, received, trace, log) and simulated message centres. */
import { h, mount, modal, toast, confirmDialog, promptDialog, select, numField, checkField, copyText, debounce, fmtNum, fmtMs, fmtBytes, storageGet, storageSet } from './dom.js';
import { api } from './api.js';
import { saveOrAsk, askProduction } from './saving.js';
import { state, emit, canEdit, activeEnvId, loadWorkspace } from './state.js';

const sv = { el: null, info: null, templates: [], pick: storageGet('apistorm.smppPick', ''), tab: storageGet('apistorm.smppTab', 'send'), message: null, act: null, els: {}, busy: false, messages: [], onlyFailed: false };
const attempt = async (fn) => { try { return await fn(); } catch (e) { toast(e.message, 'error', 7000); return null; } };
const time = (at) => { const d = new Date(at); return `${d.toLocaleTimeString([], { hour12: false })}.${String(d.getMilliseconds()).padStart(3, '0')}`; };
const LONG = { udh: 'UDH, 8-bit reference (usual)', udh16: 'UDH, 16-bit reference', sar: 'SAR parameters (sar_msg_ref_num …)', payload: 'message_payload, one message', truncate: 'Cut after the first part' };
const good = (s) => s === 'DELIVRD' || s === 'ACCEPTD';

export const smppInfo = async () => (sv.info ||= await api.get('/api/smpp'));

export function initSMPP(root) {
  sv.el = root;
  setInterval(() => { if (state.view === 'smpp' && !document.hidden) poll(); }, 900);
}

export async function refreshSMPP() {
  const [info, templates] = await Promise.all([api.get('/api/smpp'), api.get('/api/sms-templates')]);
  Object.assign(sv, { info, templates });
  const all = [...info.connections.map((c) => `c:${c.id}`), ...info.centres.map((c) => `m:${c.id}`)];
  if (!all.includes(sv.pick)) sv.pick = all[0] || '';
  render();
}

/** Something changed on the server. The message somebody is typing must stay. */
export const onSMPP = async () => {
  if (state.view !== 'smpp') { sv.info = null; return; }
  const info = await attempt(() => api.get('/api/smpp'));
  if (!info) return;
  const same = (l) => l.map((x) => `${x.id}${x.rev}`).join();
  const rebuilt = !sv.info || same(info.connections) !== same(sv.info.connections) || same(info.centres) !== same(sv.info.centres);
  sv.info = info;
  if (rebuilt) refreshSMPP(); else { drawSide(); drawHead(); }
};

const conn = () => sv.info?.connections.find((c) => `c:${c.id}` === sv.pick);
const centre = () => sv.info?.centres.find((c) => `m:${c.id}` === sv.pick);
const choose = (v) => { sv.pick = v; storageSet('apistorm.smppPick', v); render(); };

/* ----------------------------------------------------------------- layout */

function render() {
  if (!sv.el) return;
  sv.act = null; sv.messages = []; sv.els = { side: h('aside.cb-side'), head: h('div'), body: h('div.smpp-body') };
  mount(sv.el, h('div.cb', sv.els.side, h('section.cb-main.mock-main', sv.els.head, sv.els.body)));
  drawSide(); drawHead();
  if (conn()) drawConnection(); else if (centre()) drawCentre(); else drawEmpty();
  poll();
}

const bindState = (c) => (!c.open ? 'stopped' : c.links.some((b) => b.state === 'failed') ? 'failed' : c.links.every((b) => b.state === 'bound') ? 'completed' : 'running');
const bindText = (c) => { const n = c.links.filter((b) => b.state === 'bound').length; return !c.open ? 'disconnected' : n === c.links.length ? `● ${n} bind${n === 1 ? '' : 's'} up` : `${n} of ${c.links.length} binds up`; };

function drawSide() {
  const row = (key, dot, name, extra) => h(`button.bin-item${sv.pick === key ? '.on' : ''}`, { type: 'button', onclick: () => choose(key) }, h(`span.chip-dot.rs-dot-${dot}`, { 'aria-hidden': 'true' }), h('span.bin-name', name), extra);
  mount(sv.els.side,
    h('div.cb-side-head', h('h2', 'SMPP')),
    canEdit() ? h('div.row-gap', h('button.btn.btn-sm.btn-primary', { type: 'button', onclick: demoDialog, title: 'Set up a simulated message centre, a connection and, if you like, a test of the whole way of a message' }, 'Quick setup…')) : null,
    h('div.cb-side-head', h('h3', 'Connections'), canEdit() ? h('button.btn.btn-sm', { type: 'button', onclick: () => editConnection() }, '+ Connection') : null),
    h('div.bin-list', sv.info.connections.map((c) => row(`c:${c.id}`, bindState(c), c.name, c.production ? h('span.badge.bad', 'production') : h('span.count', c.systemId)))),
    sv.info.connections.length ? null : h('p.muted.small', 'An account at a message centre (SMSC).'),
    h('div.cb-side-head', h('h3', 'Simulated centres'), canEdit() ? h('button.btn.btn-sm', { type: 'button', onclick: () => editCentre() }, '+ Centre') : null),
    h('div.bin-list', sv.info.centres.map((c) => row(`m:${c.id}`, c.running ? 'running' : c.error ? 'failed' : 'stopped', c.name, h('span.count', `:${c.port}`)))),
    sv.info.centres.length ? null : h('p.muted.small', 'Your application can send to it as if it were the operator. Nothing reaches a phone.'));
}

function drawEmpty() {
  mount(sv.els.head); mount(sv.els.body, h('div.lt-empty', h('h2', 'Test the SMPP side'),
    h('ul', h('li', h('b', 'Connections'), ' send messages over SMPP, one by one or as a load test, and show every answer and delivery report.'), h('li', h('b', 'Simulated centres'), ' play the operator for your application: they accept messages, send delivery reports and can refuse, delay or lose them.')),
    h('p.muted', '"Quick setup" creates both, so you can try it at once.')));
}

const stat = (label, value, sub, cls = '') => h(`div.tile${cls}`, h('div.tile-label', label), h('div.tile-value', value), sub ? h('div.tile-sub', sub) : null);
const action = (label, fn, cls = '', attrs = {}) => h(`button.btn${cls}`, { type: 'button', ...attrs, onclick: () => attempt(fn) }, label);

function drawHead() {
  const c = conn(), m = centre();
  if (c) {
    const s = c.stats, path = `/api/smpp/connections/${c.id}`;
    const failed = c.links.find((b) => b.error);
    mount(sv.els.head,
      h('div.dash-title', h('h2', c.name), h(`span.run-status.rs-${bindState(c)}`, bindText(c)), c.production ? h('span.badge.bad', 'production') : null, h('span.spacer'),
        !canEdit() ? null : [c.open && !c.stale && bindState(c) !== 'failed' ? action('Disconnect', () => api.post(`${path}/disconnect`)) : action(c.stale ? 'Reconnect with the new settings' : 'Connect', () => api.post(`${path}/connect`), '.btn-primary'),
          action('Edit', () => editConnection(c)), action('Duplicate', () => editConnection(c, true)), s ? action('↺ Reset numbers', () => api.post(`${path}/reset`)) : null,
          action('Delete', async () => { if (await confirmDialog(`Delete the connection "${c.name}"?`, { danger: true, okLabel: 'Delete' })) await api.del(path); }, '.btn-danger')]),
      h('div.dash-sub.muted.small', `${c.systemId}@${c.host}:${c.port} · ${c.bindType}${c.rxBinds ? ` + ${c.rxBinds} RX` : ''} · window ${c.window}${c.maxTps ? ` · at most ${fmtNum(c.maxTps)}/s` : ''}${c.tls ? ' · TLS' : ''}${c.notes ? ` · ${c.notes}` : ''}`),
      failed && bindState(c) !== 'completed' ? h('div.error-box', failed.error) : null,
      s ? h('div.tiles', stat('Accepted', fmtNum(s.accepted), `of ${fmtNum(s.submitted)} sent`), stat('Refused', fmtNum(s.refused), top(s.statuses, (k) => k !== 'ESME_ROK' && k !== 'OK'), s.refused ? '.warn' : ''), stat('No answer', fmtNum(s.timeouts + s.lost), 'timed out or lost', s.timeouts + s.lost ? '.bad' : ''),
        stat('Delivery reports', fmtNum(s.reports), top(s.receipts)), stat('From phones', fmtNum(s.messages), 'received messages'), stat('Data', fmtBytes(s.bytesIn + s.bytesOut), `${fmtBytes(s.bytesOut)} sent`)) : null);
  } else if (m) {
    const s = m.stats, path = `/api/smpp/centres/${m.id}`;
    mount(sv.els.head,
      h('div.dash-title', h('h2', m.name), h(`span.run-status.rs-${m.running ? 'completed' : m.error ? 'failed' : 'stopped'}`, m.running ? '● running' : m.error || 'stopped'), h('span.spacer'),
        !canEdit() ? null : [m.running ? [action('Message from a phone…', () => incomingDialog(m)), action('■ Stop', () => api.post(`${path}/stop`))] : action('▶ Start', () => api.post(`${path}/start`), '.btn-primary'),
          action('Edit', () => editCentre(m)), m.running ? action('↺ Reset', async () => { if (await confirmDialog('Delete the list of messages and set the numbers back to zero?', { okLabel: 'Reset' })) { await api.post(`${path}/reset`); sv.messages = null; poll(); } }) : null,
          action('Delete', async () => { if (await confirmDialog(`Delete the message centre "${m.name}"?`, { danger: true, okLabel: 'Delete' })) await api.del(path); }, '.btn-danger')]),
      h('div.cb-url', h('span.muted.small', 'Address for your application'), h('code.mono', `${m.host === '0.0.0.0' ? location.hostname : m.host}:${m.port}`), h('button.btn.btn-sm', { type: 'button', onclick: () => copyText(`${m.host === '0.0.0.0' ? location.hostname : m.host}:${m.port}`, 'Address copied') }, 'Copy'),
        h('span.muted.small', m.systemId ? `system id ${m.systemId}` : 'any system id and password')),
      s ? h('div.tiles', stat('Messages', fmtNum(s.messages), `${fmtNum(s.parts)} parts`), stat('Refused', fmtNum(s.refused), s.throttled ? `${fmtNum(s.throttled)} too fast` : '', s.refused ? '.warn' : ''), stat('Reports sent', fmtNum(s.reports), top(s.states)),
        stat('Without receiver', fmtNum(s.unsentReports), 'reports nobody took', s.unsentReports ? '.warn' : ''), stat('Binds', fmtNum(s.binds), Object.entries(s.bound).map(([k, n]) => `${k} ${n}`).join(', ') || 'nobody is connected')) : null);
  } else mount(sv.els.head);
}

const top = (map, ok = () => true) => Object.entries(map || {}).filter(([k]) => ok(k)).sort((a, b) => b[1] - a[1]).slice(0, 2).map(([k, n]) => `${k} ${fmtNum(n)}`).join(' · ');

/* ------------------------------------------------------------- connection */

const TABS = [['send', 'Send'], ['sent', 'Sent'], ['inbound', 'Received'], ['trace', 'PDU trace'], ['log', 'Log'], ['binds', 'Binds']];

function drawConnection() {
  const c = conn();
  const tabs = h('div.subtabs', { role: 'tablist' }, TABS.map(([id, label]) => h(`button.subtab${sv.tab === id ? '.on' : ''}`, { type: 'button', role: 'tab', 'aria-selected': String(sv.tab === id), onclick: () => { sv.tab = id; storageSet('apistorm.smppTab', id); sv.act = null; drawConnection(); poll(); } }, label)));
  sv.els.list = h('div');
  const clear = canEdit() ? h('button.btn.btn-sm', { type: 'button', onclick: () => attempt(async () => { await api.post(`/api/smpp/connections/${c.id}/clear`); sv.act = null; poll(); }) }, 'Clear lists') : null;
  let top = null;
  if (sv.tab === 'send') top = canEdit() ? sendForm(c) : h('p.muted', 'Your role can watch, but not send.');
  else if (sv.tab === 'inbound') top = h('div.row-gap', h('span.muted.small', 'Delivery reports and messages from phones, the newest first.'), h('span.spacer'), h('a.btn.btn-sm', { href: `/api/smpp/connections/${c.id}/inbound.csv` }, 'Download CSV'), clear);
  else if (sv.tab === 'trace') top = h('div.row-gap', canEdit() ? checkField('Record every PDU', c.trace, (v) => attempt(() => api.post(`/api/smpp/connections/${c.id}/trace`, { on: v }))) : null, h('span.muted.small', 'Slows down load tests. Click a line to see all fields.'), h('span.spacer'), clear);
  else if (sv.tab !== 'binds') top = h('div.row-gap', h('span.spacer'), clear);
  mount(sv.els.body, tabs, top, sv.els.list);
}

const partState = (p) => (!p.ok ? h('span.status-pill.sm.st-5', p.status) : p.report === 'waiting' ? h('span.status-pill.sm', 'waiting for the report…') : p.report === 'missing' ? h('span.status-pill.sm.st-4', 'no report') : p.report ? h(`span.status-pill.sm.${good(p.report) ? 'st-2' : 'st-5'}`, p.report, p.reportError && p.reportError !== '000' ? ` (${p.reportError})` : '') : h('span.status-pill.sm.st-2', 'accepted'));

function drawActivity() {
  const c = conn(), a = sv.act, el = sv.els.list;
  if (!c || !a || !el) return;
  const table = (heads, rows, none) => (rows.length ? h('div.table-scroll', h('table.table', h('thead', h('tr', heads.map((x) => h('th', x)))), h('tbody', rows))) : h('p.muted', none));
  if (sv.tab === 'send' || sv.tab === 'sent') {
    const l = sv.tab === 'send' ? a.sent.slice(0, 5) : a.sent;
    mount(el, sv.tab === 'send' && l.length ? h('h3', 'Last messages') : null, table(['Time', 'To', 'From', 'Message', 'Result'], l.map((x) => h('tr', h('td.mono.small', time(x.at), h('div.muted', x.by)), h('td.mono', x.to), h('td', x.from), h('td.msg-text', { dir: 'auto' }, x.text, h('div.muted.small', sv.info.encodings.find((e) => e.name === x.encoding)?.label || x.encoding)),
      h('td', x.parts.map((p) => h('div.part-line', x.parts.length > 1 ? h('span.muted.small', `${p.part}. `) : null, partState(p), h('span.muted.small', ` answer ${fmtMs(p.timeMs)}${p.reportMs ? `, report ${fmtMs(p.reportMs)}` : ''}`), p.messageId ? h('div.mono.muted.small', p.messageId) : null))))), sv.tab === 'send' ? '' : 'Nothing sent yet. Messages of load tests are not listed here.'));
  } else if (sv.tab === 'inbound') {
    mount(el, table(['Time', 'Kind', 'From', 'To', 'Contents'], a.inbound.map((x) => h('tr', h('td.mono.small', time(x.at)), h('td', x.kind === 'report' ? 'Report' : h('span.badge.ok', 'Message')), h('td.mono', x.from), h('td.mono', x.to),
      h('td', x.kind === 'report' ? [h(`span.status-pill.sm.${good(x.state) ? 'st-2' : 'st-5'}`, x.state || 'unknown'), x.error && x.error !== '000' ? h('span.small', ` error ${x.error}`) : null, h('span.muted.small', x.matched ? ` after ${fmtMs(x.latencyMs)}` : ' for a message that is not known here'), h('div.mono.muted.small', x.messageId)] : [h('span', { dir: 'auto' }, x.text), x.missing ? h('div.bad.small', `${x.missing} of ${x.parts} parts never arrived`) : null]))), 'Nothing received yet.'));
  } else if (sv.tab === 'trace') {
    mount(el, table(['Time', 'Bind', '', 'PDU', 'Status', 'Sequence', 'Size'], a.trace.map((x) => h('tr.clickable', { tabindex: 0, onclick: () => pduDialog(c, x), onkeydown: (e) => { if (e.key === 'Enter') pduDialog(c, x); } }, h('td.mono.small', time(x.at)), h('td', x.bind), h('td', x.out ? '→ sent' : '← received'), h('td.mono', x.command), h(`td.mono.small${x.status === 'ESME_ROK' || x.status === 'OK' ? '' : '.bad'}`, x.status), h('td.num', x.seq), h('td.num', `${x.size} B`))), c.trace ? 'Waiting for PDUs…' : 'Switch the recording on to see every PDU.'));
  } else if (sv.tab === 'log') {
    mount(el, table(['Time', '', 'What happened'], a.log.map((x) => h('tr', h('td.mono.small', time(x.at)), h(`td.small${x.level === 'error' ? '.bad' : ''}`, x.level), h('td', x.text))), 'Nothing happened yet.'));
  } else {
    mount(el, table(['#', 'Kind', 'State', 'Up for', 'Round trip', 'Unanswered', 'Sent', 'Reconnects', 'Centre'], c.links.map((b) => h('tr', h('td', b.index), h('td', b.kind), h('td', h(`span.status-pill.sm.${b.state === 'bound' ? 'st-2' : b.state === 'failed' ? 'st-5' : 'st-4'}`, b.state), b.error ? h('div.bad.small', b.error) : null), h('td.num', b.state === 'bound' ? `${fmtNum(b.uptimeSec)} s` : '–'), h('td.num', b.rttMs ? fmtMs(b.rttMs) : '–'), h('td.num', b.inFlight), h('td.num', fmtNum(b.submitted)), h('td.num', b.reconnects), h('td.small', b.server, b.version ? ` (SMPP ${b.version})` : ''))), 'Not connected.'));
  }
}

/** Fetches what is new since the last call. */
async function poll() {
  if (sv.busy || !sv.info) return;
  sv.busy = true;
  const key = sv.pick;
  try {
    const c = conn(), m = centre();
    if (c) {
      const first = !sv.act;
      const x = await api.get(`/api/smpp/connections/${c.id}/activity?after=${sv.act?.last || 0}`);
      if (key !== sv.pick) return;
      const old = sv.act || { log: [], trace: [], inbound: [], sent: [] };
      const ids = new Set(x.sent.map((s) => s.id));
      const news = x.log.length + x.trace.length + x.inbound.length + x.sent.length;
      sv.act = { last: x.last, log: [...x.log.reverse(), ...old.log].slice(0, 500), trace: [...x.trace.reverse(), ...old.trace].slice(0, 500), inbound: [...x.inbound.reverse(), ...old.inbound].slice(0, 500),
        sent: [...x.sent, ...old.sent.filter((s) => !ids.has(s.id))].sort((a, b) => b.at.localeCompare(a.at)).slice(0, 200) };
      if (first || news || sv.tab === 'binds') drawActivity();
      if (news && c.open) { const i = await api.get('/api/smpp'); if (key === sv.pick) { sv.info = i; drawHead(); } }
    } else if (m?.running) {
      const l = await api.get(`/api/smpp/centres/${m.id}/messages`);
      const old = sv.messages;
      if (key !== sv.pick) return;
      sv.messages = l;
      if (!old || JSON.stringify(l.slice(0, 100)) !== JSON.stringify(old.slice(0, 100))) { drawMessages(); sv.info = await api.get('/api/smpp'); if (key === sv.pick) drawHead(); }
    }
  } catch { /* the next round tries again */ } finally { sv.busy = false; if (key !== sv.pick) poll(); }
}

function pduDialog(c, x) {
  attempt(async () => {
    const d = await api.get(`/api/smpp/connections/${c.id}/pdu/${x.n}`);
    modal({ title: `${x.command} ${x.out ? 'sent' : 'received'}`, wide: true, body: h('div', h('table.table', h('tbody', d.fields.map((f) => h('tr', h('td.mono', f.name), h('td.mono', { dir: 'auto' }, f.value))))), d.hex ? [h('h3', 'Bytes'), h('pre.code.wrap', d.hex)] : h('p.muted.small', 'The bytes are hidden because they contain the password.')), actions: [d.hex ? { label: 'Copy bytes', onClick: () => { copyText(d.hex); return false; } } : null, { label: 'Close' }].filter(Boolean) });
  });
}

/* ---------------------------------------------------------------- message */

/** The fields of a message. Used for single messages and for load tests. */
export function messageForm(d, info, changed = () => {}) {
  d.params ||= [];
  const counter = h('div.sms-counter', { 'aria-live': 'polite' });
  let turn = 0;
  const measure = debounce(async () => {
    const n = ++turn;
    try {
      const { message: m, parts, texts } = await api.post('/api/smpp/measure', { text: d.text, encoding: d.encoding, long: d.long, dataCoding: d.dataCoding });
      if (n !== turn) return;
      const vars = /\{\{/.test(d.text);
      const limit = parts > 1 ? m.perPart * parts : m.single;
      mount(counter, h('b', `${fmtNum(parts)} part${parts === 1 ? '' : 's'}`), h('span', ` · ${info.encodings.find((e) => e.name === m.encoding)?.label || m.encoding} · ${fmtNum(m.units)} of ${fmtNum(limit)} ${m.unitName}`),
        m.unusual ? h('span.warn-text', d.encoding === 'auto' ? ` · Unicode because of: ${m.unusual}` : ` · not possible in this encoding: ${m.unusual}`) : null, m.truncated ? h('span.warn-text', ' · the rest is cut off') : null, vars ? h('span.muted', ' · before the variables are filled in') : null,
        parts > 1 ? h('details', h('summary.small', 'Show the parts'), h('ol.small', texts.map((t) => h('li', { dir: 'auto' }, t)))) : null);
    } catch (e) { if (n === turn) mount(counter, h('span.bad', e.message)); }
  }, 200);
  const set = (k, again) => (v) => { d[k] = v; changed(); if (again) measure(); };
  const text = (label, k, ph, attrs = {}) => h('label.field', h('span', label), h('input.input', { value: d[k] ?? '', placeholder: ph, ...attrs, oninput: (e) => set(k)(e.target.value) }));
  const opt = (label, k, ph, hint, max = 255) => h('label.field', h('span', label, hint ? h('span.hint', { title: hint }, ' ⓘ') : null), h('input.input', { type: 'number', min: 0, max, value: d[k] ?? '', placeholder: ph, oninput: (e) => set(k, true)(e.target.value === '' ? null : Number(e.target.value)) }));
  const params = h('div');
  const drawParams = () => mount(params,
    d.params.map((p, i) => h('div.tlv-row',
      h('input.input.mono', { value: p.tag, placeholder: '0x1400', 'aria-label': `Tag ${i + 1}`, oninput: (e) => { p.tag = e.target.value.trim(); changed(); } }),
      select([['string', 'Text'], ['cstring', 'Text, ends with 0'], ['hex', 'Hex bytes'], ['int8', 'Number, 1 byte'], ['int16', 'Number, 2 bytes'], ['int32', 'Number, 4 bytes']], p.type, (v) => { p.type = v; changed(); }, { 'aria-label': `Type ${i + 1}` }),
      h('input.input.mono', { value: p.value, placeholder: 'Value, {{variables}} allowed', 'aria-label': `Value ${i + 1}`, oninput: (e) => { p.value = e.target.value; changed(); } }),
      h('button.icon-btn', { type: 'button', 'aria-label': `Remove parameter ${i + 1}`, onclick: () => { d.params.splice(i, 1); drawParams(); changed(); } }, '✕'))),
    h('div.row-gap', h('button.btn.btn-sm', { type: 'button', onclick: () => { d.params.push({ tag: '', type: 'string', value: '' }); drawParams(); changed(); } }, '+ Parameter'),
      h('button.btn.btn-sm', { type: 'button', title: 'India: principal entity id (0x1400) and template id (0x1401)', onclick: () => { d.params.push({ tag: '0x1400', type: 'string', value: '{{entityId}}' }, { tag: '0x1401', type: 'string', value: '{{templateId}}' }); drawParams(); changed(); } }, '+ DLT entity and template id')));
  drawParams();
  const special = ['dataCoding', 'sourceTon', 'sourceNpi', 'destTon', 'destNpi'].some((k) => d[k] != null) || d.params.length || d.serviceType || d.validity || d.schedule;
  measure();
  return h('div',
    h('div.form-grid', text('To', 'to', '+4915112345678', { inputmode: 'tel' }), text('From (sender)', 'from', 'ApiStorm')),
    h('label.field', h('span', 'Text'), h('textarea.input', { rows: 4, dir: 'auto', value: d.text, oninput: (e) => set('text', true)(e.target.value) })), counter,
    h('div.form-grid', h('label.field', h('span', 'Encoding'), select([['auto', 'Automatic'], ...info.encodings.map((e) => [e.name, e.label])], d.encoding, set('encoding', true))),
      h('label.field', h('span', 'Long messages'), select(Object.entries(LONG), d.long, set('long', true))),
      h('label.field', h('span', 'Delivery report'), select([[1, 'Always'], [2, 'Only when it fails'], [0, 'None']], d.report, (v) => set('report')(Number(v))))),
    h('details', { open: !!special }, h('summary', 'More fields and optional parameters (TLV)'),
      h('div.form-grid', opt('data_coding', 'dataCoding', 'By encoding'), opt('Sender TON', 'sourceTon', 'Automatic', 'Automatic: alphanumeric (5), short code (3) or international (1)', 7), opt('Sender NPI', 'sourceNpi', 'Automatic', '', 18), opt('Recipient TON', 'destTon', 'Automatic', '', 7), opt('Recipient NPI', 'destNpi', 'Automatic', '', 18),
        text('service_type', 'serviceType', 'Empty'), text('Valid until', 'validity', 'e.g. 000001000000000R'), text('Send at', 'schedule', 'YYMMDDhhmmss000+'),
        numField('esm_class', d.esmClass, (v) => set('esmClass')(v || 0), { max: 255 }), numField('protocol_id', d.protocolId, (v) => set('protocolId')(v || 0), { max: 255 }), numField('Priority', d.priority, (v) => set('priority')(v || 0), { max: 5 }),
        numField('Try again when too fast', d.retries, (v) => set('retries')(v || 0), { max: 100, suffix: 'times', hint: 'After "throttled" and "queue full".' })),
      checkField('Send the number exactly as typed (with +, spaces …)', d.asTyped, set('asTyped')), h('h4', 'Optional parameters'), params));
}

const askSend = (path, body) => askProduction((confirmed) => api.post(path, { ...body, confirmed }), (_d, names) => h('span', 'This sends a real message over ', names, ', which is marked as production. It reaches the phone and costs money.'), 'Send');

function sendForm(c) {
  sv.message ||= { ...structuredClone(sv.info.defaults.message), to: '', ...storageGet('apistorm.smppMessage', {}) };
  const box = h('div');
  const draw = () => {
    const d = sv.message;
    const send = async () => {
      if (!d.to.trim()) { toast('Enter the number of the recipient', 'warn'); return; }
      const out = await askSend(`/api/smpp/connections/${c.id}/send`, { message: d, environmentId: activeEnvId() || '' });
      if (!out) return;
      const bad = out.parts.find((p) => !p.ok);
      toast(bad ? `Refused: ${bad.status}` : `Accepted in ${out.parts.length} part${out.parts.length === 1 ? '' : 's'}`, bad ? 'error' : 'ok', bad ? 7000 : 2000);
      poll();
    };
    mount(box, messageForm(d, sv.info, () => storageSet('apistorm.smppMessage', d)),
      h('div.row-gap', h('button.btn.btn-primary', { type: 'button', onclick: (e) => { const b = e.currentTarget; b.disabled = true; attempt(send).then(() => { b.disabled = false; }); } }, 'Send message'),
        h('button.btn', { type: 'button', onclick: () => emit('loadtest:smpp', { connectionIds: [c.id], message: structuredClone(d) }) }, 'Use in a load test'), h('span.spacer'),
        sv.templates.length ? select([['', 'Saved messages…'], ...sv.templates.map((t) => [t.id, t.name])], '', (v) => { const t = sv.templates.find((x) => x.id === v); if (t) { sv.message = structuredClone(t.submit); storageSet('apistorm.smppMessage', sv.message); draw(); } }, { 'aria-label': 'Saved messages' }) : null,
        h('button.btn', { type: 'button', onclick: () => attempt(async () => {
          const name = await promptDialog('Save this message', '', { label: 'Name', okLabel: 'Save' });
          if (!name) return;
          const old = sv.templates.find((t) => t.name === name);
          const t = old ? await api.put(`/api/sms-templates/${old.id}`, { ...old, submit: d }) : await api.post('/api/sms-templates', { name, submit: d });
          sv.templates = [...sv.templates.filter((x) => x.id !== t.id), t]; toast('Message saved', 'ok', 1500); draw();
        }) }, 'Save message')));
  };
  draw();
  return box;
}

/* ---------------------------------------------------------------- editors */

function editConnection(c, copy) {
  const d = structuredClone(c || sv.info.defaults.connection);
  if (copy) d.name += ' (copy)';
  const text = (label, k, ph, attrs = {}) => h('label.field', h('span', label), h('input.input', { value: d[k] ?? '', placeholder: ph, ...attrs, oninput: (e) => { d[k] = e.target.value; } }));
  const num = (label, k, o) => numField(label, d[k], (v) => { d[k] = v === '' ? 0 : v; }, o);
  modal({
    title: c && !copy ? `Connection: ${c.name}` : 'New SMPP connection', wide: true,
    body: h('div',
      h('div.form-grid', text('Name', 'name', 'e.g. QA gateway'), text('Host', 'host', 'smpp.example.com'), num('Port', 'port', { min: 1, max: 65535 }), text('System id', 'systemId', ''), text('Password', 'password', '', { type: 'password', autocomplete: 'new-password' }), text('System type', 'systemType', 'Usually empty')),
      h('div.form-grid', h('label.field', h('span', 'Bind as'), select([['TRX', 'Transceiver: send and receive'], ['TX', 'Transmitter: only send'], ['RX', 'Receiver: only receive']], d.bindType, (v) => { d.bindType = v; })),
        num('Binds', 'binds', { min: 1, max: 100 }), num('Additional receivers', 'rxBinds', { max: 100, hint: 'For delivery reports when you bind as transmitter.' }), num('Window', 'window', { min: 1, max: 10000, hint: 'Messages per bind that may wait for an answer.' }), num('Speed limit', 'maxTps', { suffix: '/s', hint: 'For all binds together. 0 = no limit.' })),
      h('details', h('summary', 'Timeouts, encryption and details'), h('div.form-grid',
        num('Keepalive every', 'enquireSec', { suffix: 's', hint: 'enquire_link; 0 = never' }), num('Wait for an answer', 'responseSec', { min: 1, suffix: 's' }), num('Wait for the connection', 'connectSec', { min: 1, suffix: 's' }), num('Pause between binds', 'staggerMs', { suffix: 'ms' }),
        h('label.field', h('span', 'SMPP version'), select([[0x34, '3.4'], [0x33, '3.3'], [0x50, '5.0']], d.interfaceVersion, (v) => { d.interfaceVersion = Number(v); })),
        h('label.field', h('span', 'Received data coding 0 means'), select([['gsm7', 'GSM 7-bit'], ['latin1', 'Latin-1'], ['ascii', 'ASCII']], d.alphabet || 'gsm7', (v) => { d.alphabet = v; })),
        num('Address TON', 'addrTon', { max: 7 }), num('Address NPI', 'addrNpi', { max: 18 }), text('Address range', 'addressRange', 'Usually empty')),
      checkField('Encrypt with TLS', d.tls, (v) => { d.tls = v; }), checkField('Check the TLS certificate', d.tlsVerify, (v) => { d.tlsVerify = v; }), checkField('Connect again after a break', d.reconnect !== false, (v) => { d.reconnect = v; })),
      text('Notes', 'notes', ''),
      checkField('Connect when ApiStorm starts', d.autoConnect, (v) => { d.autoConnect = v; }), checkField('This is production: ask before every message and load test', d.production, (v) => { d.production = v; })),
    actions: [{ label: 'Cancel' }, { label: 'Save', primary: true, onClick: async () => {
      let out;
      if (c && !copy) { out = (await saveOrAsk(d.name, d, (x) => api.put(`/api/smpp/connections/${c.id}`, x)))?.doc; } else { out = await api.post(`/api/smpp/connections${copy ? `?copyOf=${c.id}` : ''}`, d); sv.pick = `c:${out.id}`; }
      if (!out) return false;
      await refreshSMPP();
    } }],
  });
}

function editCentre(m) {
  const d = structuredClone(m || { ...sv.info.defaults.centre, name: 'Message centre', port: 2775, enabled: true });
  d.outcomes ||= []; d.rules ||= [];
  while (!m && sv.info.centres.some((x) => x.port === d.port)) d.port++;
  const num = (label, k, o) => numField(label, d[k], (v) => { d[k] = v === '' ? 0 : v; }, o);
  const text = (label, k, ph, attrs = {}) => h('label.field', h('span', label), h('input.input', { value: d[k] ?? '', placeholder: ph, ...attrs, oninput: (e) => { d[k] = e.target.value; } }));
  const statuses = sv.info.statuses.filter((s) => s.code).map((s) => [s.code, `${s.name}${s.meaning ? `: ${s.meaning}` : ''}`]);
  const outcomes = h('div'), rules = h('div');
  const drawOutcomes = () => {
    const total = d.outcomes.reduce((a, o) => a + (Number(o.weight) || 0), 0) || 1;
    mount(outcomes, d.outcomes.map((o, i) => h('div.out-row',
      h('input.input.mono', { value: o.value, list: 'dlr-states', 'aria-label': `State ${i + 1}`, oninput: (e) => { o.value = e.target.value.trim().toUpperCase(); } }),
      h('input.input', { type: 'number', min: 0, value: o.weight, 'aria-label': `Weight ${i + 1}`, onchange: (e) => { o.weight = Math.max(0, Number(e.target.value) || 0); drawOutcomes(); } }), h('span.muted.small', `${Math.round(o.weight / total * 1000) / 10}%`),
      h('input.input.mono', { value: o.error, placeholder: 'Error 000', 'aria-label': `Error code ${i + 1}`, oninput: (e) => { o.error = e.target.value.trim(); } }),
      h('button.icon-btn', { type: 'button', 'aria-label': `Remove state ${i + 1}`, onclick: () => { d.outcomes.splice(i, 1); drawOutcomes(); } }, '✕'))),
    h('datalist#dlr-states', ['DELIVRD', 'UNDELIV', 'EXPIRED', 'REJECTD', 'DELETED', 'UNKNOWN', 'ACCEPTD', 'ENROUTE'].map((x) => h('option', { value: x }))),
    h('button.btn.btn-sm', { type: 'button', onclick: () => { d.outcomes.push({ value: 'UNDELIV', weight: 5, error: '001' }); drawOutcomes(); } }, '+ State'));
  };
  const drawRules = () => mount(rules, d.rules.map((r, i) => h('div.rule-row',
    h('input.input.mono', { value: r.number, placeholder: '*0000', 'aria-label': `Number ${i + 1}`, oninput: (e) => { r.number = e.target.value.trim(); } }),
    select([[0, 'Accept'], ...statuses.map(([v, l]) => [v, `Refuse: ${l}`])], r.status, (v) => { r.status = Number(v); }, { 'aria-label': `Answer ${i + 1}` }),
    select([['', 'Report as above'], ['NONE', 'No report'], ...['DELIVRD', 'UNDELIV', 'EXPIRED', 'REJECTD', 'UNKNOWN'].map((x) => [x, x])], r.state || '', (v) => { r.state = v; }, { 'aria-label': `Report ${i + 1}` }),
    h('input.input.mono', { value: r.error, placeholder: 'Error', 'aria-label': `Error of rule ${i + 1}`, oninput: (e) => { r.error = e.target.value.trim(); } }),
    h('button.icon-btn', { type: 'button', 'aria-label': `Remove rule ${i + 1}`, onclick: () => { d.rules.splice(i, 1); drawRules(); } }, '✕'))),
  h('button.btn.btn-sm', { type: 'button', onclick: () => { d.rules.push({ number: '', status: 0, state: '', error: '' }); drawRules(); } }, '+ Rule'));
  drawOutcomes(); drawRules();
  modal({
    title: m ? `Message centre: ${m.name}` : 'New simulated message centre', wide: true,
    body: h('div',
      h('div.form-grid', text('Name', 'name', ''), num('Port', 'port', { min: 1, max: 65535, hint: 'In Docker use 2775 (published by docker-compose).' }), h('label.field', h('span', 'Reachable from'), select([['127.0.0.1', 'This computer only'], ['0.0.0.0', 'The whole network'], ...(d.host && !['127.0.0.1', '0.0.0.0'].includes(d.host) ? [[d.host, d.host]] : [])], d.host || '127.0.0.1', (v) => { d.host = v; })),
        text('System id', 'systemId', 'Empty: accepts everybody'), text('Password', 'password', 'Empty: accepts every password', { type: 'password', autocomplete: 'new-password' })),
      h('h3', 'Answers'), h('div.form-grid', num('Answer after', 'answerMs', { suffix: 'ms' }), num('Random extra time', 'answerJitterMs', { suffix: 'ms' }), num('Speed limit per bind', 'maxTps', { suffix: '/s', hint: 'More is refused as "throttled". 0 = no limit.' }), num('Binds per system id', 'maxBinds', { hint: '0 = no limit' }),
        num('Refuse', 'rejectPct', { max: 100, step: 0.5, suffix: '%' }), h('label.field', h('span', 'Refuse with'), select(statuses, d.rejectCode, (v) => { d.rejectCode = Number(v); }))),
      h('h3', 'Delivery reports'), checkField('Send reports when the message asks for them', d.reports !== false, (v) => { d.reports = v; }),
      h('div.form-grid', num('Report after', 'reportMs', { suffix: 'ms' }), num('Random extra time', 'reportJitterMs', { suffix: 'ms' }), h('label.field', h('span', 'Message ids'), select([['hex', 'Hexadecimal'], ['decimal', 'Decimal'], ['uuid', 'UUID'], ['mixed', 'Hexadecimal in the answer, decimal in the report']], d.ids, (v) => { d.ids = v; }))),
      h('p.muted.small', 'States of the reports, by weight'), outcomes,
      h('h3', 'Rules for certain numbers'), h('p.muted.small', '* stands for any digits, so *0000 is every number that ends with 0000. The first rule that fits is used.'), rules),
    actions: [{ label: 'Cancel' }, { label: 'Save', primary: true, onClick: async () => {
      d.rules = d.rules.filter((r) => r.number); d.outcomes = d.outcomes.filter((o) => o.value);
      const out = m ? (await saveOrAsk(d.name, d, (x) => api.put(`/api/smpp/centres/${m.id}`, x)))?.doc : await api.post('/api/smpp/centres', d);
      if (!out) return false;
      sv.pick = `m:${out.id}`;
      if (out.error) toast(out.error, 'error', 7000);
      await refreshSMPP();
    } }],
  });
}

function incomingDialog(m) {
  const ids = Object.keys(m.stats?.bound || {});
  const d = { systemId: '', from: '+4915112345678', to: '', text: 'STOP' };
  const text = (label, k, ph) => h('label.field', h('span', label), h('input.input', { value: d[k], placeholder: ph, oninput: (e) => { d[k] = e.target.value; } }));
  modal({ title: 'Message from a phone', body: h('div', h('p.muted', 'Sends a message to a connected application, as if somebody had answered.'), text('Number of the phone', 'from', ''), text('To (your number or sender)', 'to', ''), h('label.field', h('span', 'Text'), h('textarea.input', { rows: 3, value: d.text, oninput: (e) => { d.text = e.target.value; } })), ids.length > 1 ? h('label.field', h('span', 'Application'), select([['', 'Any'], ...ids], '', (v) => { d.systemId = v; })) : null),
    actions: [{ label: 'Cancel' }, { label: 'Send', primary: true, onClick: async () => { await api.post(`/api/smpp/centres/${m.id}/incoming`, d); toast('Sent to the application', 'ok'); } }] });
}

function drawCentre() {
  sv.els.list = h('div');
  mount(sv.els.body, h('div.row-gap', h('h3', 'Messages that arrived'), h('span.spacer'), h('input.input.filter', { type: 'search', placeholder: 'Number or text', 'aria-label': 'Filter messages', value: sv.find || '', oninput: (e) => { sv.find = e.target.value; drawMessages(); } })), sv.els.list);
  drawMessages();
}

function drawMessages() {
  if (!sv.els.list || !centre()) return;
  const q = (sv.find || '').toLowerCase();
  const l = (sv.messages || []).filter((x) => !q || `${x.to} ${x.from} ${x.text}`.toLowerCase().includes(q)).slice(0, 200);
  mount(sv.els.list, l.length ? h('div.table-scroll', h('table.table', h('thead', h('tr', ['Time', 'Account', 'From', 'To', 'Text', 'Parts', 'Answer', 'Report'].map((x) => h('th', x)))), h('tbody', l.map((x) => h('tr', h('td.mono.small', time(x.at)), h('td', x.systemId), h('td', x.from), h('td.mono', x.to), h('td.msg-text', { dir: 'auto' }, x.text), h('td', `${x.parts} × ${x.encoding}`, x.missing ? h('div.bad.small', `${x.missing} missing`) : null),
    h('td.small', x.status), h('td', x.report ? h(`span.status-pill.sm.${good(x.report) ? 'st-2' : 'st-5'}`, x.report) : h('span.muted', '–'))))))) : h('p.muted', q ? 'No message fits.' : 'Nothing arrived yet. Point your application to the address above.'));
}

function demoDialog() {
  const free = (p, used) => { while (used.includes(p)) p++; return p; };
  const d = { api: true, port: free(2775, sv.info.centres.map((c) => c.port)), apiPort: 7100 };
  attempt(async () => {
    d.apiPort = free(7100, (await api.get('/api/mocks')).map((m) => m.port));
    modal({ title: 'Quick setup', body: h('div', h('p', 'Creates a simulated message centre and a connection to it. Nothing leaves this server.'), numField('Port of the message centre', d.port, (v) => { d.port = v; }, { min: 1, max: 65535 }),
      checkField('Also the whole way of a message', d.api, (v) => { d.api = v; }), h('p.muted.small', 'A mock SMS API that sends over this connection, a collection, and a test that checks every step: API call, SMPP message, delivery report, callback. Use it as a pattern for your own application.'), numField('Port of the mock SMS API', d.apiPort, (v) => { d.apiPort = v; }, { min: 1, max: 65535 })),
    actions: [{ label: 'Cancel' }, { label: 'Create', primary: true, onClick: async () => {
      const out = await api.post('/api/smpp/demo', d);
      sv.pick = `c:${out.connection.id}`;
      const bad = out.centre.error || out.mock?.error;
      toast(bad || (d.api ? 'Ready. The test "Message delivery, end to end" is in "Compare & tests".' : 'Ready. Send your first message. Numbers ending in 000000 are refused, 111111 are not delivered.'), bad ? 'error' : 'ok', 7000);
      await refreshSMPP();
      if (d.api) await loadWorkspace();
    } }] });
  });
}
