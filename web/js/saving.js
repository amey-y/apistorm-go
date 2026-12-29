import { h, modal, confirmDialog, fmtTime } from './dom.js';

/**
 * Saves a document. When somebody else changed it in the meantime, the user decides.
 * Returns the document as it is on the server now (with `theirs` set when the user took the other version), or null after "Cancel".
 */
export async function saveOrAsk(label, doc, put) {
  try { return { doc: await put(doc) }; } catch (e) {
    if (e.status !== 409 || !e.data?.conflict) throw e;
    const { by, at, current, rev, deleted } = e.data;
    const choice = await ask(label, by, at, deleted);
    if (choice === 'mine') return { doc: await put({ ...doc, rev: 0 }) };
    if (choice === 'theirs') return { doc: { ...current, rev }, theirs: true };
    return null;
  }
}

function ask(label, by, at, deleted) {
  return new Promise((resolve) => {
    let choice = null;
    modal({
      title: deleted ? 'It was deleted' : 'Somebody else changed this',
      body: h('div',
        h('p', deleted ? `"${label}" was deleted while you were editing it.` : `"${label}" was saved by ${by || 'somebody'}${at ? ` at ${fmtTime(new Date(at).toISOString())}` : ''} while you were editing it.`),
        h('p.muted', deleted ? 'You can save your version again.' : 'Both versions stay available in the change history, whatever you choose.')),
      onClose: () => resolve(choice),
      actions: [{ label: 'Cancel' }, deleted ? null : { label: 'Load their version', onClick: () => { choice = 'theirs'; } }, { label: deleted ? 'Save again' : 'Overwrite with mine', primary: true, onClick: () => { choice = 'mine'; } }].filter(Boolean),
    });
  });
}

/**
 * Calls the server, which refuses to send to production before somebody confirmed it. Then asks and calls again with the confirmed ids.
 * text(details, names) is the question. Returns null when the user says no.
 */
export async function askProduction(call, text, okLabel = 'Send to production') {
  try { return await call([]); } catch (e) {
    if (e.status !== 409 || !e.data?.confirm) throw e;
    const names = h('b.bad', e.data.confirm.map((x) => x.name).join(', '));
    if (!(await confirmDialog(text(e.data, names), { title: 'Send to production?', danger: true, okLabel }))) return null;
    return call(e.data.confirm.map((x) => x.id));
  }
}
