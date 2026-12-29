import { api } from './api.js';
import { saveOrAsk } from './saving.js';
import { toast } from './dom.js';

export const state = {
  info: null,
  collections: [],
  environments: [],
  globals: [],
  settings: {},
  presets: [],
  history: [],
  view: 'requests',
};

const listeners = new Map();
export function on(evt, fn) {
  if (!listeners.has(evt)) listeners.set(evt, new Set());
  listeners.get(evt).add(fn);
  return () => listeners.get(evt).delete(fn);
}
export function emit(evt, data) {
  for (const fn of listeners.get(evt) || []) { try { fn(data); } catch (e) { console.error(e); } }
}

export async function loadWorkspace() {
  const ws = await api.get('/api/workspace');
  Object.assign(state, ws);
  emit('workspace');
}

export async function loadHistory() {
  state.history = await api.get('/api/history');
  emit('history');
}

/** Parts of the program this server offers, e.g. "loadtest". */
export const has = (feature) => !!state.info?.features?.includes(feature);
export const canEdit = () => state.info?.user?.role !== 'viewer';
export const isAdmin = () => state.info?.user?.role === 'admin';

export const activeEnvId = () => state.settings.activeEnvironmentId || null;
export const activeEnv = () => state.environments.find((e) => e.id === activeEnvId()) || null;
export const findCollection = (id) => state.collections.find((c) => c.id === id) || null;

export async function setActiveEnv(id) {
  state.settings = await api.put('/api/settings', { activeEnvironmentId: id || null });
  emit('env');
}

export async function saveSettings(patch) {
  state.settings = await api.put('/api/settings', patch);
  emit('settings');
}

/** Merged variable map used for hints: globals < collection < environment */
export function variableMap(collectionId) {
  const m = new Map();
  const add = (list, src) => { for (const v of list || []) if (v.enabled !== false && v.key) m.set(v.key, { value: v.value, src, secret: v.secret }); };
  add(state.globals, 'Globals');
  const c = findCollection(collectionId);
  if (c) add(c.variables, `Collection: ${c.name}`);
  const e = activeEnv();
  if (e) add(e.variables, `Environment: ${e.name}`);
  return m;
}

/** Saves name, description, variables, auth and scripts. Requests are saved one by one. Returns null when cancelled. */
export async function saveCollection(col) {
  const { requests: _r, ...meta } = col;
  const out = await saveOrAsk(col.name, meta, (d) => api.put(`/api/collections/${col.id}`, d));
  if (!out) return null;
  const i = state.collections.findIndex((c) => c.id === col.id);
  const requests = i >= 0 ? state.collections[i].requests : out.doc.requests || [];
  const saved = { ...out.doc, requests };
  if (i >= 0) state.collections[i] = saved; else state.collections.push(saved);
  if (out.theirs) toast('Loaded the other version. Your changes were not saved.', 'warn', 5000);
  emit('collections');
  return saved;
}

/** Saves one request. Returns { request, theirs } or null when cancelled. */
export async function saveRequest(collectionId, r, after) {
  const out = await saveOrAsk(r.name, r, (d) => api.put(`/api/collections/${collectionId}/requests/${r.id}${after ? `?after=${encodeURIComponent(after)}` : ''}`, d));
  if (!out) return null;
  const c = findCollection(collectionId);
  if (c) {
    const i = c.requests.findIndex((x) => x.id === r.id);
    const a = c.requests.findIndex((x) => x.id === after);
    if (i >= 0) c.requests[i] = out.doc; else if (a >= 0) c.requests.splice(a + 1, 0, out.doc); else c.requests.push(out.doc);
  }
  if (out.theirs) toast('Loaded the other version. Your changes were not saved.', 'warn', 5000);
  emit('collections');
  return { request: out.doc, theirs: !!out.theirs };
}

export async function deleteRequest(collectionId, id) {
  await api.del(`/api/collections/${collectionId}/requests/${id}`);
  const c = findCollection(collectionId);
  if (c) c.requests = c.requests.filter((x) => x.id !== id);
  emit('collections');
}

/** Returns null when cancelled. */
export async function saveGlobals(variables, rev) {
  const out = await saveOrAsk('Globals', { variables, rev }, (d) => api.put('/api/globals', d));
  if (!out) return null;
  state.globals = out.doc.variables;
  state.globalsRev = out.doc.rev;
  emit('environments');
  return out.doc;
}

export async function saveEnvironment(env) {
  const out = await saveOrAsk(env.name, env, (d) => api.put(`/api/environments/${env.id}`, d));
  if (!out) return null;
  const saved = out.doc;
  const i = state.environments.findIndex((e) => e.id === env.id);
  if (i >= 0) state.environments[i] = saved;
  emit('environments');
  return saved;
}
