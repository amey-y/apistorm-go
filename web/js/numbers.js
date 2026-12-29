/* Number generator: test files for campaigns, and test data for load tests. Also lists all generated files. */
import { h, mount, toast, confirmDialog, promptDialog, select, segmented, numField, checkField, debounce, fmtNum, fmtBytes, fmtTime, storageGet, storageSet, readFileText } from './dom.js';
import { api } from './api.js';
import { state, emit, canEdit } from './state.js';

const nv = { el: null, info: null, presets: [], jobs: [], s: null, turn: 0, open: new Set(), summaries: new Map(), els: {} };
const attempt = async (fn) => { try { return await fn(); } catch (e) { toast(e.message, 'error', 7000); return null; } };
const words = (s) => String(s || '').split(/[\s,;]+/).filter(Boolean);
const num = (v) => (v === '' || v == null ? undefined : Number(v));
const plural = (n, word) => `${fmtNum(n)} ${word}${n === 1 ? '' : 's'}`;
const TYPES = [['name', 'Full name'], ['first_name', 'First name'], ['last_name', 'Last name'], ['number', 'Whole number'], ['amount', 'Amount'], ['date', 'Date'], ['otp', 'OTP'], ['url', 'URL'], ['text', 'Fixed text'], ['list', 'Pick from list'], ['seq', 'Sequence number'], ['uuid', 'Unique ID']];
const LISTS = [['opt_out', 'Opt-out'], ['blacklist', 'Blacklist']];
const BAD = [['invalid', 'Invalid numbers'], ['duplicate', 'Duplicates'], ['blank', 'Blank numbers'], ['content', 'Bad content']];

/** Settings of a new definition; the same format as the files of the stand-alone generator. */
const fresh = () => ({ count: 1000, countries: [{ code: '91' }], prefixes: [], length: 10, mode: 'random', style: '', layout: 'numbers', phone_header: 'phone_number', message_header: 'message', template_header: 'template_id', template_order: 'rotate',
  templates: [{ id: 'TPL001', text: 'Hi {first_name}, your OTP is {otp}. Valid for 10 minutes.' }], columns: [], bad: {}, opt_out: {}, blacklist: {}, formats: ['csv'], delimiter: ',', exclude: [] });
const complete = (s) => { const d = { ...fresh(), ...structuredClone(s) }; for (const k of ['bad', 'opt_out', 'blacklist']) d[k] = { ...d[k] }; if (!d.templates?.length) d.templates = fresh().templates; for (const k of ['countries', 'prefixes', 'columns', 'exclude']) d[k] ||= []; return d; };

export function initNumbers(root) { nv.el = root; }

export async function refreshNumbers() {
  const [info, presets, jobs] = await Promise.all([api.get('/api/generator'), api.get('/api/generator/presets'), api.get('/api/files')]);
  Object.assign(nv, { info, presets, jobs });
  nv.s ||= complete(storageGet('apistorm.numbers', {}));
  render();
}

export const onFiles = debounce(async () => {
  if (state.view !== 'numbers') return;
  const jobs = await attempt(() => api.get('/api/files'));
  if (jobs) { nv.jobs = jobs; drawJobs(); }
}, 150);
setInterval(() => { if (state.view === 'numbers' && nv.jobs.some((j) => j.status === 'running' || j.status === 'queued')) onFiles(); }, 700);

/** What goes to the server: without fields that do not apply. */
function spec() {
  const s = structuredClone(nv.s);
  if (s.layout !== 'message') for (const k of ['templates', 'sms_limits', 'template_order', 'message_header', 'template_header']) delete s[k];
  if (s.mode !== 'sequential') delete s.start;
  s.countries = s.countries.map((c) => ({ code: c.code, prefixes: c.prefixes?.length ? c.prefixes : undefined, length: c.length || undefined, weight: c.weight || undefined }));
  return s;
}

/* ------------------------------------------------------------------- form */

function render() {
  if (!nv.el) return;
  nv.els = { form: h('div.num-form'), preview: h('div', { 'aria-live': 'polite' }), jobs: h('div') };
  mount(nv.el, h('div.numbers',
    h('div.runs-head', h('h2', 'Test numbers'), h('span.spacer'),
      select([['', nv.presets.length ? 'Load a preset…' : 'No presets yet'], ...nv.presets.map((p) => [p.id, p.name])], nv.preset || '', (v) => { nv.preset = v; const p = nv.presets.find((x) => x.id === v); if (p) { nv.s = complete(p.spec); keep(); render(); } }, { 'aria-label': 'Presets' }),
      canEdit() ? [h('button.btn', { type: 'button', onclick: savePreset }, 'Save preset'), nv.presets.some((p) => p.id === nv.preset) ? h('button.btn', { type: 'button', onclick: deletePreset }, 'Delete preset') : null, h('button.btn', { type: 'button', onclick: () => { nv.s = complete({}); nv.preset = ''; keep(); render(); } }, 'New')] : null),
    h('p.info-box.small', h('span', h('b', 'For testing only. '), 'Generated numbers can belong to real people. Send them to a simulated message centre or a mock, never to a live gateway.')),
    h('div.num-cols', nv.els.form, h('aside', h('section.card', h('h3', 'Preview'), nv.els.preview,
      canEdit() ? h('div.row-gap', nv.els.go = h('button.btn.btn-primary', { type: 'button', onclick: generate }, 'Create files'), h('button.btn', { type: 'button', title: 'Every message of the load test takes the next row: {{number}}, {{text}} and the names of the columns', onclick: () => emit('loadtest:data', spec()) }, 'Use in a load test')) : null),
    h('section.card', h('h3', 'Files'), h('p.muted.small', nv.info.retentionDays ? `Deleted after ${plural(nv.info.retentionDays, 'day')}, unless you keep them.` : 'Kept until you delete them.'), nv.els.jobs)))));
  drawForm(); drawJobs();
}

const keep = () => storageSet('apistorm.numbers', { ...nv.s, exclude: [] });
const changed = () => { keep(); preview(); };

function drawForm() {
  const s = nv.s;
  const set = (k) => (v) => { s[k] = v; changed(); };
  const text = (label, k, ph, hint) => h('label.field', h('span', label), h('input.input', { value: s[k] ?? '', placeholder: ph, oninput: (e) => set(k)(e.target.value) }), hint ? h('span.muted.small', hint) : null);
  const choice = (label, k, options, redraw) => h('label.field', h('span', label), select(options, s[k] || '', (v) => { set(k)(v); if (redraw) drawForm(); }));
  const pct = (o, k, label) => numField(label, o[k] || 0, (v) => { o[k] = v || 0; changed(); }, { max: 100, step: 0.1, suffix: '%' });
  const details = (title, open, ...kids) => h('details', { open }, h('summary', title), ...kids);
  const countries = h('div');
  const drawCountries = () => mount(countries, h('table.table', h('thead', h('tr', ['Code', 'Prefixes', 'Length', 'Share'].map((x) => h('th', x)))), h('tbody', s.countries.map((c) => h('tr', h('td.mono', `+${c.code}`),
    h('td', h('input.input.mono', { value: (c.prefixes || []).join(', '), placeholder: 'Same as above', 'aria-label': `Prefixes for +${c.code}`, oninput: (e) => { c.prefixes = words(e.target.value); changed(); } })),
    h('td', h('input.input', { type: 'number', value: c.length || '', placeholder: 'Same', 'aria-label': `Length for +${c.code}`, oninput: (e) => { c.length = num(e.target.value); changed(); } })),
    h('td', h('input.input', { type: 'number', value: c.weight || '', placeholder: '1', 'aria-label': `Share for +${c.code}`, oninput: (e) => { c.weight = num(e.target.value); changed(); } })))))), h('p.muted.small', 'Shares are relative: 3 and 1 means 75% and 25%.'));
  drawCountries();
  mount(nv.els.form,
    h('section.card', h('h3', 'Numbers'), h('div.form-grid',
      numField('How many rows', s.count, (v) => set('count')(v || 0), { min: 1, max: nv.info.maxCount }),
      h('label.field', h('span', 'Country codes'), h('input.input.mono', { value: s.countries.map((c) => c.code).filter(Boolean).join(', '), placeholder: '91, 1, 44', oninput: (e) => { const old = new Map(s.countries.map((c) => [c.code, c])); s.countries = [...new Set(words(e.target.value).map((c) => c.replace(/^\+/, '')))].map((code) => old.get(code) || { code }); drawCountries(); changed(); } })),
      h('label.field', h('span', 'Prefixes (optional)'), h('input.input.mono', { value: s.prefixes.join(', '), placeholder: '98, 77, 9012', oninput: (e) => set('prefixes')(words(e.target.value)) })),
      numField('Length', s.length, (v) => set('length')(num(v)), { min: 4, max: 15, hint: 'With the prefix, without the country code.' }),
      choice('Order', 'mode', [['random', 'Random'], ['sequential', 'One after the other']], true), choice('Written as', 'style', [['', '919812345678'], ['+', '+919812345678'], ['00', '00919812345678']]),
      s.mode === 'sequential' ? numField('Start at', s.start || 0, (v) => set('start')(v || 0)) : null),
    details('Settings per country', s.countries.some((c) => c.prefixes?.length || c.length || c.weight), countries),
    details('Exclusions, seed and leading zeros', !!(s.seed || s.leading_zero || s.exclude.length),
      h('label.field', h('span', 'Numbers that must never appear, with country code'), h('textarea.input.mono', { rows: 3, placeholder: 'One per line', value: s.exclude.join('\n'), oninput: (e) => set('exclude')(e.target.value.split(/[\n,;]+/).map((x) => x.trim()).filter(Boolean)) })),
      h('label.btn.btn-sm', 'Load from a file', h('input', { type: 'file', accept: '.txt,.csv', hidden: true, onchange: (e) => attempt(async () => { const t = await readFileText(e.target.files[0]); s.exclude = [...new Set([...s.exclude, ...(t.match(/\+?\d[\d ()-]{5,}\d/g) || []).map((x) => x.replace(/\D/g, ''))])]; changed(); drawForm(); toast(`${fmtNum(s.exclude.length)} numbers are excluded`, 'ok'); }) })),
      h('div.form-grid', numField('Seed', s.seed || '', (v) => set('seed')(num(v)), { hint: 'The same seed and settings give the same rows. Empty: different every time.' })), checkField('Allow numbers that start with 0 when no prefix is set', s.leading_zero, set('leading_zero')))),

    h('section.card', h('h3', 'Columns'), segmented([['numbers', 'Only numbers'], ['message', 'Message and template id'], ['variables', 'Variables']], s.layout, (v) => { set('layout')(v); drawForm(); }, { label: 'Layout' }),
      h('div.form-grid', text('Header of the number', 'phone_header', 'phone_number'), s.layout === 'message' ? [text('Header of the message', 'message_header', 'message'), text('Header of the template id', 'template_header', 'template_id'), choice('Use messages', 'template_order', [['rotate', 'In turn'], ['random', 'At random']])] : null),
      checkField('Header row', s.include_header !== false, set('include_header')), s.layout === 'message' ? messages(s) : null, columns(s)),

    h('section.card', h('h3', 'Bad data'), h('p.muted.small', 'Replaces this share of the rows with mistakes, to test the import of your application. A separate file lists each one.'), h('div.form-grid', BAD.map(([k, l]) => pct(s.bad, k, l)))),
    h('section.card', h('h3', 'Opt-out and blacklist'), h('p.muted.small', 'Separate files with numbers your application must not write to. Import them first, then the campaign.'), h('div.form-grid', LISTS.flatMap(([k, l]) => [pct(s[k], 'percent', `${l} of the campaign`), numField(`${l}: additional numbers`, s[k].extra || 0, (v) => { s[k].extra = v || 0; changed(); }, { hint: 'Not in the campaign' })]))),

    h('section.card', h('h3', 'Files'), h('div.row-gap', ['csv', 'xlsx', 'xls'].map((f) => checkField(f.toUpperCase(), s.formats.includes(f), (v) => set('formats')(['csv', 'xlsx', 'xls'].filter((x) => (x === f ? v : s.formats.includes(x))))))),
      h('div.form-grid', text('File name (optional)', 'file_name', 'numbers_date_time'), numField('Rows per file', s.rows_per_file || '', (v) => set('rows_per_file')(num(v)), { min: 1, hint: 'Empty: as many as fit. Excel files always split at their own limits.' })),
      checkField('File with the expected results, to compare with your import and send reports', s.summary !== false, set('summary')),
      details('CSV and Excel options', !!(s.bom || s.excel_numeric || (s.delimiter && s.delimiter !== ',')), h('div.form-grid', choice('CSV separator', 'delimiter', [[',', 'Comma'], [';', 'Semicolon'], ['\t', 'Tab'], ['|', 'Pipe']])), checkField('UTF-8 marker, so that Excel shows other scripts correctly', s.bom, set('bom')), checkField('Store phone numbers as numbers, not text, in Excel files', s.excel_numeric, set('excel_numeric')))));
  preview();
}

function messages(s) {
  return h('div', h('h4', 'Messages'), s.templates.map((t, i) => h('div.tpl-row',
    h('input.input.mono', { value: t.id, placeholder: 'Template id', 'aria-label': `Template id ${i + 1}`, oninput: (e) => { t.id = e.target.value; changed(); } }),
    h('textarea.input', { rows: 2, dir: 'auto', value: t.text, 'aria-label': `Message ${i + 1}`, oninput: (e) => { t.text = e.target.value; changed(); } }),
    h('button.icon-btn', { type: 'button', disabled: s.templates.length === 1, 'aria-label': `Remove message ${i + 1}`, onclick: () => { s.templates.splice(i, 1); changed(); drawForm(); } }, '✕'))),
  h('div.row-gap', h('button.btn.btn-sm', { type: 'button', onclick: () => { s.templates.push({ id: `TPL${String(s.templates.length + 1).padStart(3, '0')}`, text: '' }); changed(); drawForm(); } }, '+ Message'),
    select([['', '+ Sample in another language…'], ...nv.info.languages.flatMap((l) => l.samples.map((_x, i) => [`${l.code}:${i}`, `${l.name} ${i + 1}`]))], '', (v) => { if (!v) return; const [code, i] = v.split(':'); s.templates.push({ id: `TPL${String(s.templates.length + 1).padStart(3, '0')}`, text: nv.info.languages.find((l) => l.code === code).samples[i] }); changed(); drawForm(); }, { 'aria-label': 'Add a sample message' })),
  checkField('Fill up messages to the exact SMS limits, to test how parts are counted (160, 161, 306, 307 …)', s.sms_limits, (v) => { s.sms_limits = v; changed(); }),
  h('p.muted.small', 'Placeholders: ', h('code', '{name} {first_name} {number} {otp} {otp:4} {amount} {int} {date} {time} {url} {seq} {uuid}'), '. Names in another language: ', h('code', '{name:hi}'), '. Anything else in braces stays as typed.'));
}

function columns(s) {
  const min = s.layout === 'variables' ? 2 : 0;
  while (s.columns.length < min) s.columns.push({ header: '', type: s.columns.length ? 'amount' : 'name' });
  const input = (c, k, ph, label, attrs = {}) => h('input.input', { value: c[k] ?? '', placeholder: ph, 'aria-label': label, ...attrs, oninput: (e) => { c[k] = attrs.type === 'number' ? num(e.target.value) : e.target.value; changed(); } });
  const options = (c) => {
    const n = { type: 'number', step: 'any' };
    switch (c.type) {
      case 'name': case 'first_name': case 'last_name': return select([['', 'English'], ['any', 'Several languages'], ...nv.info.languages.map((l) => [l.code, l.name])], c.lang || '', (v) => { c.lang = v; changed(); }, { 'aria-label': 'Language' });
      case 'number': case 'amount': return [input(c, 'min', c.type === 'number' ? 'From 1' : 'From 100', 'Minimum', n), input(c, 'max', c.type === 'number' ? 'To 1000' : 'To 10000', 'Maximum', n)];
      case 'date': return [select(['YYYY-MM-DD', 'DD/MM/YYYY', 'MM/DD/YYYY', 'DD-MMM-YYYY'], c.value || 'YYYY-MM-DD', (v) => { c.value = v; changed(); }, { 'aria-label': 'Date format' }), input(c, 'min', 'From day 0', 'Earliest, in days from today', n), input(c, 'max', 'To day 30', 'Latest, in days from today', n)];
      case 'otp': return input(c, 'length', '6 digits', 'Digits', n);
      case 'seq': return input(c, 'length', 'Digits (optional)', 'Digits', n);
      case 'url': return input(c, 'value', 'https://example.com/', 'Base URL');
      case 'text': return input(c, 'value', 'Text, placeholders allowed', 'Text');
      case 'list': return h('input.input', { value: (c.values || []).join(' | '), placeholder: 'gold | silver | bronze', 'aria-label': 'Values', oninput: (e) => { c.values = e.target.value.split('|').map((x) => x.trim()).filter(Boolean); changed(); } });
      default: return null;
    }
  };
  return h('div', h('h4', min ? 'Variables (2 to 10)' : 'More columns (optional)'), s.columns.map((c, i) => h('div.col-row',
    input(c, 'header', `var${i + 1}`, `Header of column ${i + 1}`), select(TYPES, c.type, (v) => { s.columns[i] = { header: c.header, type: v }; changed(); drawForm(); }, { 'aria-label': `Type of column ${i + 1}` }), h('div.col-opts', options(c)),
    h('button.icon-btn', { type: 'button', disabled: s.columns.length <= min, 'aria-label': `Remove column ${i + 1}`, onclick: () => { s.columns.splice(i, 1); changed(); drawForm(); } }, '✕'))),
  h('button.btn.btn-sm', { type: 'button', disabled: s.columns.length >= 10, onclick: () => { s.columns.push({ header: '', type: 'name' }); changed(); drawForm(); } }, '+ Column'));
}

/* ---------------------------------------------------------------- preview */

const preview = debounce(async () => {
  const turn = ++nv.turn, el = nv.els.preview;
  if (!canEdit()) { mount(el, h('p.muted', 'Your role can download files, but not create them.')); return; }
  let p;
  try { p = await api.post('/api/generator/preview', spec()); } catch (e) {
    if (turn === nv.turn) { mount(el, h('div.error-box', e.message)); nv.els.go.disabled = true; }
    return;
  }
  if (turn !== nv.turn) return;
  nv.els.go.disabled = !p.fits;
  const cell = (v) => (v === '' ? h('td.muted', 'empty') : h('td', { title: v, dir: 'auto' }, v));
  const problems = BAD.filter(([k]) => p.problems?.[k]);
  mount(el,
    p.fits ? null : h('div.error-box', `Not enough disk space: about ${fmtBytes(p.bytes)} needed, ${fmtBytes(p.free_bytes)} free.`),
    h('div.table-scroll', h('table.table.sample', h('thead', h('tr', p.headers.map((x) => h('th', x)), p.sms ? h('th', 'SMS') : null)), h('tbody', p.rows.map((r, i) => h('tr', r.map(cell), p.sms ? h('td.small', `${plural(p.sms[i].parts, 'part')}, ${p.sms[i].units} ${p.sms[i].unicode ? 'Unicode' : 'GSM-7'}`) : null))))),
    p.sms_parts ? h('p.small', `All messages together: about ${plural(p.sms_parts, 'SMS part')}.`) : null,
    !nv.s.seed && nv.s.mode === 'random' ? h('p.muted.small', 'An example: without a seed, the files get other random numbers.') : null,
    h('table.table', h('tbody', (p.files || []).map((f) => h('tr', h('td', `${f.kind ? `${LISTS.find(([k]) => k === f.kind)?.[1] || f.kind}, ` : ''}${f.format.toUpperCase()}`), h('td.num', plural(f.files, 'file')), h('td.num', plural(f.rows, 'row')), h('td.num', `about ${fmtBytes(f.bytes)}`))))),
    problems.length ? h('p.small', 'Mistakes: ', problems.map(([k, l]) => `${fmtNum(p.problems[k])} ${l.toLowerCase()}`).join(', '), '.') : null,
    (p.warnings || []).map((w) => h('p.small.warn-text', w)));
}, 300);

const generate = () => attempt(async () => { const j = await api.post('/api/generator/generate', spec()); nv.jobs = [j, ...nv.jobs.filter((x) => x.id !== j.id)]; drawJobs(); });

async function savePreset() {
  const name = await promptDialog('Save as preset', nv.presets.find((p) => p.id === nv.preset)?.name || '', { label: 'Name', okLabel: 'Save' });
  if (!name) return;
  const old = nv.presets.find((p) => p.name === name);
  await attempt(async () => { const saved = old ? await api.put(`/api/generator/presets/${old.id}`, { ...old, spec: spec() }) : await api.post('/api/generator/presets', { name, spec: spec() }); nv.preset = saved.id; toast('Preset saved', 'ok', 1500); await refreshNumbers(); });
}

async function deletePreset() {
  const p = nv.presets.find((x) => x.id === nv.preset);
  if (!p || !(await confirmDialog(`Delete the preset "${p.name}"?`, { danger: true, okLabel: 'Delete' }))) return;
  await attempt(async () => { await api.del(`/api/generator/presets/${p.id}`); await refreshNumbers(); });
}

/* ------------------------------------------------------------------ files */

const COUNTS = [['valid', 'Valid'], ['invalid', 'Invalid'], ['duplicate', 'Duplicate'], ['blank', 'Blank'], ['opted_out', 'Opted out'], ['blacklisted', 'Blacklisted'], ['to_send', 'To send'], ['to_send_bad_content', 'Bad content'], ['sms_parts', 'SMS parts']];

function summary(j) {
  const body = h('div');
  const fill = () => attempt(async () => {
    if (!nv.summaries.has(j.id)) nv.summaries.set(j.id, (await api.get(`/api/files/${j.id}/summary`)).groups);
    const groups = nv.summaries.get(j.id), all = groups[0];
    const rows = groups.filter((g) => g === all || g.group === 'country' || g.group === 'template').slice(0, 50), cols = COUNTS.filter(([k]) => rows.some((g) => g[k]));
    mount(body, h('p.small', 'What your application should show after the import: ', h('b', plural(all.to_send, 'message')), ' to send', all.sms_parts === undefined ? '' : [' in ', h('b', plural(all.sms_parts, 'SMS part'))], `, ${fmtNum(all.rows - all.to_send)} rows left out.`),
      h('div.table-scroll', h('table.table', h('thead', h('tr', h('th', ''), cols.map(([, t]) => h('th.num', t)))), h('tbody', rows.map((g) => h('tr', h('td', g === all ? 'All' : g.item || '(no id)'), cols.map(([k]) => h('td.num', fmtNum(g[k] || 0)))))))));
  });
  const open = nv.open.has(j.id);
  if (open) fill();
  return h('details', { open, ontoggle: (e) => { nv.open[e.target.open ? 'add' : 'delete'](j.id); if (e.target.open && !body.firstChild) fill(); } }, h('summary', 'Expected results'), body);
}

function drawJobs() {
  if (!nv.els.jobs) return;
  const act = (path, body) => attempt(async () => { await api.post(path, body); onFiles(); });
  mount(nv.els.jobs, nv.jobs.length ? nv.jobs.map((j) => {
    const path = `/api/files/${j.id}`, busy = j.status === 'running' || j.status === 'queued', messages = j.layout === 'messages';
    return h('div.job', { dataset: { id: j.id } },
      h('div.row-gap', h('b', j.name), h(`span.run-status.${busy ? 'rs-running' : j.status === 'done' || j.status === 'completed' ? 'rs-completed' : 'rs-failed'}`, busy && !messages ? `${j.status} ${Math.floor(j.progress <= 1 ? j.progress * 100 : j.progress)}%` : j.status)),
      h('div.muted.small', `${fmtTime(j.created)} · ${messages ? 'messages of a load test' : plural(j.count, 'row')}${j.bytes ? ` · ${fmtBytes(j.bytes)}` : ''}${j.expired ? ' · files deleted' : j.keep ? ' · kept' : j.expires ? ` · until ${fmtTime(j.expires)}` : ''}`),
      j.error ? h('p.bad.small', j.error) : null,
      j.expired || busy ? null : h('div.file-list', j.files.slice(0, 12).map((f) => h('a.small', { href: `${path}/download/${encodeURIComponent(f.name)}` }, `⇩ ${f.name}`, h('span.muted', ` ${plural(f.rows, 'row')}, ${fmtBytes(f.size)}`))), j.files.length > 12 ? h('span.muted.small', `and ${j.files.length - 12} more, all in the ZIP file`) : null),
      !busy && !messages && j.files?.some((f) => f.kind === 'expected') ? summary(j) : null,
      h('div.row-gap', !busy && !j.expired && j.files.length > 1 ? h('a.btn.btn-sm', { href: `${path}/zip` }, 'All as ZIP') : null,
        !canEdit() ? null : busy ? (messages ? null : h('button.btn.btn-sm', { type: 'button', onclick: () => act(`${path}/cancel`) }, 'Cancel')) : [
          messages ? null : h('button.btn.btn-sm', { type: 'button', title: 'Load these settings into the form', onclick: () => attempt(async () => { nv.s = complete(await api.get(`${path}/spec`)); keep(); render(); }) }, 'Edit again'),
          j.expired ? null : h('button.btn.btn-sm', { type: 'button', onclick: () => act(`${path}/keep`, { keep: !j.keep }) }, j.keep ? 'Allow cleanup' : 'Keep'),
          h('button.btn.btn-sm.btn-danger', { type: 'button', 'aria-label': `Delete ${j.name}`, onclick: async () => { if (await confirmDialog(`Delete "${j.name}" and its files?`, { danger: true, okLabel: 'Delete' })) await attempt(async () => { await api.del(path); onFiles(); }); } }, 'Delete')]));
  }) : h('p.muted', 'No files yet.'));
}
