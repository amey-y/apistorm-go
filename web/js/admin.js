import { h, mount, modal, toast, confirmDialog, select, numField, fmtBytes, fmtNum, fmtTime, copyText, highlightJson } from './dom.js';
import { api } from './api.js';
import { state, saveSettings, isAdmin, canEdit } from './state.js';

const when = (ms) => (ms ? fmtTime(new Date(ms).toISOString()) : 'never');
const attempt = async (fn) => { try { return await fn(); } catch (e) { toast(e.message, 'error', 6000); return false; } };
const input = (label, type, set, attrs = {}) => h('label.field', h('span', label), h('input.input', { type, oninput: (e) => set(e.target.value), ...attrs }));

/* ----------------------------------------------------------------- login */

export function loginPage(root, session) {
  const f = { name: '', password: '' };
  const err = h('p.bad', { role: 'alert' });
  const go = async (e) => {
    e.preventDefault();
    try { await api.post('/api/login', f); location.reload(); } catch (x) { err.textContent = x.message; }
  };
  mount(root, h('form.login', { onsubmit: go },
    h('h1', '⚡ ApiStorm'), instanceBadge(session),
    input('User name', 'text', (v) => { f.name = v; }, { autocomplete: 'username', required: true, autofocus: true }),
    input('Password', 'password', (v) => { f.password = v; }, { autocomplete: 'current-password', required: true }),
    err, h('button.btn.btn-primary.btn-lg', { type: 'submit' }, 'Log in')));
  root.querySelector('input').focus();
}

/** The name of this instance, so that several open instances are not mixed up. */
export function instanceBadge({ instance, color } = {}) {
  return instance ? h('span.instance', { title: 'Name of this ApiStorm instance', style: color ? { background: color, borderColor: color, color: '#fff' } : {} }, instance) : null;
}

/* --------------------------------------------------------------- account */

export function accountDialog() {
  const p = { current: '', password: '' };
  const t = { name: '', days: 90 };
  modal({
    title: `Account: ${state.info.user.name} (${state.info.user.role})`, wide: true,
    body: (el) => {
      const list = h('div');
      const fresh = h('div');
      const load = () => attempt(async () => {
        const tokens = await api.get('/api/me/tokens');
        mount(list, tokens.length ? h('table.table', h('thead', h('tr', ['Name', 'Created', 'Last used', 'Expires', ''].map((x) => h('th', x)))), h('tbody', tokens.map((x) => h('tr', h('td', x.name), h('td', when(x.at)), h('td', when(x.used)), h('td', when(x.expires)),
          h('td.num', h('button.btn.btn-sm.btn-danger', { type: 'button', onclick: async () => { if (await confirmDialog(`Delete the token "${x.name}"? Programs that use it stop working.`, { danger: true, okLabel: 'Delete' })) { await attempt(() => api.del(`/api/me/tokens/${x.id}`)); load(); } } }, 'Delete')))))) : h('p.muted', 'No tokens yet.'));
      });
      mount(el,
        h('h3', 'Password'),
        h('div.form-grid', input('Current password', 'password', (v) => { p.current = v; }, { autocomplete: 'current-password' }), input('New password (at least 8 characters)', 'password', (v) => { p.password = v; }, { autocomplete: 'new-password' }),
          h('button.btn', { type: 'button', onclick: () => attempt(async () => { await api.put('/api/me/password', p); toast('Password changed. Other sessions were logged out.', 'ok'); }) }, 'Change password')),
        h('h3', 'API tokens'), h('p.muted', 'For scripts and CI pipelines. They have your role. Send them as "Authorization: Bearer <token>".'),
        list, fresh,
        h('div.form-grid', input('Name', 'text', (v) => { t.name = v; }, { placeholder: 'e.g. Jenkins' }), numField('Valid for', t.days, (v) => { t.days = v; }, { min: 0, max: 3650, suffix: 'days', hint: '0 = no limit' }),
          h('button.btn', { type: 'button', onclick: () => attempt(async () => {
            const { token } = await api.post('/api/me/tokens', t);
            mount(fresh, h('div.info-box', h('b', 'Copy the token now, it is not shown again:'), h('code.mono', token), h('button.btn.btn-sm', { type: 'button', onclick: () => copyText(token) }, 'Copy')));
            load();
          }) }, 'Create token')));
      load();
    },
    actions: [{ label: 'Close' }],
  });
}

/* ----------------------------------------------------------------- users */

const ROLES = [['viewer', 'Viewer: looks at everything, secrets hidden'], ['editor', 'Editor: sends and changes requests'], ['admin', 'Admin: also users, settings, cleanup']];

export function usersDialog() {
  const open = !state.info.auth;
  const n = { name: '', role: open ? 'admin' : 'editor', password: '' };
  modal({
    title: open ? 'Set up logins' : 'Users', wide: true,
    body: (el) => {
      const list = h('div');
      const load = () => attempt(async () => {
        const users = await api.get('/api/users');
        const update = (u, ch) => attempt(async () => { await api.put(`/api/users/${u.id}`, { role: u.role, disabled: u.disabled, ...ch }); toast('Saved', 'ok', 1500); }).then(load);
        mount(list, h('table.table', h('thead', h('tr', ['Name', 'Role', 'Status', ''].map((x) => h('th', x)))), h('tbody', users.map((u) => h('tr',
          h('td', u.name, u.id === state.info.user.id ? h('span.badge', 'you') : null),
          h('td', select(ROLES, u.role, (role) => update(u, { role }), { 'aria-label': `Role of ${u.name}` })),
          h('td', u.disabled ? h('span.badge.bad', 'blocked') : h('span.badge.ok', 'active')),
          h('td.num', h('button.btn.btn-sm', { type: 'button', onclick: () => newPassword(u, update) }, 'Set password'), ' ',
            h('button.btn.btn-sm', { type: 'button', onclick: () => update(u, { disabled: !u.disabled }) }, u.disabled ? 'Unblock' : 'Block'), ' ',
            h('button.btn.btn-sm.btn-danger', { type: 'button', onclick: async () => { if (await confirmDialog(`Delete the user "${u.name}"?`, { danger: true, okLabel: 'Delete' })) { await attempt(() => api.del(`/api/users/${u.id}`)); load(); } } }, 'Delete')))))));
      });
      mount(el,
        open ? h('p', 'This server is only reachable from this computer and needs no login. As soon as you create the first administrator, everybody has to log in.') : list,
        h('h3', open ? 'First administrator' : 'New user'),
        h('div.form-grid', input('Name', 'text', (v) => { n.name = v; }, { autocomplete: 'off' }), input('Password (at least 8 characters)', 'password', (v) => { n.password = v; }, { autocomplete: 'new-password' }),
          open ? null : h('label.field', h('span', 'Role'), select(ROLES, n.role, (v) => { n.role = v; })),
          h('button.btn.btn-primary', { type: 'button', onclick: () => attempt(async () => { await api.post('/api/users', n); if (open) location.reload(); else { toast(`User "${n.name}" created`, 'ok'); load(); } }) }, 'Create')));
      if (!open) load();
    },
    actions: [{ label: 'Close' }],
  });
}

function newPassword(u, update) {
  let password = '';
  modal({ title: `New password for ${u.name}`, body: input('Password (at least 8 characters)', 'password', (v) => { password = v; }, { autocomplete: 'new-password' }),
    actions: [{ label: 'Cancel' }, { label: 'Set password', primary: true, onClick: () => { if (password) update(u, { password }); } }] });
}

/* --------------------------------------------------------------- storage */

const KINDS = { history: 'Request history (all users)', run: 'Load test results', test: 'Test and comparison results', callback: 'Received callbacks', revisions: 'Old versions (change history)', file: 'Generated files' };

export function storageDialog() {
  const s = { ...state.settings };
  const pick = new Set(['history']);
  let days = 30;
  modal({
    title: 'Storage and cleanup', wide: true,
    body: (el) => {
      const render = () => attempt(async () => {
        const { usage, bytes, dataDir } = await api.get('/api/storage');
        const by = Object.fromEntries(usage.map((u) => [u.kind, u]));
        const clean = (dryRun) => api.post('/api/storage/cleanup', { kinds: [...pick], days, dryRun });
        mount(el,
          h('p', 'The database uses ', h('b', fmtBytes(bytes)), ' in ', h('code', dataDir), '.'),
          h('table.table', h('thead', h('tr', h('th', 'Delete'), h('th', 'What'), h('th.num', 'Number'), h('th.num', 'Size'), h('th', 'Oldest'))), h('tbody', Object.entries(KINDS).map(([k, label]) => h('tr',
            h('td', h('input', { type: 'checkbox', checked: pick.has(k), 'aria-label': `Delete ${label}`, onchange: (e) => (e.target.checked ? pick.add(k) : pick.delete(k)) })),
            h('td', label), h('td.num', fmtNum(by[k]?.count || 0)), h('td.num', fmtBytes(by[k]?.bytes || 0)), h('td', by[k]?.count ? when(by[k].oldest) : '–'))))),
          h('div.row-gap', numField('Older than', days, (v) => { days = v; }, { min: 0, max: 3650, suffix: 'days', hint: '0 deletes everything selected' }),
            h('button.btn.btn-danger', { type: 'button', onclick: () => attempt(async () => {
              if (!pick.size) { toast('Select what to delete first', 'warn'); return; }
              const n = Object.values((await clean(true)).deleted).reduce((a, b) => a + b, 0);
              if (!n) { toast('Nothing is that old', 'info'); return; }
              if (!(await confirmDialog(`Delete ${fmtNum(n)} items for good? Results marked as "keep" stay.`, { danger: true, okLabel: 'Delete' }))) return;
              const out = await clean(false);
              toast(`Deleted ${fmtNum(n)} items. The database now uses ${fmtBytes(out.bytes)}.`, 'ok', 5000);
              render();
            }) }, 'Delete…')),
          h('h3', 'Automatic cleanup'), h('p.muted', 'Checked every hour. 0 keeps everything.'),
          h('div.form-grid', [['historyDays', 'Request history'], ['runDays', 'Results of tests and load tests'], ['callbackDays', 'Callbacks'], ['revisionDays', 'Old versions'], ['fileDays', 'Generated files']].map(([k, label]) => numField(label, s[k], (v) => { s[k] = v; }, { min: 0, max: 3650, suffix: 'days' }))));
      });
      render();
    },
    actions: [{ label: 'Close' }, { label: 'Save automatic cleanup', primary: true, onClick: () => attempt(async () => {
      await saveSettings(Object.fromEntries(['historyDays', 'runDays', 'callbackDays', 'revisionDays', 'fileDays'].map((k) => [k, s[k]])));
      toast('Saved', 'ok', 1500);
    }) }],
  });
}

/* -------------------------------------------------------- change history */

const KIND = { collection: 'Collection', request: 'Request', environment: 'Environment', globals: 'Globals', suite: 'Test', smpp: 'SMPP connection', smsc: 'Message centre', smstemplate: 'SMS', genpreset: 'Number preset' };

/** Old versions of one document, or of everything. onRestored runs after something came back. */
export function revisionsDialog({ kind = '', id = '', name = '' }, onRestored) {
  modal({
    title: name ? `Change history: ${name}` : 'Change history', wide: true,
    body: (el, dlg) => attempt(async () => {
      const list = await api.get(`/api/revisions?kind=${encodeURIComponent(kind)}&id=${encodeURIComponent(id)}`);
      if (!list.length) { mount(el, h('p.muted', 'No changes yet.')); return; }
      const view = h('div.rev-view', h('p.muted', 'Select a version to see it.'));
      const show = (r, row) => attempt(async () => {
        const { content } = await api.get(`/api/revisions/${r.n}`);
        delete content.rev;
        const pre = h('pre.code');
        pre.innerHTML = highlightJson(JSON.stringify(content, null, 2));
        el.querySelectorAll('tr.on').forEach((x) => x.classList.remove('on'));
        row.classList.add('on');
        mount(view, canEdit() ? h('button.btn.btn-primary', { type: 'button', onclick: () => attempt(async () => {
          await api.post(`/api/revisions/${r.n}/restore`);
          toast('Restored', 'ok'); dlg.close(); onRestored?.();
        }) }, r.action.startsWith('deleted') ? 'Bring it back' : 'Restore this version') : null, pre);
      });
      mount(el, h('div.rev', h('div.rev-list', h('table.table', h('tbody', list.map((r) => {
        const row = h('tr.clickable', { tabindex: 0, onclick: () => show(r, row), onkeydown: (e) => { if (e.key === 'Enter') show(r, row); } },
          h('td', h('div', h('b', r.name || '(no name)'), ' ', h(`span.badge${r.action.startsWith('deleted') ? '.bad' : ''}`, r.action)), h('div.muted.small', `${id ? '' : KIND[r.kind] + ' · '}${when(r.at)} · ${r.by}`)));
        return row;
      })))), view));
    }),
    actions: [{ label: 'Close' }],
  });
}

export { isAdmin };
