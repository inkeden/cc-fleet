// Events page "#/events": the user's recent Claude/Codex activity, newest
// first, each row deep-linking to its session terminal. Filter by machine /
// session / type; admins can switch to all users. Paginated with before=id.
import { getEvents } from './api.js';
import { clear, errMsg, h, relTime, sessionHash, toast } from './util.js';
import { isAdmin, userButton } from './user.js';

const PAGE = 50;

// Chinese labels per event type (notification splits on notif).
const TYPE_OPTS = [
  { key: '', label: '全部类型' },
  { key: 'permission', label: '等待批准' },
  { key: 'notification', label: '通知' },
  { key: 'stop', label: '轮次结束' },
  { key: 'turn_complete', label: '轮次结束' },
  { key: 'prompt', label: '提交提示' },
  { key: 'session_start', label: '会话开始' },
  { key: 'session_end', label: '会话结束' },
];

function typeInfo(r) {
  switch (r.type) {
    case 'permission': return { label: '等待批准', cls: 't-approval' };
    case 'notification':
      if (r.notif === 'permission_prompt') return { label: '等待批准', cls: 't-approval' };
      if (r.notif === 'idle_prompt') return { label: '空闲提示', cls: 't-idle' };
      return { label: '通知', cls: '' };
    case 'stop': return { label: '轮次结束', cls: 't-stop' };
    case 'turn_complete': return { label: '轮次结束', cls: 't-stop' };
    case 'prompt': return { label: '提交提示', cls: 't-prompt' };
    case 'session_start': return { label: '会话开始', cls: 't-start' };
    case 'session_end': return { label: '会话结束', cls: 't-end' };
    default: return { label: r.type || '事件', cls: '' };
  }
}

// summary picks the most useful one-line text for a row.
function summary(r) {
  if (r.command) return '$ ' + r.command;
  if (r.message) return r.message;
  if (r.tool) return '工具：' + r.tool;
  if (r.title) return r.title;
  return '';
}

function relFromTime(s) {
  const t = Date.parse(s);
  return isNaN(t) ? (s || '') : relTime(t / 1000);
}

export function mountEvents(root) {
  const admin = isAdmin();
  let allUsers = false;
  let disposed = false;
  let cursor = null;
  let rows = [];
  let loading = false;

  const f = {
    machine: h('input', { class: 'input', type: 'text', placeholder: '机器', autocapitalize: 'off', autocomplete: 'off', spellcheck: 'false' }),
    session: h('input', { class: 'input', type: 'text', placeholder: '会话', autocapitalize: 'off', autocomplete: 'off', spellcheck: 'false' }),
    type: h('select', { class: 'input' }, TYPE_OPTS.map((t) => h('option', { value: t.key }, t.label))),
  };
  const applyBtn = h('button', { class: 'btn btn-primary btn-small', type: 'submit' }, '筛选');
  const resetBtn = h('button', { class: 'btn btn-small', type: 'button' }, '重置');
  const filterForm = h('form', { class: 'filter-bar' },
    f.machine, f.session, f.type,
    h('div', { class: 'filter-actions' }, resetBtn, applyBtn));

  // Admin scope toggle (mine / all users).
  let scopeBar = null;
  let syncScope = () => {};
  if (admin) {
    const mk = (label, wantAll) => {
      const b = h('button', { class: 'seg-btn', type: 'button' }, label);
      b.addEventListener('click', () => { if (allUsers !== wantAll) { allUsers = wantAll; syncScope(); load(true); } });
      return b;
    };
    const mine = mk('我的事件', false);
    const all = mk('所有用户', true);
    syncScope = () => {
      mine.setAttribute('aria-pressed', String(!allUsers));
      all.setAttribute('aria-pressed', String(allUsers));
    };
    syncScope();
    scopeBar = h('div', { class: 'scope-bar' }, h('div', { class: 'seg' }, mine, all));
  }

  const listHost = h('div', { class: 'events-list' });
  const moreBtn = h('button', { class: 'btn btn-block more-btn', type: 'button', hidden: true }, '加载更多');

  const page = h('div', { class: 'page' },
    h('header', { class: 'topbar' },
      h('a', { class: 'icon-btn', href: '#/', 'aria-label': '返回总览' }, '‹'),
      h('div', { class: 'brand' }, h('span', null, '活动事件')),
      userButton()),
    scopeBar,
    filterForm,
    listHost,
    moreBtn);
  root.appendChild(page);

  function params(before) {
    const p = { limit: PAGE };
    if (f.machine.value.trim()) p.machine = f.machine.value.trim();
    if (f.session.value.trim()) p.session = f.session.value.trim();
    if (f.type.value) p.type = f.type.value;
    if (admin && allUsers) p.all = '1';
    if (before != null) p.before = before;
    return p;
  }

  async function load(reset) {
    if (loading || disposed) return;
    loading = true;
    applyBtn.disabled = true; moreBtn.disabled = true;
    if (reset) { rows = []; cursor = null; clear(listHost); listHost.appendChild(h('div', { class: 'empty' }, '加载中…')); }
    try {
      const data = await getEvents(params(reset ? null : cursor));
      if (disposed) return;
      const batch = Array.isArray(data) ? data : [];
      rows = reset ? batch : rows.concat(batch);
      cursor = rows.length ? rows[rows.length - 1].id : null;
      moreBtn.hidden = batch.length < PAGE;
      render();
    } catch (e) {
      if (disposed || e.status === 401) return;
      clear(listHost);
      listHost.appendChild(h('div', { class: 'empty' }, '加载失败：' + errMsg(e)));
      if (e.status !== 404) toast(errMsg(e), 'error');
    } finally {
      loading = false; applyBtn.disabled = false; moreBtn.disabled = false;
    }
  }

  function render() {
    clear(listHost);
    if (rows.length === 0) { listHost.appendChild(h('div', { class: 'empty' }, '没有事件')); return; }
    for (const r of rows) listHost.appendChild(renderRow(r));
  }

  function renderRow(r) {
    const ti = typeInfo(r);
    const ownerPrefix = (admin && allUsers && r.owner) ? r.owner + ' · ' : '';
    const sub = summary(r);
    const metaBits = [ownerPrefix + r.machine, r.agent === 'claude' ? 'Claude' : r.agent === 'codex' ? 'Codex' : r.agent].filter(Boolean);
    const href = r.session
      ? sessionHash(r.machine, r.session) + (admin && allUsers && r.owner ? `?owner=${encodeURIComponent(r.owner)}` : '')
      : null;
    const inner = [
      h('div', { class: 'event-main' },
        h('div', { class: 'event-top' },
          h('span', { class: 'event-type ' + ti.cls }, ti.label),
          h('span', { class: 'event-sess' }, r.name || r.session || '（未知会话）')),
        h('div', { class: 'event-meta muted' }, metaBits.join(' · ')),
        sub ? h('div', { class: 'event-msg' }, sub) : null),
      h('span', { class: 'event-time' }, relFromTime(r.time)),
    ];
    if (href) return h('a', { class: 'event-item', href }, inner);
    return h('div', { class: 'event-item event-nolink', title: '该事件没有关联会话' }, inner);
  }

  filterForm.addEventListener('submit', (e) => { e.preventDefault(); load(true); });
  resetBtn.addEventListener('click', () => {
    f.machine.value = ''; f.session.value = ''; f.type.value = '';
    load(true);
  });
  moreBtn.addEventListener('click', () => load(false));

  load(true);
  return () => { disposed = true; };
}
