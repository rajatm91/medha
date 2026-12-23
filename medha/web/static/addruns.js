'use strict';
// The "Add runs" dialog, shared by the Benchmarks page and the Calculator: window.AddRuns.open(onDone).
(function () {
  function h(tag, attrs, ...kids) {
    const e = document.createElement(tag);
    for (const [k, v] of Object.entries(attrs || {})) {
      if (k.startsWith('on')) e.addEventListener(k.slice(2), v); else if (v !== false && v != null) e.setAttribute(k, v === true ? '' : v);
    }
    for (const k of kids.flat()) if (k != null) e.append(k);
    return e;
  }
  async function api(method, path, body) {
    const r = await fetch(path, { method, body, headers: body && typeof body === 'string' ? { 'Content-Type': 'application/json' } : undefined });
    const j = await r.json().catch(() => ({ error: 'the service answered ' + r.status }));
    if (!r.ok) throw new Error(j.error || 'the service answered ' + r.status);
    return j;
  }

  async function open(onDone) {
    const d = document.getElementById('addruns');
    const me = await api('GET', '/v1/me').catch(() => ({}));
    const kinds = [me.local_paths && 'a folder or .tar.gz on the server', me.gcs_paths && 'a gs:// path in ' + (me.run_buckets || []).join(', ')].filter(Boolean);
    const out = h('div', { class: 'out', role: 'status' }), list = h('div', {});
    const file = h('input', { type: 'file', id: 'ar-file', accept: '.gz,.tgz' });
    const path = h('input', { type: 'text', id: 'ar-path', disabled: !kinds.length, placeholder: kinds.length ? kinds.join(', or ') : 'switched off by the operator (RUN_ROOTS, RUN_BUCKETS)' });
    const fill = ['plan', 'run_date', 'job'].map(k => h('input', { type: 'text', id: 'ar-' + k, 'aria-label': k, placeholder: k }));
    const go = h('button', { class: 'main', type: 'submit' }, 'Add');
    let changed = false;

    async function submit(ev) {
      ev.preventDefault();
      const f = new FormData();
      if (file.files[0]) f.set('file', file.files[0]); else if (path.value.trim()) f.set('path', path.value.trim());
      else { out.replaceChildren(h('span', { class: 'err' }, 'Choose a file or give a path.')); return; }
      fill.forEach(i => i.value.trim() && f.set(i.getAttribute('aria-label'), i.value.trim()));
      go.disabled = true; out.textContent = 'Reading the run…';
      try {
        const r = await api('POST', '/v1/runs', f);
        changed = changed || r.added > 0;
        out.replaceChildren(h('b', {}, r.added + ' attempt(s) added, ' + r.already + ' already stored.'),
          h('ul', {}, r.attempts.map(a => h('li', {}, [a.plan, a.run_date, a.job, a.attempt].join(' / ') + (a.complete ? '' : ' (incomplete)') + (a.added ? '' : ' (already stored)'))),
            r.notes.map(n => h('li', { class: 'err' }, n))));
        file.value = ''; path.value = '';
        stored();
      } catch (e) { out.replaceChildren(h('span', { class: 'err' }, e.message)); }
      go.disabled = false;
    }

    // Every stored attempt, with a way to leave a bad one out of all pages.
    async function stored() {
      let rows;
      try { rows = await api('GET', '/v1/runs'); } catch (e) { list.replaceChildren(h('p', { class: 'err' }, e.message)); return; }
      list.replaceChildren(h('label', {}, rows.length + ' stored attempt(s)'), h('div', { class: 'tablewrap' }, h('table', {},
        h('tr', {}, ['Model', 'Plan', 'Run date', 'Job', 'Attempt', 'From', ''].map(t => h('th', {}, t))),
        rows.map(r => {
          const why = h('input', { type: 'text', placeholder: 'why leave it out', 'aria-label': 'Reason to leave out ' + r.job + ' ' + r.attempt, style: 'width:150px' });
          const flip = async () => {
            try {
              await api('PATCH', '/v1/runs/' + r.id, JSON.stringify(r.excluded ? { excluded: false } : { excluded: true, reason: why.value }));
              changed = true; stored();
            } catch (e) { out.replaceChildren(h('span', { class: 'err' }, e.message)); }
          };
          return h('tr', { class: r.excluded ? 'off' : null }, [r.model, r.plan, r.run_date, r.job, r.attempt + (r.complete ? '' : ' (incomplete)'), r.source].map(t => h('td', {}, t)),
            h('td', {}, r.excluded ? [r.reason + ' ', h('button', { type: 'button', onclick: flip }, 'Put back')] : [why, ' ', h('button', { type: 'button', onclick: flip }, 'Leave out')]));
        }))));
    }

    d.replaceChildren(h('form', { onsubmit: submit },
      h('h3', { id: 'addtitle' }, 'Add runs'),
      h('p', { class: 'sub' }, 'Give a results folder as the runner wrote it, at any level from the model down to one attempt. The per-request report is never read. Upload limit: ' + (me.max_upload_mb || '?') + ' MB.'),
      h('label', { for: 'ar-file' }, 'Upload a .tar.gz of the folder'), file,
      h('label', { for: 'ar-path' }, 'Or give a path'), path,
      h('label', {}, 'Only when the folders do not say them (a folder packed below the plan level)'), h('div', { class: 'row3' }, fill),
      h('div', { class: 'acts' }, h('button', { type: 'button', onclick: () => d.close() }, 'Close'), go),
      out, list));
    d.onclose = () => { if (changed && onDone) onDone(); };
    d.showModal();
    stored();
  }
  window.AddRuns = { open };
})();
