import { uuid } from './dom.js';

// Marks changes made by this page, so that it does not reload what it just saved.
export const clientId = uuid();

async function call(method, path, body) {
  let res;
  try {
    res = await fetch(path, {
      method,
      headers: { 'x-client': clientId, ...(body !== undefined ? { 'content-type': 'application/json' } : {}) },
      body: body !== undefined ? JSON.stringify(body) : undefined,
    });
  } catch { throw new Error('The ApiStorm server cannot be reached'); }
  const text = await res.text();
  let data;
  try { data = text ? JSON.parse(text) : null; } catch { data = text; }
  if (!res.ok) {
    if (res.status === 401 && data?.login && path !== '/api/login') window.dispatchEvent(new Event('apistorm:login'));
    throw Object.assign(new Error(data?.error || `HTTP ${res.status}`), { status: res.status, data });
  }
  return data;
}

export const api = {
  get: (p) => call('GET', p),
  post: (p, b = {}) => call('POST', p, b),
  put: (p, b = {}) => call('PUT', p, b),
  del: (p) => call('DELETE', p),
};

/** Server-sent events with automatic reconnection (handled by EventSource). */
export function connectEvents(handlers, onState) {
  const es = new EventSource('/api/events');
  for (const [type, fn] of Object.entries(handlers)) {
    es.addEventListener(type, (e) => { try { fn(JSON.parse(e.data)); } catch (err) { console.error(err); } });
  }
  es.onopen = () => onState?.(true);
  es.onerror = () => onState?.(false);
  return es;
}
