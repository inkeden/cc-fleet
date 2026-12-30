// Admin audit log "#/admin/audit": filterable, cursor-paginated audit rows.
import { adminAudit } from './api.js';
import { clear, fmtDateTime, h } from './util.js';
import { adminShell, eventLabel, handleAdminError, loadStorageBanner, okBadge, table } from './admin.js';

const PAGE = 100;

// Event types offered in the filter dropdown.
const EVENT_OPTS = [
  '', 'login', 'login.fail', 'logout', 'password.change', 'password.reset',
  'user.create', 'user.update', 'user.delete', 'agent.add', 'agent.revoke',
  'machine.call', 'term.open', 'term.close', 'watch.open', 'watch.close', 'record.config',
];

function toUnix(localStr) {
  if (!localStr) return '';
  const t = new Date(localStr).getTime();
  return isNaN(t) ? '' : Math.floor(t / 1000);
}

export function mountAdminAudit(root) {
  const { page, body, setBanner } = adminShell('#/admin/audit', '审计日志');
  root.appendChild(page);
  loadStorageBanner(setBanner);

  const f = {
    user: h('input', { class: 'input', type: 'text', placeholder: '用户', autocapitalize: 'off', autocomplete: 'off' }),
    machine: h('input', { class: 'input', type: 'text', placeholder: '机器', autocapitalize: 'off', autocomplete: 'off' }),
    q: h('input', { class: 'input', type: 'search', placeholder: '关键字（详情/方法）', autocapitalize: 'off', autocomplete: 'off' }),
    event: h('select', { class: 'input' }, EVENT_OPTS.map((e) => h('option', { value: e }, e ? eventLabel(e) : '全部事件'))),
    since: h('input', { class: 'input', type: 'datetime-local' }),
    until: h('input', { class: 'input', type: 'datetime-local' }),
  };
  const applyBtn = h('button', { class: 'btn btn-primary btn-small', type: 'submit' }, '筛选');
  const resetBtn = h('button', { class: 'btn btn-small', type: 'button' }, '重置');
  const filterForm = h('form', { class: 'filter-bar' },
    f.user, f.machine, f.event, f.q,
    h('label', { class: 'filter-time' }, h('span', null, '起'), f.since),
    h('label', { class: 'filter-time' }, h('span', null, '止'), f.until),
    h('div', { class: 'filter-actions' }, resetBtn, applyBtn));
  body.appendChild(filterForm);

  const tableHost = h('div', { class: 'admin-list' });
  const moreBtn = h('button', { class: 'btn btn-block more-btn', type: 'button', hidden: true }, '加载更多');
  body.appendChild(tableHost);
  body.appendChild(moreBtn);

  let disposed = false;
  let cursor = null; // before=id for the next page
  let rows = [];
  let loading = false;

  function params(before) {
    const p = { limit: PAGE };
    if (f.user.value.trim()) p.user = f.user.value.trim();
    if (f.machine.value.trim()) p.machine = f.machine.value.trim();
    if (f.event.value) p.event = f.event.value;
    if (f.q.value.trim()) p.q = f.q.value.trim();
    const since = toUnix(f.since.value); if (since) p.since = since;
    const until = toUnix(f.until.value); if (until) p.until = until;
    if (before != null) p.before = before;
    return p;
  }

  async function load(reset) {
    if (loading || disposed) return;
    loading = true;
    applyBtn.disabled = true; moreBtn.disabled = true;
    if (reset) { rows = []; cursor = null; tableHost.replaceChildren(h('div', { class: 'empty' }, '加载中…')); }
    try {
      const data = await adminAudit(params(reset ? null : cursor));
      if (disposed) return;
      const batch = Array.isArray(data) ? data : [];
      rows = reset ? batch : rows.concat(batch);
      cursor = rows.length ? rows[rows.length - 1].id : null;
      moreBtn.hidden = batch.length < PAGE;
      render();
    } catch (e) {
      if (handleAdminError(e)) return;
      tableHost.replaceChildren(h('div', { class: 'empty' }, '加载失败，' + (e && e.message)));
    } finally {
      loading = false; applyBtn.disabled = false; moreBtn.disabled = false;
    }
  }

  function render() {
    clear(tableHost);
    tableHost.appendChild(table([
      { label: '时间', cell: (r) => fmtDateTime(r.time), cls: 'col-time' },
      { label: '用户', cell: (r) => r.owner && r.owner !== r.user ? `${r.user} → ${r.owner}` : (r.user || '—') },
      { label: '事件', cell: (r) => h('span', { class: 'ev-tag' }, eventLabel(r.event)) },
      { label: '机器', cell: (r) => r.machine || '—' },
      { label: '方法', cell: (r) => r.method || '—', cls: 'mono-cell' },
      { label: '结果', cell: (r) => okBadge(r.ok) },
      { label: 'IP', cell: (r) => r.ip || '—', cls: 'mono-cell' },
      { label: '详情', cell: (r) => detail(r), cls: 'col-detail' },
    ], rows, { empty: '没有匹配的审计记录' }));
  }

  function detail(r) {
    const bits = [];
    if (r.session) bits.push(r.session);
    if (r.detail) bits.push(r.detail);
    if (r.error) bits.push('错误：' + r.error);
    return bits.length ? h('span', { title: bits.join(' · ') }, bits.join(' · ')) : '—';
  }

  filterForm.addEventListener('submit', (e) => { e.preventDefault(); load(true); });
  resetBtn.addEventListener('click', () => {
    for (const el of Object.values(f)) el.value = '';
    load(true);
  });
  moreBtn.addEventListener('click', () => load(false));

  load(true);
  return () => { disposed = true; };
}
