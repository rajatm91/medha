'use strict';
// The Benchmarks page. It only draws: every knee, blend and grid cell comes from GET /v1/benchmarks.

const COLORS = ['#2563eb', '#ea580c', '#059669', '#9333ea', '#dc2626', '#0891b2'];
const TTFT = [0.5, 1, 2, 3, 5, 10], TPOT = [0.05, 0.1, 0.2, 0.5, 1];
const CALC_MIX = { 'gp-multiturn': 50, 'agentic-replay': 20, 'gp-chat': 15, 'gp-heavy-tail': 15 }; // the pricing design's default mix
const METRICS = {
  ttft: ['TTFT', 's'], tpot: ['TPOT', 'ms'], e2e: ['End-to-end latency', 's'], out_tps: ['Output tokens/s', ''], in_tps: ['Input tokens/s', ''],
  total_tps: ['Total tokens/s', ''], rps: ['Completed requests/s', ''], failed: ['Failed requests', '%'],
};
const st = { model: '', runs: null, job: '', ttft: '3', tpot: '0.5', pct: 'p90', shares: null, unit: 'rps', metric: 'ttft', log: true };
let view = null, asked = 0;

const $ = id => document.getElementById(id);
function build(ns, tag, attrs, kids) {
  const e = ns ? document.createElementNS(ns, tag) : document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (k.startsWith('on')) e.addEventListener(k.slice(2), v); else if (v !== false && v != null) e.setAttribute(k, v === true ? '' : v);
  }
  for (const k of kids.flat(3)) if (k != null && k !== false) e.append(k);
  return e;
}
const h = (tag, attrs, ...kids) => build(null, tag, attrs, kids);        // text children are text, never markup
const s = (tag, attrs, ...kids) => build('http://www.w3.org/2000/svg', tag, attrs, kids);
const num = v => v == null || !isFinite(v) ? '–' : Math.abs(v) >= 100 ? Math.round(v).toLocaleString('en') : +v.toPrecision(3) + '';
const gapOf = (v, base) => v == null || !base ? null : (v - base) / base * 100;
const gapText = g => g == null ? '' : (g >= 0 ? '+' : '') + g.toFixed(Math.abs(g) < 10 ? 1 : 0) + '%';
const gapEl = g => g == null ? null : h('span', { class: 'gap' + (g < 0 ? ' down' : '') }, gapText(g));
const color = i => COLORS[i % COLORS.length];
const unitName = () => st.unit === 'rps' ? 'req/s' : 'output tokens/s';
const jobInfo = name => view.jobs.find(j => j.name === name) || {};

async function load() {
  const p = new URLSearchParams({ ttft: st.ttft, tpot: st.tpot, pct: st.pct });
  if (st.model) p.set('model', st.model);
  if (st.job) p.set('job', st.job);
  (st.runs || []).forEach(r => p.append('run', r));
  if (st.shares) Object.entries(st.shares).forEach(([j, v]) => p.append('share', j + ':' + v));
  const mine = ++asked;
  let r, j;
  try { r = await fetch('/v1/benchmarks?' + p); j = await r.json(); } catch (e) { r = { ok: false }; j = { error: 'cannot reach the service' }; }
  if (mine !== asked) return; // a newer change is on its way: only the last answer is drawn
  if (!r.ok) { $('msg').textContent = j.error || 'the service answered ' + r.status; $('page').hidden = true; return; }
  view = j;
  st.model = view.model; st.job = view.job;
  if (!st.runs) st.runs = view.runs.map(x => x.id);
  draw();
}

function draw() {
  const none = !view.models.length;
  $('msg').textContent = none ? 'No runs stored yet. Use "Add runs".' : '';
  $('page').hidden = none;
  bar();
  if (none) return;
  tiles(); table(); charts(); grids(); shapeGrid();
  $('deploy').replaceChildren(...view.runs.map((r, i) => h('div', { class: 'head', style: 'border-top-color:' + color(i) }, h('b', {}, r.label), h('pre', {}, r.sizing || 'no sizing note stored with this run'))));
  $('caveats').replaceChildren(...(view.caveats.length ? view.caveats : ['None.']).map(c => h('li', {}, c)));
}

function fill(sel, options, value) {
  sel.replaceChildren(...options.map(([v, t]) => h('option', { value: v, selected: String(v) === String(value) }, t)));
}

function bar() {
  fill($('model'), view.models.map(m => [m, m]), view.model);
  fill($('ttft'), [...TTFT.map(v => [v, v + ' s']), ['none', 'no limit']], st.ttft);
  fill($('tpot'), [...TPOT.map(v => [v, v * 1000 + ' ms']), ['none', 'no limit']], st.tpot);
  fill($('job'), view.jobs.map(j => [j.name, j.name]), view.job);
  $('runs').replaceChildren(...view.available.map(a => {
    const at = st.runs.indexOf(a.id);
    return h('label', {}, h('input', { type: 'checkbox', checked: at >= 0, disabled: at >= 0 && st.runs.length === 1, onchange: () => {
      st.runs = at >= 0 ? st.runs.filter(x => x !== a.id) : [...st.runs, a.id]; // the first ticked run is the baseline
      load();
    } }), at >= 0 ? h('span', { class: 'dot', style: 'background:' + color(at) }) : null, a.label + (at === 0 && st.runs.length > 1 ? ' (baseline)' : ''));
  }));
}

function tile(run, i, big, n, unit, lines, base) {
  return h('div', { class: 'head' + (big ? ' big' : ''), style: 'border-top-color:' + color(i) },
    h('small', {}, run.label), h('div', { class: 'n' }, n == null ? 'none' : num(n), n == null ? null : h('span', { class: 'u' }, ' ' + unit)),
    lines.map(l => h('small', {}, l)), i > 0 && n != null ? h('small', {}, gapEl(gapOf(n, base)), ' against ' + view.runs[0].label) : null);
}

function tiles() {
  const limits = [view.ttft == null ? null : 'TTFT ≤ ' + view.ttft + ' s', view.tpot == null ? null : 'TPOT ≤ ' + view.tpot * 1000 + ' ms'].filter(Boolean);
  const held = limits.length ? limits.join(' and ') + ' at ' + view.pct : 'no latency limit';
  const total = view.jobs.reduce((a, j) => a + j.share, 0);
  $('blendnote').textContent = 'What the deployment carries on the mix of workloads below, each at its own knee for ' + held + ', failures ≤ 1%, and for rate jobs at least 95% of the asked rate sent. An estimate: each workload ran alone.'
    + (total && Math.abs(total - 100) > 0.01 ? ' Shares add to ' + num(total) + '% and are scaled to 100%.' : '');
  const b0 = view.runs[0] && view.runs[0].blend;
  $('blend').replaceChildren(...view.runs.map((r, i) => {
    const b = r.blend;
    if (!b) return tile(r, i, true, null, '', ['no workload has a share']);
    if (b.blocked_by && b.blocked_by.length) return tile(r, i, true, null, '', [b.blocked_by.join(', ') + ' has a share and no knee here: set its share to 0 or loosen the limits']);
    return tile(r, i, true, b[st.unit], unitName(), [num(b.total_tps) + ' total tokens/s · ' + num(b.rps) + ' req/s · ' + num(b.out_tps) + ' output tokens/s'], b0 && !(b0.blocked_by || []).length ? b0[st.unit] : null);
  }));
  const info = jobInfo(view.job), base = view.runs[0] && view.runs[0].jobs[view.job];
  $('selnote').textContent = view.job + ', held to ' + held + '.';
  $('sel').replaceChildren(...view.runs.map((r, i) => {
    const j = r.jobs[view.job];
    if (!j) return tile(r, i, false, null, '', ['no complete attempt of this workload']);
    if (!j.best) return tile(r, i, false, null, '', ['no stage meets the limits', j.repeats + ' repeat(s)']);
    return tile(r, i, false, j.best[st.unit], unitName(), [
      'knee at ' + num(j.best.load) + ' ' + info.unit + (j.next >= 0 && j.best.load !== j.stages[j.knee].load
        ? ', between stage ' + j.stages[j.knee].n + ' (passes) and stage ' + j.stages[j.next].n + ' (does not)'
        : ', stage ' + j.stages[j.knee].n + (j.at_last_stage ? ' (the last stage: ceiling not reached)' : '')),
      num(j.best.rps) + ' req/s · ' + num(j.best.out_tps) + ' output tokens/s · ' + num(j.best.total_tps) + ' total tokens/s',
      j.repeats > 1 ? 'median of ' + j.repeats + ' repeats, knees from ' + num(j.knee_low) + ' to ' + num(j.knee_high) + ' ' + info.unit : '1 attempt (' + j.attempt + ')',
    ], base && base.best ? base.best[st.unit] : null);
  }));
}

function table() {
  const best = (r, job) => r.jobs[job] && r.jobs[job].best ? r.jobs[job].best[st.unit] : null;
  const setShare = (job, v) => {
    st.shares = Object.fromEntries(view.jobs.map(j => [j.name, j.share]));
    st.shares[job] = Math.max(0, +v || 0);
    load();
  };
  const total = view.jobs.reduce((a, j) => a + j.share, 0);
  $('wt').replaceChildren(
    h('thead', {}, h('tr', {}, h('th', {}, 'Workload'), view.runs.map((r, i) => [h('th', {}, h('span', { class: 'dot', style: 'background:' + color(i) }), ' ' + r.label + ', ' + unitName()), i > 0 ? h('th', {}, 'gap') : null]), h('th', {}, 'Share of tokens, %'))),
    h('tbody', {}, view.jobs.map(j => {
      const pick = () => { st.job = j.name; load(); };
      return h('tr', { class: j.name === view.job ? 'on' : null, tabindex: 0, onclick: pick, onkeydown: e => { if (e.key === 'Enter' && e.target.tagName === 'TR') pick(); } },
        h('td', {}, j.name + ' ', h('span', { class: 'probe' }, j.unit + (j.probe ? ' · probe' : ''))),
        view.runs.map((r, i) => [h('td', {}, r.jobs[j.name] ? (best(r, j.name) == null ? 'none' : num(best(r, j.name))) : '–'), i > 0 ? h('td', {}, gapEl(gapOf(best(r, j.name), best(view.runs[0], j.name)))) : null]),
        h('td', {}, h('input', { type: 'number', min: 0, step: 'any', value: +j.share.toFixed(2), 'aria-label': 'Share of ' + j.name, onclick: e => e.stopPropagation(), onchange: e => setShare(j.name, e.target.value) })));
    })),
    h('tfoot', {}, h('tr', { class: 'tot' }, h('td', {}, 'Blended'),
      view.runs.map((r, i) => {
        const ok = b => b && !(b.blocked_by || []).length ? b[st.unit] : null;
        return [h('td', {}, ok(r.blend) == null ? 'none' : num(ok(r.blend))), i > 0 ? h('td', {}, gapEl(gapOf(ok(r.blend), ok(view.runs[0].blend)))) : null];
      }), h('td', {}, num(total) + (Math.abs(total - 100) > 0.01 ? ' (scaled to 100)' : '')))));
}

// chart draws lines: series = [{color, dash, pts: [[x, y, hover text]], knee: x or null}]. opt: {xl, yl, limit, xs: category labels}.
function chart(series, opt) {
  const W = 520, H = 280, L = 52, R = 12, T = 12, B = 38;
  const all = series.flatMap(q => q.pts).filter(p => p[1] != null && isFinite(p[1]));
  if (!all.length) return h('p', { class: 'note' }, 'not recorded');
  const xmax = Math.max(...all.map(p => p[0])) || 1, xmin = opt.xs ? 0 : Math.min(0, ...all.map(p => p[0]));
  const ymax = Math.max(...all.map(p => p[1]), opt.limit || 0) * 1.08 || 1;
  const pos = all.map(p => p[1]).filter(v => v > 0), log = opt.log && pos.length > 0; // a log axis keeps the knee readable when saturation is 20 times the limit
  const ymin = log ? Math.min(...pos, opt.limit || Infinity) / 1.5 : 0;
  const X = x => L + (x - xmin) / (xmax - xmin || 1) * (W - L - R);
  const Y = y => H - B - (log ? Math.log(Math.max(y, ymin) / ymin) / Math.log(ymax / ymin) : y / ymax) * (H - T - B);
  const svg = s('svg', { viewBox: `0 0 ${W} ${H}`, role: 'img', 'aria-label': opt.yl + ' against ' + opt.xl });
  for (let i = 0; i <= 4; i++) {
    const y = log ? ymin * Math.pow(ymax / ymin, i / 4) : ymax * i / 4;
    svg.append(s('line', { x1: L, x2: W - R, y1: Y(y), y2: Y(y), stroke: '#e2e8f0' }), s('text', { x: L - 6, y: Y(y) + 4, 'text-anchor': 'end' }, num(y)));
  }
  const ticks = opt.xs ? opt.xs.map((t, i) => [i, t]) : [0, 1, 2, 3, 4].map(i => [xmin + (xmax - xmin) * i / 4, num(xmin + (xmax - xmin) * i / 4)]);
  ticks.forEach(([x, t]) => svg.append(s('text', { x: X(x), y: H - B + 15, 'text-anchor': 'middle' }, t)));
  svg.append(s('text', { x: (L + W - R) / 2, y: H - 4, 'text-anchor': 'middle' }, opt.xl),
    s('text', { x: 12, y: (T + H - B) / 2, 'text-anchor': 'middle', transform: `rotate(-90 12 ${(T + H - B) / 2})` }, opt.yl));
  if (opt.diagonal) svg.append(s('line', { x1: X(0), y1: Y(0), x2: X(Math.min(xmax, ymax)), y2: Y(Math.min(xmax, ymax)), stroke: '#94a3b8', 'stroke-dasharray': '3 3' }));
  if (opt.limit) svg.append(s('line', { x1: L, x2: W - R, y1: Y(opt.limit), y2: Y(opt.limit), stroke: '#dc2626', 'stroke-dasharray': '6 4' }), s('text', { x: W - R, y: Y(opt.limit) - 4, 'text-anchor': 'end', style: 'fill:#dc2626' }, 'limit'));
  for (const q of series) {
    const pts = q.pts.filter(p => p[1] != null && isFinite(p[1]));
    svg.append(s('polyline', { points: pts.map(p => X(p[0]) + ',' + Y(p[1])).join(' '), fill: 'none', stroke: q.color, 'stroke-width': 2, 'stroke-dasharray': q.dash || null }));
    for (const p of pts) {
      if (q.knee != null && p[0] === q.knee) svg.append(s('circle', { cx: X(p[0]), cy: Y(p[1]), r: 8, fill: 'none', stroke: q.color, 'stroke-width': 2 }));
      svg.append(s('circle', { cx: X(p[0]), cy: Y(p[1]), r: 3.5, fill: q.color }, s('title', {}, p[2])));
    }
  }
  return svg;
}

function panel(title, body, note, control) {
  return h('div', { class: 'panel' }, h('h4', {}, title, control), body, note ? h('p', { class: 'note' }, note) : null);
}

function charts() {
  const info = jobInfo(view.job), xl = 'load, ' + info.unit, pct = view.pct;
  const runs = view.runs.map((r, i) => ({ r, i, j: r.jobs[view.job] })).filter(x => x.j);
  $('chartsfor').textContent = 'Charts for ' + view.job;
  const missing = view.runs.filter(r => !r.jobs[view.job]).map(r => r.label);
  const val = (g, m) => m === 'ttft' || m === 'e2e' ? g[m][pct] : m === 'tpot' ? g.tpot[pct] * 1000 : m === 'failed' ? (g.ok + g.failed ? g.failed / (g.ok + g.failed) * 100 : null) : g[m];
  const tip = (x, g, extra) => `${x.r.label}, stage ${g.n}: ${num(g.load)} ${info.unit}\nTTFT ${pct} ${num(g.ttft[pct])} s · TPOT ${pct} ${num(g.tpot[pct] * 1000)} ms · E2E ${pct} ${num(g.e2e[pct])} s\n`
    + `${num(g.rps)} req/s · ${num(g.out_tps)} out tok/s · ${num(g.total_tps)} total tok/s · ${num(g.failed)} failed of ${num(g.ok + g.failed)}` + (extra ? '\n' + extra : '');
  const knee = x => x.j.best ? x.j.stages[x.j.knee].load : null; // the ring sits on the last stage that passes; best lies between it and the next
  // lines builds one series per run (or several, with dashes) from a function of the stage.
  const lines = (f, variants) => runs.flatMap(x => (variants || [[null, null]]).map(([key, dash]) => ({
    color: color(x.i), dash, knee: dash ? null : knee(x),
    pts: x.j.stages.map((g, k) => {
      const y = f(g, key), b = runs[0].j.stages[k];
      // The baseline is the first ticked run, and only when it has this job.
      const vs = x.i > 0 && runs[0].i === 0 && x.j.same_loads && b && f(b, key) ? gapText(gapOf(y, f(b, key))) + ' against ' + runs[0].r.label + ' at this stage' : '';
      return [g.load, y, tip(x, g, (key ? key + ': ' : '') + num(y) + (vs ? ' · ' + vs : ''))];
    }),
  })));
  const lacking = (has, what) => { const l = runs.filter(x => !x.j.stages.some(has)).map(x => x.r.label); return l.length ? what + ' not recorded for ' + l.join(', ') + '.' : ''; };
  const [mname, munit] = METRICS[st.metric], lat = ['ttft', 'tpot', 'e2e'].includes(st.metric) ? st.metric : 'ttft';
  const limitFor = m => m === 'ttft' ? view.ttft : m === 'tpot' && view.tpot != null ? view.tpot * 1000 : null;
  const picker = h('select', { 'aria-label': 'Metric', onchange: e => { st.metric = e.target.value; charts(); } }, Object.entries(METRICS).map(([k, [t]]) => h('option', { value: k, selected: k === st.metric }, t)));
  const latUnit = lat === 'tpot' ? 'ms' : 's', latVal = (g, p) => g[lat][p] * (lat === 'tpot' ? 1000 : 1);
  const out = [
    panel('1 · ', chart(lines(g => val(g, st.metric)), { xl, yl: mname + (munit ? ', ' + munit : '') + (munit === 's' || munit === 'ms' ? ' at ' + pct : ''), limit: limitFor(st.metric), log: st.log && munit !== '' && munit !== '%' }), missing.length ? 'No complete attempt in ' + missing.join(', ') + '.' : '', [picker, ' against load']),
    panel('2 · TTFT against throughput', chart(runs.map(x => ({ color: color(x.i), knee: x.j.best ? x.j.stages[x.j.knee].rps : null, pts: x.j.stages.map(g => [g.rps, g.ttft[pct], tip(x, g)]) })), { xl: 'completed req/s', yl: 'TTFT ' + pct + ', s', limit: view.ttft, log: st.log }), 'A curve that turns back on itself is past saturation: more load, less delivered.'),
    panel('3 · Percentile band, ' + METRICS[lat][0], chart(lines((g, p) => latVal(g, p), [['p50', '2 4'], ['p90', null], ['p99', '8 4']]), { xl, yl: METRICS[lat][0] + ', ' + latUnit, limit: limitFor(lat), log: st.log }), 'Dotted p50, solid p90, dashed p99. Follows the latency picked in chart 1.'),
    info.load_type === 'rate'
      ? panel('4 · Asked against achieved', chart(runs.map(x => ({ color: color(x.i), knee: knee(x), pts: x.j.stages.map(g => [g.requested_rate, g.achieved_rate, tip(x, g, `asked ${num(g.requested_rate)} req/s, sent ${num(g.achieved_rate)}`)]) })), { xl: 'asked, req/s', yl: 'sent, req/s', diagonal: true }), 'On the dashed line the load generator sent what was asked. Below 95% of it a stage does not count.')
      : panel('4 · Asked against achieved', h('p', { class: 'note' }, 'Applies to rate jobs only: this workload holds a number of ' + info.unit + '.')),
    panel('5 · Knee per workload, ' + unitName(), kneeBars()),
    panel('6 · Latency distribution at the knee, ' + METRICS[lat][0], distribution(runs, lat, latUnit), 'Every percentile stored for the knee stage.'),
    panel('7 · Prefix cache hit', chart(lines(g => g.prompt_tokens ? g.cached_tokens / g.prompt_tokens * 100 : null), { xl, yl: 'cached prompt tokens, %' }), 'Share of prompt tokens the server reported as cached.'),
    panel('8 · KV cache utilization', chart(lines((g, k) => g.server && g.server.kv && g.server.kv[k] != null ? g.server.kv[k] * 100 : null, [['mean', null], ['p99', '8 4']]), { xl, yl: 'KV cache used, %' }), 'Solid mean, dashed p99, one figure for the whole deployment. ' + lacking(g => g.server && g.server.kv && g.server.kv.mean != null, 'Server figures')),
    panel('9 · Preemptions', chart(lines(g => g.server ? g.server.preemptions : null), { xl, yl: 'preemptions in the stage' }), 'As the model server reported it. ' + lacking(g => g.server && g.server.preemptions != null, 'Server figures')),
  ];
  if (info.load_type === 'sessions') {
    const sess = (key, label) => chart(lines(g => g.session ? g.session[key] : null), { xl, yl: label });
    out.push(panel('10 · Sessions: duration, p50', sess('duration_p50', 'session duration p50, s')), panel('10 · Sessions: time to first useful token, p90', sess('tfut_p90', 'TFUT p90, s')));
  }
  $('charts').replaceChildren(...out);
}

function kneeBars() {
  const v = (r, j) => r.jobs[j] && r.jobs[j].best ? r.jobs[j].best[st.unit] : null;
  const max = Math.max(1e-9, ...view.runs.flatMap(r => view.jobs.map(j => v(r, j.name) || 0)));
  return h('table', { class: 'bars' }, view.jobs.flatMap(j => view.runs.map((r, i) => h('tr', {},
    h('td', {}, i === 0 ? j.name : ''), h('td', { style: 'width:60%' }, h('div', { class: 'b', style: `width:${(v(r, j.name) || 0) / max * 100}%;background:${color(i)}`, title: r.label })),
    h('td', {}, r.jobs[j.name] ? (v(r, j.name) == null ? 'none' : num(v(r, j.name))) : '–')))));
}

function distribution(runs, lat, unit) {
  const at = runs.filter(x => x.j.best).map(x => ({ x, g: x.j.stages[x.j.knee] }));
  const keys = [...new Set(at.flatMap(a => Object.keys(a.g[lat]).filter(k => /^p[\d.]+$/.test(k))))].sort((a, b) => a.slice(1) - b.slice(1));
  if (!keys.length) return h('p', { class: 'note' }, 'No run has a knee at these limits.');
  return chart(at.map(a => ({ color: color(a.x.i), pts: keys.map((k, i) => [i, a.g[lat][k] == null ? null : a.g[lat][k] * (lat === 'tpot' ? 1000 : 1), `${a.x.r.label}, ${k}: ${num(a.g[lat][k] * (lat === 'tpot' ? 1000 : 1))} ${unit}`]) })),
    { xl: 'percentile, at each run\'s knee stage', yl: METRICS[lat][0] + ', ' + unit, xs: keys, log: st.log });
}

function heat(v, max) { return v == null ? '#f1f5f9' : `hsl(160 60% ${96 - 46 * (max ? v / max : 0)}%)`; }
function heatGap(g) { return g == null ? '#f1f5f9' : `hsl(${g >= 0 ? 150 : 0} 70% ${96 - Math.min(40, Math.abs(g) * 0.8)}%)`; }

function grids() {
  const cell = (id, a, b) => { const c = view.grid[id] && view.grid[id][a][b]; return c ? c[st.unit] : null; };
  const max = Math.max(0, ...view.runs.flatMap(r => view.grid_ttft.flatMap((_, a) => view.grid_tpot.map((_, b) => cell(r.id, a, b) || 0))));
  const pick = (a, b) => { st.ttft = String(view.grid_ttft[a]); st.tpot = String(view.grid_tpot[b]); load(); };
  const grid = (caption, f) => h('table', { class: 'g' }, h('caption', {}, caption),
    h('tr', {}, h('th', {}, 'TTFT \\ TPOT'), view.grid_tpot.map(p => h('th', {}, p * 1000 + ' ms'))),
    view.grid_ttft.map((t, a) => h('tr', {}, h('th', {}, t + ' s'), view.grid_tpot.map((p, b) => {
      const [text, bg] = f(a, b);
      return h('td', { class: t === view.ttft && p === view.tpot ? 'on' : null, style: 'background:' + bg, tabindex: 0, 'aria-label': `TTFT ${t} s, TPOT ${p * 1000} ms: ${text}`,
        onclick: () => pick(a, b), onkeydown: e => { if (e.key === 'Enter') pick(a, b); } }, text);
    }))));
  const withGrid = view.runs.filter(r => view.grid[r.id]);
  $('grids').replaceChildren(
    ...withGrid.map(r => grid(r.label + ', ' + unitName(), (a, b) => { const v = cell(r.id, a, b); return [v == null ? 'none' : num(v), heat(v, max)]; })),
    ...withGrid.slice(1).filter(() => withGrid[0] === view.runs[0]).map(r => grid(r.label + ' against ' + withGrid[0].label, (a, b) => {
      const g = gapOf(cell(r.id, a, b), cell(withGrid[0].id, a, b));
      return [g == null ? '–' : gapText(g), heatGap(g)];
    })));
}

function shapeGrid() {
  $('shapehead').hidden = $('shapenote').hidden = !view.shape.length;
  if (!view.shape.length) { $('shape').replaceChildren(); return; }
  const ins = [...new Set(view.shape.map(c => c.in))], outs = [...new Set(view.shape.map(c => c.out))].sort((a, b) => a - b);
  const v = (c, id) => c && c.best[id] ? c.best[id][st.unit] : null;
  const max = Math.max(0, ...view.shape.flatMap(c => view.runs.map(r => v(c, r.id) || 0)));
  const grid = (caption, f) => h('table', { class: 'g' }, h('caption', {}, caption),
    h('tr', {}, h('th', {}, 'in \\ out'), outs.map(o => h('th', {}, o))),
    ins.map(i => h('tr', {}, h('th', {}, i), outs.map(o => {
      const c = view.shape.find(x => x.in === i && x.out === o);
      if (!c) return h('td', {}, '');
      const [text, bg] = f(c);
      return h('td', { style: 'background:' + bg, title: c.job }, text);
    }))));
  $('shape').replaceChildren(
    ...view.runs.map(r => grid(r.label + ', ' + unitName(), c => { const x = v(c, r.id); return [c.best[r.id] === undefined ? '–' : x == null ? 'none' : num(x), heat(x, max)]; })),
    ...view.runs.slice(1).map(r => grid(r.label + ' against ' + view.runs[0].label, c => { const g = gapOf(v(c, r.id), v(c, view.runs[0].id)); return [g == null ? '–' : gapText(g), heatGap(g)]; })));
}

$('model').onchange = e => { Object.assign(st, { model: e.target.value, runs: null, job: '', shares: null }); load(); };
for (const k of ['ttft', 'tpot', 'pct', 'job']) $(k).onchange = e => { st[k] = e.target.value; load(); };
$('unit').onchange = e => { st.unit = e.target.value; draw(); };
$('log').onchange = e => { st.log = e.target.checked; charts(); };
$('calcmix').onclick = () => { st.shares = Object.fromEntries(view.jobs.map(j => [j.name, CALC_MIX[j.name] || 0])); load(); };
$('eqmix').onclick = () => { st.shares = null; load(); };
$('add').onclick = () => window.AddRuns.open(() => { st.runs = null; load(); });
st.job = new URLSearchParams(location.search).get('job') || ''; // a link may name the workload; the service falls back to the first one if it is unknown
load();
