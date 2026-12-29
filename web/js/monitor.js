/* Live traffic of everything that runs through this server: load tests, received callbacks, mock servers. */
import { h, mount, select, segmented, confirmDialog, promptDialog, toast, fmtNum, statusClass, storageGet, storageSet } from './dom.js';
import { api } from './api.js';
import { state, canEdit } from './state.js';
import { TimeChart, Gauge } from './chart.js';

const COLORS = [1, 2, 3, 4, 5, 6, 7, 8].map((n) => `--series-${n}`);
const RANGES = [[60, '1 min'], [300, '5 min'], [900, '15 min']];
const mo = { el: null, flows: new Map(), order: [], gauges: new Map(), chart: null, view: { range: 300, type: 'line', what: 'all', hidden: [], scale: {}, ...storageGet('apistorm.monitor', {}) } };
const keep = () => storageSet('apistorm.monitor', mo.view);

export function initMonitor(root) { mo.el = root; }

const color = (source) => { if (!mo.order.includes(source)) mo.order.push(source); return COLORS[mo.order.indexOf(source)]; };

export async function refreshMonitor() {
  const { flows } = await api.get('/api/traffic');
  for (const f of flows) color(f.source); // keeps its colour, whatever else comes and goes
  mo.flows = new Map(flows.map((f) => [f.source, f]));
  render();
}

/** One more second. Quiet seconds are not sent, so gaps are filled with zeros. */
export function onTraffic({ flows }) {
  let fresh = false;
  for (const f of flows) {
    const old = mo.flows.get(f.source);
    if (!old) { fresh = true; continue; }
    const gap = Math.min(900, Math.max(0, f.at - old.at - 1));
    const add = (a, b) => [...a, ...Array(gap).fill(0), ...b].slice(-900);
    mo.flows.set(f.source, { ...f, perSecond: add(old.perSecond, f.perSecond), perSecondFailed: add(old.perSecondFailed, f.perSecondFailed) });
  }
  if (state.view !== 'monitor') return;
  if (fresh) refreshMonitor().catch(() => {}); else update();
}

async function reset(source, name) {
  if (!(await confirmDialog(source ? `Set the numbers of "${name}" back to zero?` : 'Set all numbers and charts on this page back to zero? Running tests and saved results do not change.', { okLabel: 'Reset', title: 'Reset statistics' }))) return;
  try { await api.post('/api/traffic/reset', { source }); await refreshMonitor(); } catch (e) { toast(e.message, 'error'); }
}

function render() {
  if (!mo.el) return;
  mo.chart?.destroy();
  mo.gauges.clear();
  const flows = [...mo.flows.values()], shown = flows.filter((f) => !mo.view.hidden.includes(f.source));
  if (!flows.length) {
    mount(mo.el, h('div.monitor', h('div.runs-head', h('h2', 'Monitor')), h('div.empty', h('p', 'No traffic yet.'), h('p.muted', 'Requests of load tests, received callbacks and requests to mock servers appear here every second.'))));
    return;
  }
  const cards = shown.map((f) => {
    const g = new Gauge({ title: f.name, unit: '/s', scale: mo.view.scale[f.source] || 0, onScale: async () => {
      const v = await promptDialog(`Scale of ${f.name}`, String(mo.view.scale[f.source] || ''), { label: 'Highest value on the dial (empty: adapts by itself)', okLabel: 'Set' });
      if (v == null) return;
      mo.view.scale[f.source] = Math.max(0, Number(v) || 0); keep(); render();
    } });
    if (canEdit()) g.tools.append(h('button.icon-btn', { type: 'button', title: 'Reset', 'aria-label': `Reset ${f.name}`, onclick: () => reset(f.source, f.name) }, '↺'));
    g.tools.append(h('button.icon-btn', { type: 'button', title: 'Hide', 'aria-label': `Hide ${f.name}`, onclick: () => { mo.view.hidden.push(f.source); keep(); render(); } }, '✕'));
    const info = h('div.flow-info');
    g.el.append(info);
    mo.gauges.set(f.source, { g, info });
    return g.el;
  });
  mo.chart = new TimeChart({ title: 'Requests per second', series: [], type: mo.view.type, height: 240, tFormat: (t) => new Date(t * 1000).toLocaleTimeString() });
  mo.chart.tools.append(
    select([['all', 'All requests'], ['bad', 'Failed only']], mo.view.what, (v) => { mo.view.what = v; keep(); update(); }, { 'aria-label': 'What to show' }),
    segmented([['line', 'Line'], ['area', 'Area'], ['stacked-bar', 'Stacked']], mo.view.type, (v) => { mo.view.type = v; keep(); mo.chart.setType(v); }, { label: 'Chart type' }));
  mount(mo.el, h('div.monitor',
    h('div.runs-head', h('h2', 'Monitor'), h('span.spacer'),
      segmented(RANGES.map(([v, l]) => [String(v), l]), String(mo.view.range), (v) => { mo.view.range = Number(v); keep(); update(); }, { label: 'Time range' }),
      mo.view.hidden.length ? h('button.btn', { type: 'button', onclick: () => { mo.view.hidden = []; keep(); render(); } }, `Show hidden (${mo.view.hidden.length})`) : null,
      canEdit() ? h('button.btn', { type: 'button', onclick: () => reset('') }, '↺ Reset all') : null),
    h('div.gauges', cards), mo.chart.el,
    h('p.muted.small', 'For long-term monitoring, Prometheus can read ', h('code', '/metrics'), '; a Grafana dashboard is included in the Docker setup.')));
  update();
}

function update() {
  const shown = [...mo.flows.values()].filter((f) => !mo.view.hidden.includes(f.source));
  const now = Math.floor(Date.now() / 1000), from = now - mo.view.range;
  const rows = new Map();
  for (let t = from + 1; t < now; t++) rows.set(t, { t });
  shown.forEach((f) => {
    const list = mo.view.what === 'bad' ? f.perSecondFailed : f.perSecond;
    for (const r of rows.values()) r[f.source] = 0;
    list.forEach((v, i) => { const r = rows.get(f.at - list.length + 1 + i); if (r) r[f.source] = v; });
    const c = mo.gauges.get(f.source);
    if (!c) return;
    const idle = now - f.at > 3;
    c.g.set({ value: idle ? 0 : f.rps, peak: f.peak });
    const pct = f.total ? f.failed / f.total * 100 : 0;
    mount(c.info, h('span', h('b', fmtNum(f.total)), ' in total'), h(`span${pct ? '.bad' : ''}`, h('b', `${fmtNum(pct, 2)}%`), ' failed'),
      Object.entries(f.status).sort((a, b) => b[1] - a[1]).slice(0, 4).map(([s, n]) => h(`span.status-pill.sm.${statusClass(Number(s))}`, `${Number(s) || 'no reply'}: ${fmtNum(n)}`)));
  });
  mo.chart.setSeries(shown.filter((f) => color(f.source)).map((f) => ({ key: f.source, label: f.name, color: color(f.source) })));
  mo.chart.setData([...rows.values()]);
}
setInterval(() => { if (state.view === 'monitor' && mo.chart) update(); }, 1000);
