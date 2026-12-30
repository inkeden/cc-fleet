// Admin recordings "#/admin/recordings": list recorded session segments and
// replay them (asciicast v2) with play/pause, seek, speed and full-text search.
import { adminRecordings, fetchCast } from './api.js';
import { clear, errMsg, fmtBytes, fmtClock, fmtDate, fmtDuration, h, toast } from './util.js';
import { adminShell, handleAdminError, loadStorageBanner, table } from './admin.js';
import { makeTerm, termAvailable } from './xterm-common.js';

function toUnix(localStr) {
  if (!localStr) return '';
  const t = new Date(localStr).getTime();
  return isNaN(t) ? '' : Math.floor(t / 1000);
}

export function mountAdminRecordings(root) {
  const { page, body, setBanner } = adminShell('#/admin/recordings', '会话录像');
  root.appendChild(page);
  loadStorageBanner(setBanner);

  const listView = h('div', { class: 'rec-list-view' });
  const playerView = h('div', { class: 'rec-player-view', hidden: true });
  body.appendChild(listView);
  body.appendChild(playerView);

  const f = {
    owner: h('input', { class: 'input', type: 'text', placeholder: '用户', autocapitalize: 'off', autocomplete: 'off' }),
    machine: h('input', { class: 'input', type: 'text', placeholder: '机器', autocapitalize: 'off', autocomplete: 'off' }),
    session: h('input', { class: 'input', type: 'text', placeholder: '会话', autocapitalize: 'off', autocomplete: 'off' }),
    since: h('input', { class: 'input', type: 'datetime-local' }),
    until: h('input', { class: 'input', type: 'datetime-local' }),
  };
  const applyBtn = h('button', { class: 'btn btn-primary btn-small', type: 'submit' }, '筛选');
  const resetBtn = h('button', { class: 'btn btn-small', type: 'button' }, '重置');
  const filterForm = h('form', { class: 'filter-bar' },
    f.owner, f.machine, f.session,
    h('label', { class: 'filter-time' }, h('span', null, '起'), f.since),
    h('label', { class: 'filter-time' }, h('span', null, '止'), f.until),
    h('div', { class: 'filter-actions' }, resetBtn, applyBtn));
  const tableHost = h('div', { class: 'admin-list' });
  listView.appendChild(filterForm);
  listView.appendChild(tableHost);

  let disposed = false;
  let destroyPlayer = null;

  function params() {
    const p = {};
    if (f.owner.value.trim()) p.owner = f.owner.value.trim();
    if (f.machine.value.trim()) p.machine = f.machine.value.trim();
    if (f.session.value.trim()) p.session = f.session.value.trim();
    const since = toUnix(f.since.value); if (since) p.since = since;
    const until = toUnix(f.until.value); if (until) p.until = until;
    return p;
  }

  async function load() {
    tableHost.replaceChildren(h('div', { class: 'empty' }, '加载中…'));
    try {
      const data = await adminRecordings(params());
      if (disposed) return;
      render(Array.isArray(data) ? data : []);
    } catch (e) {
      if (handleAdminError(e)) return;
      tableHost.replaceChildren(h('div', { class: 'empty' }, '加载失败，' + errMsg(e)));
    }
  }

  function render(recs) {
    clear(tableHost);
    tableHost.appendChild(table([
      { label: '会话', cell: (r) => r.name || r.session || '—' },
      { label: '用户/机器', cell: (r) => `${r.owner} / ${r.machine}` },
      { label: '开始', cell: (r) => fmtDate(r.start), cls: 'col-time' },
      { label: '时长', cell: (r) => r.end ? fmtDuration(r.end - r.start) : h('span', { class: 'pill pill-ok' }, '录制中') },
      { label: '大小', cell: (r) => fmtBytes(r.bytes) },
      { label: '尺寸', cell: (r) => r.cols && r.rows ? `${r.cols}×${r.rows}` : '—', cls: 'mono-cell' },
    ], recs, { empty: '没有匹配的录像', onRow: (r) => openPlayer(r) }));
  }

  function openPlayer(rec) {
    listView.hidden = true;
    playerView.hidden = false;
    clear(playerView);
    if (destroyPlayer) { destroyPlayer(); destroyPlayer = null; }
    destroyPlayer = buildPlayer(playerView, rec, closePlayer);
  }
  function closePlayer() {
    if (destroyPlayer) { destroyPlayer(); destroyPlayer = null; }
    playerView.hidden = true;
    listView.hidden = false;
  }

  filterForm.addEventListener('submit', (e) => { e.preventDefault(); load(); });
  resetBtn.addEventListener('click', () => { for (const el of Object.values(f)) el.value = ''; load(); });

  load();
  return () => { disposed = true; if (destroyPlayer) destroyPlayer(); };
}

// ---- asciicast parsing ----
// Returns { header, events:[{time,data}] } for output ('o') events.
function parseCast(text) {
  const lines = text.split('\n');
  let header = { width: 80, height: 24 };
  const events = [];
  for (const line of lines) {
    const t = line.trim();
    if (!t) continue;
    let v;
    try { v = JSON.parse(t); } catch { continue; }
    if (Array.isArray(v)) {
      if (v[1] === 'o') events.push({ time: Number(v[0]) || 0, data: String(v[2]) });
    } else if (v && typeof v === 'object' && (v.version || v.width || v.height)) {
      header = v;
    }
  }
  return { header, events };
}

// normalizeHits accepts several plausible shapes for the ?q= search result and
// returns [{time, text}]. (Exact shape is a contract question — see report.)
function normalizeHits(raw) {
  let arr = raw;
  if (raw && !Array.isArray(raw)) arr = raw.matches || raw.hits || raw.results || [];
  if (!Array.isArray(arr)) return [];
  return arr.map((x) => {
    if (typeof x === 'number') return { time: x, text: '' };
    if (Array.isArray(x)) return { time: Number(x[0]) || 0, text: String(x[1] || '') };
    return { time: Number(x.time ?? x.t ?? 0) || 0, text: String(x.text || x.line || '') };
  }).filter((x) => !isNaN(x.time));
}

// buildPlayer renders the player UI into `mount`; returns a cleanup function.
function buildPlayer(mount, rec, onBack) {
  const backBtn = h('button', { class: 'btn btn-small', type: 'button' }, '‹ 返回列表');
  backBtn.addEventListener('click', onBack);
  const title = h('div', { class: 'rec-title' },
    h('strong', null, rec.name || rec.session || '录像'),
    h('span', { class: 'muted' }, `${rec.owner} / ${rec.machine} · ${fmtDate(rec.start)}`));

  const host = h('div', { class: 'rec-term' });
  const playBtn = h('button', { class: 'btn btn-primary btn-small', type: 'button', disabled: true }, '播放');
  const timeLabel = h('span', { class: 'rec-time mono' }, '0:00 / 0:00');
  const seek = h('input', { class: 'rec-seek', type: 'range', min: '0', max: '1000', value: '0', step: '1', disabled: true });
  const speedBtns = [0.5, 1, 2, 4].map((sp) => {
    const b = h('button', { class: 'seg-btn', type: 'button', 'aria-pressed': String(sp === 1) }, sp + '×');
    b.dataset.speed = String(sp);
    return b;
  });
  const searchInput = h('input', { class: 'input', type: 'search', placeholder: '搜索输出内容，回车跳转', autocapitalize: 'off', autocomplete: 'off', spellcheck: 'false' });
  const searchForm = h('form', { class: 'rec-search' }, searchInput, h('button', { class: 'btn btn-small', type: 'submit' }, '搜索'));
  const hitsBox = h('div', { class: 'rec-hits', hidden: true });

  mount.appendChild(h('div', { class: 'rec-player' },
    h('div', { class: 'rec-player-head' }, backBtn, title),
    h('div', { class: 'rec-term-wrap' }, host),
    h('div', { class: 'rec-controls' },
      playBtn,
      h('div', { class: 'rec-seek-row' }, seek, timeLabel),
      h('div', { class: 'seg rec-speed' }, speedBtns)),
    searchForm, hitsBox));

  const state = {
    disposed: false, events: [], duration: 0, cur: 0, idx: 0,
    playing: false, speed: 1, raf: 0, startWall: 0, baseTime: 0, termApi: null,
  };

  if (!termAvailable()) {
    host.appendChild(h('div', { class: 'empty' }, '终端组件加载失败，无法回放。'));
  } else {
    state.termApi = makeTerm(host, { fontSize: window.matchMedia('(max-width: 600px)').matches ? 12 : 13, scrollback: 2000 });
  }

  // Load the cast.
  (async () => {
    try {
      const text = await fetchCast(rec.id);
      if (state.disposed) return;
      const { header, events } = parseCast(text);
      state.events = events;
      state.duration = events.length ? events[events.length - 1].time : 0;
      if (state.termApi) {
        try { state.termApi.term.resize(header.width || 80, header.height || 24); } catch { /* ignore */ }
      }
      playBtn.disabled = false;
      seek.disabled = false;
      updateTime();
      if (events.length) play();
    } catch (e) {
      if (e && e.status === 401) return;
      host.replaceChildren(h('div', { class: 'empty' }, '录像加载失败：' + errMsg(e)));
    }
  })();

  function writeUpTo(target) {
    // Rebuild terminal state from the start up to `target` seconds.
    const term = state.termApi && state.termApi.term;
    if (term) term.reset();
    let i = 0;
    let buf = '';
    while (i < state.events.length && state.events[i].time <= target) { buf += state.events[i].data; i++; }
    if (term && buf) term.write(buf);
    state.idx = i;
    state.cur = target;
  }

  function tick() {
    state.raf = 0;
    if (!state.playing || state.disposed) return;
    const elapsed = state.baseTime + (performance.now() - state.startWall) / 1000 * state.speed;
    const term = state.termApi && state.termApi.term;
    let buf = '';
    while (state.idx < state.events.length && state.events[state.idx].time <= elapsed) {
      buf += state.events[state.idx].data; state.idx++;
    }
    if (term && buf) term.write(buf);
    state.cur = Math.min(elapsed, state.duration);
    updateTime();
    if (state.idx >= state.events.length || state.cur >= state.duration) { pause(); state.cur = state.duration; updateTime(); return; }
    state.raf = requestAnimationFrame(tick);
  }

  function play() {
    if (state.playing || !state.events.length) return;
    if (state.cur >= state.duration) seekTo(0);
    state.playing = true;
    state.baseTime = state.cur;
    state.startWall = performance.now();
    playBtn.textContent = '暂停';
    state.raf = requestAnimationFrame(tick);
  }
  function pause() {
    state.playing = false;
    if (state.raf) { cancelAnimationFrame(state.raf); state.raf = 0; }
    playBtn.textContent = '播放';
  }
  function seekTo(t) {
    t = Math.max(0, Math.min(state.duration, t));
    writeUpTo(t);
    updateTime();
    if (state.playing) { state.baseTime = t; state.startWall = performance.now(); }
  }
  function updateTime() {
    timeLabel.textContent = `${fmtClock(state.cur)} / ${fmtClock(state.duration)}`;
    if (!seek.matches(':active')) seek.value = String(state.duration ? Math.round(state.cur / state.duration * 1000) : 0);
  }

  playBtn.addEventListener('click', () => { state.playing ? pause() : play(); });
  seek.addEventListener('input', () => { seekTo(Number(seek.value) / 1000 * state.duration); });
  for (const b of speedBtns) {
    b.addEventListener('click', () => {
      state.speed = Number(b.dataset.speed);
      speedBtns.forEach((x) => x.setAttribute('aria-pressed', String(x === b)));
      if (state.playing) { state.baseTime = state.cur; state.startWall = performance.now(); }
    });
  }

  // ---- search ----
  searchForm.addEventListener('submit', async (e) => {
    e.preventDefault();
    const q = searchInput.value.trim();
    if (!q) { hitsBox.hidden = true; clear(hitsBox); return; }
    hitsBox.hidden = false;
    hitsBox.replaceChildren(h('div', { class: 'muted' }, '搜索中…'));
    try {
      const res = await fetchCast(rec.id, q);
      if (state.disposed) return;
      let hits;
      try { hits = normalizeHits(JSON.parse(res)); } catch { hits = []; }
      renderHits(hits, q);
    } catch (ex) {
      if (ex && ex.status === 401) return;
      hitsBox.replaceChildren(h('div', { class: 'muted' }, '搜索失败：' + errMsg(ex)));
    }
  });
  function renderHits(hits, q) {
    clear(hitsBox);
    if (!hits.length) { hitsBox.appendChild(h('div', { class: 'muted' }, `没有找到“${q}”`)); return; }
    hitsBox.appendChild(h('div', { class: 'muted' }, `命中 ${hits.length} 处，点击跳转：`));
    for (const hit of hits) {
      const b = h('button', { class: 'hit', type: 'button' },
        h('span', { class: 'hit-time mono' }, fmtClock(hit.time)),
        h('span', { class: 'hit-text' }, hit.text || ''));
      b.addEventListener('click', () => { pause(); seekTo(hit.time); toast(`跳到 ${fmtClock(hit.time)}`, 'ok', 1200); });
      hitsBox.appendChild(b);
    }
  }

  return () => {
    state.disposed = true;
    pause();
    if (state.termApi) state.termApi.dispose();
  };
}
