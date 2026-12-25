const RUNS = [
  { id: 'lost', icon: 'missing', title: 'A payment is lost', hint: 'On a new server', lead: 'reference',
    head: 'Support looks up a paid order and finds nothing',
    setup: 'Postgres stays on version 16 here. Its files were copied as they are from Alpine Linux to Debian Linux.',
    says: () => 'A paid payment can no longer be found' },
  { id: 'noise', icon: 'same', title: 'Nothing is wrong', hint: 'Yet answers differ',
    setup: 'Both copies were correct, so any alarm would have been a false one.',
    says: (r) => `${n(sum(r.harmless))} answers differed, and it raised no false alarm` },
  { id: 'amount', icon: 'one', title: 'One amount changes', hint: 'By a single cent', lead: 'days',
    head: "A shop's daily total is wrong by one cent",
    setup: 'One amount was changed on purpose on the upgraded copy.',
    says: () => "One shop's totals are off by one cent" },
  { id: 'slow', icon: 'slow', title: 'A query gets slow', hint: 'Same answer, more work', lead: 'customer',
    head: 'The right answer, after far too much work',
    setup: 'One index was removed on purpose from the upgraded copy.',
    says: (r) => `A customer's payments take ${times(r.slow.find((s) => s.name === 'customer') ?? r.slow[0])} times longer` },
  { id: 'stopped', icon: 'stop', title: 'It cannot tell', hint: 'The copies stop updating',
    setup: 'A new table got its first row on the live database after 20 seconds.',
    says: (r) => (isStopped(r) ? 'Both copies stopped taking in changes' : behind(r) > 2 ? `The copies are ${behind(r)} seconds behind` : '') },
];

const QUERIES = {
  reference: 'Find a payment by its reference',
  latest: "A shop's latest payments",
  total: "A shop's total",
  days: "A shop's total for each day",
  names: 'All shops, A to Z',
  balance: "A shop's balance",
  failed: 'Failed payments',
  customer: "A customer's payments",
  refunds: "A shop's refunds",
  fee: 'The fee on a payment',
  trap_time: 'A payment, with the time now',
  trap_random: 'A payment, with a random number',
  trap_order: "A customer's payments, in any order",
  trap_first_ten: 'Any ten payments of a shop',
  trap_ties: "Page two of a shop's payments",
};
// The tool reports rows as plain values. These are the columns each query asks for.
const FIELDS = { reference: ['id', 'reference', 'amount', 'status'], days: ['day', 'total, in cents'], total: ['payments', 'total, in cents'] };

const NOISE = [
  { key: 'trap_order', title: 'Same rows, another order', why: 'The query never asked for an order.', reasons: ['rows in another order, none was asked for'], joined: true },
  { key: 'trap_ties', title: 'Rows swap places', why: 'They share the same time, so either order is right.', reasons: ['tied rows in another order', 'tied rows at the cut'], joined: true },
  { key: 'trap_first_ten', title: 'One of the ten differs', why: 'The query asks for any ten. Each copy may pick its own.', reasons: ['stops early with no order given'] },
  { key: 'trap_random', title: 'A new value every time', why: 'Random numbers, or the time now. The query disagrees with itself, so it is set aside.', reasons: ['answer changes every time'] },
];

const UNCHECKED = {
  'same query already reported': 'Query already reported as a problem',
  'follows a write in the same transaction': 'Came after a write in the same transaction, which the copies cannot see',
  'live answer kept changing': 'The live answer kept changing',
  'copies did not catch up with the live database': 'The copies had not caught up in time',
  'a copy stopped updating': 'The copies had stopped updating',
  'too many differences to ask the live database about': 'Too many differences at once to ask the live database again',
};

const icons = {
  missing: '<path d="M4 6h16M4 18h16"/><path d="M4 12h16" stroke-dasharray="2.5 3"/>',
  one: '<circle cx="5" cy="12" r="1.500"/><circle cx="19" cy="12" r="1.500"/><circle cx="12" cy="12" r="4" fill="currentColor"/>',
  slow: '<circle cx="12" cy="13" r="8"/><path d="M12 9v4l3 2M9.500 2.500h5"/>',
  same: '<path d="M4 8c4-5 6 5 10 0s6 0 6 0M4 17c4-5 6 5 10 0s6 0 6 0"/>',
  stop: '<path d="M3 12h8M15 8v8M19 8v8"/>',
  play: '<path d="M8 5v14l11-7z" fill="currentColor" stroke="none"/>',
  pause: '<path d="M8.500 6v12M15.500 6v12" stroke-width="3.400"/>',
  again: '<path d="M5 12a7 7 0 1 0 2.200-5.100M5 4v4.500h4.500"/>',
  check: '<path d="M5 12.500l4.500 4.500L19 7.500"/>',
  cross: '<path d="M6 6l12 12M18 6L6 18"/>',
  doubt: '<path d="M8.500 9a3.500 3.500 0 1 1 5 3.200c-1 .6-1.500 1.200-1.500 2.300M12 18.200v.1"/>',
  wait: '<path d="M5 12h.1M12 12h.1M19 12h.1" stroke-width="3.400"/>',
};
const icon = (name) => `<svg class="icon" viewBox="0 0 24 24" aria-hidden="true">${icons[name]}</svg>`;

const $ = (id) => document.getElementById(id);
const esc = (s) => String(s).replace(/[&<>"]/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' })[c]);
const n = (x) => Number(x).toLocaleString('en-US');
const sum = (o) => Object.values(o).reduce((a, b) => a + b, 0);
const clock = (s) => `${Math.floor(s / 60)}:${String(s % 60).padStart(2, '0')}`;
const money = (cents) => `$${(cents / 100).toLocaleString('en-US', { minimumFractionDigits: 2 })}`;
const times = (s) => Math.round(s.changed_ms / s.unchanged_ms);
const short = (v) => v.replace(/ 00:00:00\+00$/, '').replace(/^\d{4}-(\d\d-\d\d \d\d:\d\d):00\+00$/, '$1');
const set = (id, html) => { if ($(id).innerHTML !== html) $(id).innerHTML = html; };
const still = matchMedia('(prefers-reduced-motion: reduce)');
const phone = matchMedia('(max-width: 720px)');

const EMPTY = { verdict: 'starting', reads: 0, checked: 0, waiting: 0, harmless: {}, unchecked: {}, problems: [], slow: [], unsure: [], copies: {} };
const LOOKS = {
  'do not switch': ['stop', 'cross', 'Do not switch'],
  'not enough proof': ['unsure', 'doubt', 'Not enough proof'],
  'no problems in what was checked': ['fine', 'check', 'No problems in what was checked'],
  starting: ['fine', 'wait', 'Listening to the app'],
};

let run, data, step = 0, timer, chosen;
const loaded = {};

const problemsOf = (r) => [...r.problems, ...r.slow.map((s) => ({ ...s, kind: 'much slower' }))]
  .sort((a, b) => (b.name === run.lead) - (a.name === run.lead));
const isStopped = (r) => Object.values(r.copies).some((c) => c.state === 'stopped updating');
const behind = (r) => Math.round(Math.max(0, ...Object.values(r.copies).map((c) => c.seconds_behind)));
const newName = () => (run.id === 'lost' ? 'Copy on the new server' : 'Upgraded copy');

/* Pieces of the detail card */

function table(answer, { mark = () => false, bad, none } = {}) {
  const body = answer.rows.map((row, i) => `<tr class="${mark(row, i) ? 'differs' : ''}">${row.map((v, k) => `<td${k === bad ? ' class="bad"' : ''}>${esc(short(v))}</td>`).join('')}</tr>`).join('');
  return `<table><thead><tr>${answer.fields.map((f) => `<th>${esc(f)}</th>`).join('')}</tr></thead>
    <tbody>${body || `<tr class="none"><td colspan="${answer.fields.length}">${none}</td></tr>`}</tbody></table>`;
}
const answers = (left, right) => `<div class="answers">
  <div class="answer old"><h5>Unchanged copy</h5><div class="scroll">${left}</div></div>
  <div class="answer new"><h5>${newName()}</h5><div class="scroll">${right}</div></div></div>`;
const PROOF = `<ul class="proof"><li>${icon('check')}Both copies held exactly the same changes</li>
  <li>${icon('check')}Different three times in a row</li><li>${icon('check')}Steady over 20 repeats on the unchanged copy</li></ul>`;
const reported = (body) => `<section><h4>${icon('check')}What pgrehearse reported</h4>${body}</section>`;
const byHand = (title, text, body) => `<section><h4>${icon('again')}Looked up by hand afterwards</h4><h3>${title}</h3><p>${text}</p>${body}</section>`;
const two = (...pairs) => `<dl class="two">${pairs.map(([k, v, cls = '']) => `<div><dt>${k}</dt><dd class="${cls}">${v}</dd></div>`).join('')}</dl>`;
const plans = (e, note = '') => `<details class="fold"><summary>Query plans, for engineers</summary>${note}<div class="answers">
  <div class="answer old"><h5>Unchanged copy</h5><pre>${esc(e.plans.unchanged.join('\n'))}</pre></div>
  <div class="answer new"><h5>${newName()}</h5><pre>${esc(e.plans.changed.join('\n'))}</pre></div></div></details>`;

const rowsOf = (p, side) => ({ fields: FIELDS[p.name], rows: (p[side] ?? []).map((r) => r.split(' | ')) });
const toolRows = (p, bad) => reported(answers(table(rowsOf(p, 'only_first')), table(rowsOf(p, 'only_second'), { bad, none: 'No rows' })) + PROOF);

const cards = {
  reference(p, e) {
    const near = (k) => `<ol>${e.neighbours[k].map((v) => `<li${v === p.example_args[0] ? ' class="it"' : ''}>${esc(v)}</li>`).join('')}</ol>`;
    return toolRows(p) + byHand('The payment is still there. The index misses it.',
      'An index is a sorted list. The two Linux systems sort text differently, so the new one takes a wrong turn in the old list.', `
      <div class="near"><div class="old"><h5>Order in the copied index</h5>${near('unchanged')}</div><div class="new"><h5>Order the new Linux expects</h5>${near('changed')}</div></div>
      <h5>The same question on the new server</h5>
      ${two(['With the index', '0 rows', 'bad'], ['Without the index', `${e.without_index.rows.length} row`])}
      ${plans(e, '<p>A copy that is loaded by replication builds its own index and does not have this fault. Copied data files do.</p>')}`);
  },
  names: (p, e) => reported('<p>The same shops, in another order. The query asks for A to Z.</p>' + PROOF)
    + byHand('The first six shops on each', 'One Linux puts capital letters first. The other ignores them.', answers(table(e.names.unchanged), table(e.names.changed))),
  days: (p, e) => toolRows(p, 1) + oneRow(e),
  total: (p, e) => toolRows(p, 1) + oneRow(e),
  customer: (p, e) => timed(p) + missingIndex(e),
  trap_order: (p, e) => timed(p) + missingIndex(e),
};

function oneRow(e) {
  const k = e.row.unchanged.fields.indexOf('amount');
  const [was, now] = [e.row.unchanged.rows[0], e.row.changed.rows[0]];
  return byHand(`One changed payment in ${n(e.payments)}`, `Payment ${esc(was[0])} was changed for this test. Every query that returns or adds up its amount is wrong.`,
    `<div class="pinpoint"><canvas id="dots" aria-hidden="true"></canvas>${two(['Unchanged copy', money(was[k])], ['Upgraded copy', money(now[k]), 'bad'])}</div>`);
}

const timed = (p) => reported(`<div class="times">
    <div class="old"><h5>Unchanged copy</h5><i><b data-bar></b></i><em data-old></em></div>
    <div class="new"><h5>Upgraded copy</h5><i><b></b></i><em data-new></em></div></div>
  <p>Median of <span data-samples></span> timed reads, for many customers. Both copies are asked at the same time and return the same rows.</p>`);
function fillTimes(p) {
  const at = (k) => $('card').querySelector(`[data-${k}]`);
  at('old').textContent = `${p.unchanged_ms.toFixed(2)} ms`;
  at('new').textContent = `${p.changed_ms.toFixed(2)} ms`;
  at('samples').textContent = n(p.samples);
  at('bar').style.width = `${100 * p.unchanged_ms / p.changed_ms}%`;
}
function missingIndex(e) {
  const [, dropped] = e.plans.changed.join('\n').match(/Rows Removed by Filter: (\d+)/);
  const [, loops] = e.plans.changed.join('\n').match(/Seq Scan on payments.*loops=(\d+)/);
  const wanted = e.changed.rows.length;
  return byHand('An index is missing', 'Without it, Postgres reads every payment to find those of one customer.',
    `<h5>Rows read to find ${wanted} payments of customer 777</h5>${two(['Unchanged copy', wanted], ['Upgraded copy', `about ${n(dropped * loops + wanted)}`, 'bad'])}${plans(e)}`);
}

function plain(p) {
  const rows = (list) => (list?.length ? list.map((r) => `<code>${esc(r)}</code>`).join('') : '<p>No row of its own</p>');
  return p.kind.startsWith('error') ? reported(answers('<p>Works</p>', `<p class="bad">${esc(p.kind)}</p>`)) : reported(answers(rows(p.only_first), rows(p.only_second)) + PROOF);
}

/* The section under the recording. Built once and then only filled in, so
   nothing a visitor opened or focused is thrown away while it plays. */

function evidence(r) {
  const found = problemsOf(r), box = $('found');
  const state = !step ? 'none' : run.id === 'noise' ? 'noise' : run.id === 'stopped' ? (isStopped(r) ? 'halted' : `behind${behind(r) > 2 ? behind(r) : 0}`) : found.length ? 'found' : 'clean';
  if (box.dataset.state !== run.id + state) {
    box.dataset.state = run.id + state;
    box.innerHTML = {
      none: '', clean: '<h2>Nothing found yet</h2>', noise: run.id === 'noise' && noise(), halted: '',
      found: `<h2>${run.head}</h2><div class="picks" id="picks" role="group" aria-label="Queries with a problem"></div><div class="card" id="card"></div>`,
    }[state] ?? (behind(r) > 2
      ? `<h2>Both copies are ${behind(r)} seconds behind</h2><p>It waits 10 seconds before it calls them stopped. Until then, answers that still match the live database count.</p>`
      : '<h2>Both copies are up to date</h2>');
  }
  if (state === 'noise') for (const c of NOISE) $(`n-${c.key}`).textContent = n(c.reasons.reduce((a, k) => a + (r.harmless[k] ?? 0), 0));
  if (state === 'halted') set('found', halted(r));
  if (state !== 'found') return;

  const shown = found.find((f) => f.name === chosen) ?? found[0];
  chosen = shown.name;
  const names = found.map((f) => f.name).join();
  if ($('picks').dataset.names !== names) {
    $('picks').dataset.names = names;
    $('picks').innerHTML = found.map((f) => `<button type="button" data-name="${f.name}"><b>${QUERIES[f.name] ?? 'Query'}</b><span>${esc(f.kind)}</span></button>`).join('');
    for (const b of $('picks').children) b.onclick = () => { chosen = b.dataset.name; draw(); };
  }
  for (const b of $('picks').children) b.setAttribute('aria-pressed', b.dataset.name === chosen);
  if ($('card').dataset.name !== chosen) {
    $('card').dataset.name = chosen;
    const sql = shown.query.replace(/\$(\d+)/g, (all, i) => (shown.example_args ? `'${shown.example_args[i - 1]}'` : all)).replace(/;$/, '');
    $('card').innerHTML = `<code class="sql">${esc(sql)}</code>` + (cards[chosen] ?? plain)(shown, data.evidence);
    dots();
  }
  if (shown.changed_ms) fillTimes(shown);
}

function noise() {
  return `<h2>Two correct databases, and answers that still differ</h2><div class="noise">${NOISE.map((c) => {
    const e = data.evidence[c.key], a = e.unchanged.rows, b = e.changed.rows;
    const first = Math.max(0, Math.min(a.findIndex((row, i) => String(row) !== String(b[i])) - 1, a.length - 4));
    const cut = (x) => ({ fields: x.fields, rows: x.rows.slice(first, first + 4) });
    const [left, right] = [cut(e.unchanged), cut(e.changed)];
    const mark = (theirs) => (row, i) => (c.joined ? theirs.rows[i]?.[0] !== row[0] : !theirs.rows.some((o) => String(o) === String(row)));
    const lines = c.joined ? `<svg class="joins" viewBox="0 0 40 ${30 * left.rows.length}" preserveAspectRatio="none" aria-hidden="true">${left.rows.map((row, i) => {
      const to = right.rows.findIndex((o) => o[0] === row[0]);
      return to < 0 ? '' : `<path d="M0 ${30 * i + 15}C20 ${30 * i + 15} 20 ${30 * to + 15} 40 ${30 * to + 15}"/>`;
    }).join('')}</svg>` : '<span></span>';
    return `<article><header><h3>${c.title}</h3><b id="n-${c.key}"></b></header><p>${c.why}</p>
      <details${phone.matches && c !== NOISE[0] ? '' : ' open'}><summary>Both answers</summary><code class="sql">${esc(e.query)}</code>
      <div class="scroll"><div class="side"><div class="old">${table(left, { mark: mark(right) })}</div>${lines}<div class="new">${table(right, { mark: mark(left) })}</div></div></div></details></article>`;
  }).join('')}</div>`;
}

function halted(r) {
  const at = data.steps.findIndex(isStopped), then = data.steps[at];
  const ignored = r.unchecked['a copy stopped updating'] - then.unchecked['a copy stopped updating'];
  const line = (data.evidence.log.changed[0] ?? '').replace(/^.*?ERROR:\s*/, '');
  return `<h2>The copies went stale, so it stopped judging</h2><ol class="story">
    <li><b>0:20</b><h3>A new table gets its first row</h3><p>The copies do not have that table. Postgres then stops copying changes, for every table.</p><code>${esc(line)}</code></li>
    <li><b>${clock(5 * (at + 1))}</b><h3>pgrehearse has noticed</h3><p>Old copies give old answers, which prove nothing.${ignored ? ` It left the next ${n(ignored)} reads unchecked.` : ''}</p></li>
    <li><b>1:00</b><h3>${esc(data.app['number of failed transactions'].split(' ')[0])} app requests failed</h3><p>The app's answers come from the live database, not from the copies. Until the copies are repaired, it keeps their missed changes on its disk.</p></li></ol>`;
}

function skipped(r) {
  const left = { ...r.unchecked };
  if (r.waiting) left['Still being checked when this report was printed'] = r.waiting;
  for (const u of r.unsure) left[`Could not be settled: ${QUERIES[u.name] ?? 'one query'}`] = u.count;
  const total = r.reads - r.checked;
  const aside = (r.harmless['answer changes every time'] ?? 0) + (r.harmless['stops early with no order given'] ?? 0);
  if (!$('why')) $('skipped').innerHTML = '<details class="fold" id="why"><summary id="why-line"></summary><dl id="why-list"></dl><p id="why-aside"></p></details>';
  $('why').hidden = !total;
  $('why-line').textContent = `Why ${n(total)} of ${n(r.reads)} reads were not checked`;
  $('why-aside').textContent = `The checked reads include ${n(aside)} that no tool can compare, such as random numbers or any ten rows. They are recognised and set aside.`;
  set('why-list', Object.entries(left).sort((a, b) => b[1] - a[1]).map(([k, v]) => `<div><dt>${esc(UNCHECKED[k] ?? k[0].toUpperCase() + k.slice(1))}</dt><dd>${n(v)}</dd></div>`).join(''));
}

/* The moving picture */

function flow(r) {
  const halt = isStopped(r), found = problemsOf(r).length > 0;
  const pill = !step ? 'waiting' : halt ? 'paused' : behind(r) > 2 ? 'waiting' : r.problems.length ? 'fault' : found ? 'slower' : 'no faults';
  const key = [run.id, !!timer, pill, phone.matches].join();
  if ($('flow').dataset.key === key) return;
  $('flow').dataset.key = key;
  const p = phone.matches
    ? { view: '0 24 360 324', app: [2, 28, 78, 58], tool: [116, 28, 128, 58], live: [276, 28, 82, 58], old: [14, 210, 128, 62], new: [206, 210, 128, 62], pill: [120, 298, 120, 46], feed: 350 }
    : { view: '0 24 560 344', app: [24, 28, 104, 64], tool: [214, 28, 132, 64], live: [432, 28, 104, 64], old: [66, 222, 128, 68], new: [366, 222, 128, 68], pill: [220, 314, 120, 50], feed: 516 };
  const [tx, ty, tw, th] = p.tool, bottom = ty + th, elbow = bottom + 68, top = p.old[1];
  const down = (from, to) => { const s = Math.sign(to - from) * 20; return `M${from} ${bottom}V${elbow - 20}Q${from} ${elbow} ${from + s} ${elbow}H${to - s}Q${to} ${elbow} ${to} ${elbow + 20}V${top}`; };
  const mid = (b) => b[0] + b[2] / 2, low = p.pill[1] + p.pill[3] / 2;
  const back = (from, to) => `M${from} ${top + p.old[3]}V${low - 20}Q${from} ${low} ${from + Math.sign(to - from) * 20} ${low}H${to}`;
  const w = {
    ask: `M${p.app[0] + p.app[2]} ${ty + th / 2}H${tx}`, live: `M${tx + tw} ${ty + th / 2}H${p.live[0]}`,
    old: down(tx + 18, mid(p.old)), new: down(tx + tw - 18, mid(p.new)),
    old2: back(mid(p.old), p.pill[0]), new2: back(mid(p.new), p.pill[0] + p.pill[2]),
  };
  const branch = top - 26, cut = bottom + 44;
  const feed = halt
    ? `<path class="feed" d="M${p.feed} ${bottom}V${cut - 10}"/><path class="cut" d="M${p.feed - 7} ${cut - 7}l14 14m0-14l-14 14"/>`
    : `<path class="feed" marker-end="url(#tip)" d="M${p.feed} ${bottom}V${top + p.new[3] / 2}H${p.new[0] + p.new[2] + 7}"/><path class="feed" marker-end="url(#tip)" d="M${p.feed} ${branch}H${p.old[0] + 28}Q${p.old[0] + 18} ${branch} ${p.old[0] + 18} ${branch + 10}V${top - 6}"/>`;
  const node = ([x, y, wd, h], title, sub, cls) => `<g class="node ${cls}"><rect x="${x}" y="${y}" width="${wd}" height="${h}" rx="12"/>
    <text x="${x + wd / 2}" y="${y + h / 2 + (sub ? -3 : 6)}">${title}</text>${sub ? `<text class="sub" x="${x + wd / 2}" y="${y + h / 2 + 17}">${sub}</text>` : ''}</g>`;
  const dot = (path, cls) => `<circle class="${cls}" r="4.500" style="offset-path:path('${path}')"/>`;
  const lost = run.id === 'lost';
  $('flow').innerHTML = `<svg class="${timer ? 'moving' : ''}" viewBox="${p.view}" role="img" aria-label="The app talks to the live database through pgrehearse, which repeats its reads on two copies and compares the answers">
    <defs><marker id="tip" viewBox="0 0 8 8" refX="5" refY="4" markerWidth="7" markerHeight="7" markerUnits="userSpaceOnUse" orient="auto"><path d="M0 0L8 4L0 8z"/></marker></defs>
    <g class="wires"><path d="${w.ask}"/><path d="${w.live}"/>${feed}
      <path class="old" d="${w.old}"/><path class="new" d="${w.new}"/><path class="old" d="${w.old2}"/><path class="new" d="${w.new2}"/></g>
    <g class="dots">${dot(w.ask, 'ask')}${dot(w.live, 'ask late')}${dot(w.old, 'old')}${dot(w.new, 'new')}${halt ? '' : dot(w.old2, 'old late') + dot(w.new2, 'new late')}</g>
    ${node(p.app, 'App', '', 'plain')}${node(p.tool, 'pgrehearse', '', 'tool')}${node(p.live, 'Live', 'Postgres 16', 'plain')}
    ${node(p.old, 'Unchanged', lost ? 'Alpine Linux' : 'Postgres 16', 'old')}${node(p.new, lost ? 'New server' : 'Upgraded', lost ? 'Debian Linux' : 'Postgres 17', 'new')}
    <g class="pill ${found ? 'bad' : ''} ${halt ? 'halt' : ''}"><rect x="${p.pill[0]}" y="${p.pill[1]}" width="${p.pill[2]}" height="${p.pill[3]}" rx="${p.pill[3] / 2}"/><text x="${mid(p.pill)}" y="${low + 5.500}">${pill}</text></g>
    <text class="tag" x="${mid(p.tool)}" y="${bottom + 26}">repeats</text><text class="tag" x="${mid(p.tool)}" y="${bottom + 43}">reads</text>
    <text class="tag" x="${mid(p.tool)}" y="${top - 8}">${halt ? 'changes stopped' : 'copies every change'}</text></svg>`;
}

function strands() {
  const steps = data.steps, last = steps.length, x = (i) => 1000 * i / last;
  const off = (r) => (problemsOf(r).length ? 36 : 0);
  const halt = steps.findIndex(isStopped), end = halt < 0 ? last : halt + 1;
  let amber = 'M0 16';
  for (let i = 0; i < end; i++) {
    const [a, b] = [i ? off(steps[i - 1]) : 0, off(steps[i])];
    amber += `C${x(i + 0.5)} ${16 + a} ${x(i + 0.5)} ${16 + b} ${x(i + 1)} ${16 + b}`;
  }
  const flat = '<path class="old" d="M0 10H1000"/><path class="new" d="M0 16H1000"/>';
  const real = `<path class="old" d="M0 10H${x(end)}"/><path class="new" d="${amber}"/>${end < last ? `<path class="gone" d="M${x(end) + 8} 13H1000"/>` : ''}`;
  const first = steps.findIndex((r) => problemsOf(r).length);
  const flags = halt >= 0 ? [[20, 'New table', 'calm before'], [5 * (halt + 1), `Noticed by ${clock(5 * (halt + 1))}`, 'calm']]
    : first >= 0 ? [[5 * (first + 1), `Found by ${clock(5 * (first + 1))}`, '']] : [];
  const svg = (id, inner) => `<svg id="${id}" class="${id}" viewBox="0 0 1000 58" preserveAspectRatio="none" aria-hidden="true">${inner}</svg>`;
  $('track').innerHTML = svg('ahead', flat) + svg('done', real)
    + flags.map(([t, text, cls]) => `<span class="flag ${cls}" data-at="${t}" style="left:${100 * t / (5 * last)}%">${text}</span>`).join('')
    + (halt < 0 ? `<span class="label old">Unchanged copy</span><span class="label new">${newName()}</span>` : `<span class="label gone flagged" data-at="${5 * (halt + 1)}">Not checked</span>`)
    + '<i id="now"></i>'
    + `<input id="seek" type="range" min="0" max="${last}" step="1" aria-label="Time in the recorded run">`;
  $('seek').oninput = (e) => { stop(); glide(false); step = +e.target.value; draw(); };
}

function draw() {
  const r = step ? data.steps[step - 1] : EMPTY, last = data.steps.length, found = problemsOf(r);
  const [look, mark, says] = LOOKS[r.verdict];
  $('verdict').className = `verdict ${look}`;
  set('mark', icon(look === 'fine' && behind(r) > 2 ? 'wait' : mark));
  if ($('says').textContent !== says) $('says').textContent = says;
  $('because').textContent = !step || (run.lead && !found.length) ? '' : run.says(r);
  set('counts', [
    ['Reads from the app', n(r.reads)], ['Checked', `${n(r.checked)}${step ? ` <small>${Math.round(100 * r.checked / r.reads)}%</small>` : ''}`],
    ['Harmless differences', n(sum(r.harmless))], ['Queries with a problem', n(found.length), found.length ? 'bad' : ''],
  ].map(([k, v, c = '']) => `<div class="${c}"><dt>${k}</dt><dd>${v}</dd></div>`).join(''));
  flow(r);
  $('done').style.clipPath = `inset(-10px ${100 - 100 * step / last}% -10px -6px)`;
  $('ahead').style.clipPath = `inset(-10px -6px -10px ${100 * step / last}%)`;
  $('now').style.left = `${100 * step / last}%`;
  $('seek').value = step;
  $('seek').setAttribute('aria-valuetext', `${clock(5 * step)}, ${says}`);
  for (const f of document.querySelectorAll('[data-at]')) f.classList.toggle('shown', 5 * step >= +f.dataset.at);
  $('clock').textContent = `${clock(5 * step)} of ${clock(5 * last)}`;
  const button = timer ? ['pause', 'Pause'] : step === last ? ['again', 'Play again'] : ['play', 'Play'];
  set('play', icon(button[0]));
  $('play').setAttribute('aria-label', button[1]);
  evidence(r);
  skipped(r);
}

function dots() {
  const canvas = $('dots');
  if (!canvas) return;
  const wide = canvas.clientWidth, tall = canvas.clientHeight, ratio = devicePixelRatio || 1;
  canvas.width = wide * ratio; canvas.height = tall * ratio;
  const c = canvas.getContext('2d');
  c.scale(ratio, ratio);
  const [px, py] = [3 + 6 * Math.floor(wide * 0.38 / 6), 3 + 6 * Math.floor(tall / 12)];
  for (let x = 3; x < wide - 2; x += 6) for (let y = 3; y < tall - 2; y += 6) {
    if (Math.hypot(x - px, y - py) < 10) continue;
    c.fillStyle = '#dba53a';
    c.fillRect(x, y, 2, 2);
  }
  c.fillStyle = '#c8301f';
  c.beginPath(); c.arc(px + 1, py + 1, 5, 0, 7); c.fill();
}

const glide = (on) => $('track').classList.toggle('glide', on);
function stop() { clearTimeout(timer); timer = null; }
function tick() {
  glide(true);
  step++;
  timer = step < data.steps.length ? setTimeout(tick, 1100) : null;
  draw();
}
function play() {
  glide(false);
  if (step === data.steps.length) step = 0;
  timer = setTimeout(tick, 700);
  draw();
}

function showTab() {
  const box = $('runs'), b = box.querySelector('[aria-pressed=true]');
  if (b) box.scrollTo({ left: b.offsetLeft - (box.clientWidth - b.offsetWidth) / 2 });
}

async function open(id) {
  stop();
  run = RUNS.find((r) => r.id === id) ?? RUNS[0];
  // The report printed on shutdown comes a moment after the app has stopped.
  data = loaded[run.id] ??= await fetch(`runs/${run.id}.json`).then((r) => r.json()).then((d) => ({ ...d, steps: d.steps.slice(0, 12) }));
  chosen = null;
  history.replaceState(null, '', `#${run.id}`);
  for (const b of $('runs').children) {
    const on = b.dataset.id === run.id;
    b.setAttribute('aria-pressed', on);
  }
  showTab();
  $('recorded').innerHTML = `A real run of one minute, replayed. A payments app sends 500 requests a second, and a report is printed every five seconds. ${run.setup} <a href="runs/${run.id}.json">Raw recording</a>`;
  strands();
  step = still.matches ? data.steps.length : 0;
  still.matches ? draw() : play();
}

$('runs').innerHTML = RUNS.map((r) => `<button type="button" data-id="${r.id}">${icon(r.icon)}<span><b>${r.title}</b><small>${r.hint}</small></span></button>`).join('');
for (const b of $('runs').children) b.onclick = () => open(b.dataset.id);
$('play').onclick = () => { if (timer) { stop(); draw(); } else play(); };
phone.onchange = () => data && draw();
addEventListener('resize', dots);
open(location.hash.slice(1));
// The tabs change width when their font arrives.
document.fonts.ready.then(() => showTab());
