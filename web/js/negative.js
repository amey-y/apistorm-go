/* Negative tests: wrong variants of correct requests, to see whether the API refuses them. */
import { h, mount, modal, toast, checkField, fmtNum, storageGet, storageSet } from './dom.js';
import { api } from './api.js';
import { emit, activeEnvId, loadWorkspace } from './state.js';
import { targetPicker, startTest, loadLists, knownTargets, refreshTests } from './tests.js';

/** source: { request, collectionId } for one request, saved or not, or { collectionId, requestIds } for saved ones. */
export async function negativeDialog(source, name) {
  let out;
  try {
    [out] = await Promise.all([api.post('/api/tests/negative', { ...source, environmentId: activeEnvId() }), loadLists()]);
  } catch (e) { toast(e.message, 'error', 7000); return; }
  const targets = new Set(knownTargets().map((t) => t.id));
  const saved = storageGet('apistorm.compare', { targetIds: [] });
  const d = { compare: '', targetIds: (saved.targetIds || []).filter((id) => targets.has(id)), noise: 'off' };
  const chosen = new Set(out.cases.map((c) => c.requestId));
  const byRequest = Map.groupBy(out.cases, (c) => c.source);
  const names = new Map(out.collection.requests.map((r) => [r.id, r.folder]));
  const list = h('div.neg-list'), count = h('b');

  const draw = () => {
    count.textContent = `${fmtNum(chosen.size)} of ${fmtNum(out.cases.length)} requests selected`;
    mount(list, out.kinds.map(([kind, label]) => {
      const l = out.cases.filter((c) => c.kind === kind);
      if (!l.length) return null;
      const on = l.filter((c) => chosen.has(c.requestId)).length;
      const all = h('input', { type: 'checkbox', checked: on === l.length, 'aria-label': `All: ${label}`, onclick: (e) => e.stopPropagation(), onchange: (e) => { l.forEach((c) => (e.target.checked ? chosen.add(c.requestId) : chosen.delete(c.requestId))); draw(); } });
      all.indeterminate = on > 0 && on < l.length;
      return h('details', { open: opened.has(kind), ontoggle: (e) => { if (e.target.open) opened.add(kind); else opened.delete(kind); } },
        h('summary', all, ' ', label, h('span.badge', on === l.length ? l.length : `${on} of ${l.length}`)),
        l.map((c) => h('label.check', h('input', { type: 'checkbox', checked: chosen.has(c.requestId), onchange: (e) => { if (e.target.checked) chosen.add(c.requestId); else chosen.delete(c.requestId); draw(); } }),
          h('span', byRequest.size > 1 ? h('span.muted', `${names.get(c.requestId)}: `) : null, c.name, c.guess ? h('span.badge', { title: 'No description says that this must be refused' }, 'guess') : null))));
    }));
  };
  const opened = new Set(out.kinds.map(([k]) => k).filter(() => out.cases.length <= 40));
  draw();
  const guesses = out.cases.filter((c) => c.guess);
  const collection = () => ({ ...out.collection, requests: out.collection.requests.filter((r) => chosen.has(r.id)) });
  const none = () => { if (chosen.size) return false; toast('Select at least one request', 'warn'); return true; };
  const picker = targetPicker(d);

  modal({
    title: `Negative tests: ${name}`, wide: true,
    body: h('div',
      h('p', 'Every request below has one mistake. The API passes when it refuses the request with a 4xx status. Accepting it, or answering with a 5xx error, counts as a failure.'),
      h('p.note', 'If the API wrongly accepts a request, it may really act on it, for example send a message. Better use a test system.'),
      out.described < out.requests ? h('p.muted', out.hasDescription ? `The API description knows ${out.described} of ${out.requests} requests. The others are guessed from the request itself.` : 'This collection has no API description (OpenAPI), so what is required is a guess. Unselect what your API allows, or upload a description in Compare & tests → + Test → API description.') : null,
      out.cut ? h('p.muted', 'Some requests have more variants than the limit of 300, so not all are listed.') : null,
      h('div.row-gap', count, h('span.spacer'), guesses.length && guesses.length < out.cases.length ? h('button.btn.btn-sm', { type: 'button', onclick: () => { guesses.forEach((c) => chosen.delete(c.requestId)); draw(); } }, 'Unselect guesses') : null),
      list,
      h('h3', 'Send to'), picker,
      checkField('Also compare the replies of the targets with each other', false, (v) => { d.compare = v ? 'baseline' : ''; picker.redraw(); })),
    actions: [{ label: 'Cancel' },
      { label: 'Save as collection and test', onClick: async () => {
        if (none()) return false;
        try {
          const c = await api.post('/api/collections', collection());
          await api.post('/api/suites', { ...d, name: c.name, collectionId: c.id, environmentId: activeEnvId() || '' });
          await loadWorkspace(); emit('collections'); refreshTests();
          toast(`Saved as "${c.name}"`, 'ok', 5000);
          return true;
        } catch (e) { toast(e.message, 'error', 7000); return false; }
      } },
      { label: 'Run', primary: true, onClick: async () => {
        if (none()) return false;
        if (d.compare && d.targetIds.length < 2) { toast('Choose at least two targets to compare', 'warn'); return false; }
        storageSet('apistorm.compare', { ...saved, targetIds: d.targetIds });
        return !!(await startTest({ ...d, name: `${name}: negative tests`, collection: collection(), environmentId: activeEnvId() }));
      } }],
  });
}
