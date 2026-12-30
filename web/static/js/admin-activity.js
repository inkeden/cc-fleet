// Admin user activity "#/admin/activity": who viewed which page/session when.
import { adminActivity } from './api.js';
import { clear, fmtDateTime, h } from './util.js';
import { adminShell, handleAdminError, loadStorageBanner, table } from './admin.js';

const PAGE = 100;

function toUnix(localStr) {
  if (!localStr) return '';
  const t = new Date(localStr).getTime();
  return isNaN(t) ? '' : Math.floor(t / 1000);
}

// routeLabel turns a hash route into a readable description.
function routeLabel(route) {
  if (!route || route === '/') return '总览';
  let m = route.match(/^\/m\/([^/?]+)\/s\/(.+?)(?:\?|$)/);
  if (m) return `会话 ${decodeURIComponent(m[1])} / ${decodeURIComponent(m[2])}`;
  m = route.match(/^\/w\/([^/?]+)\/([^/?]+)\/(.+)$/);
  if (m) return `旁观 ${decodeURIComponent(m[2])} / ${decodeURIComponent(m[3])}`;
  if (route.startsWith('/machines')) return '机器管理';
  if (route === '/admin/users') return '用户管理';
  if (route === '/admin/machines') return '全部机器';
  if (route === '/admin/audit') return '审计日志';
  if (route === '/admin/activity') return '用户活动';
  if (route === '/admin/recordings') return '录像';
  if (route === '/admin/storage') return '存储';
  return route;
}

export function mountAdminActivity(root) {
  const { page, body, setBanner } = adminShell('#/admin/activity', '用户活动');
  root.appendChild(page);
  loadStorageBanner(setBanner);

  const f = {
    user: h('input', { class: 'input', type: 'text', placeholder: '用户', autocapitalize: 'off', autocomplete: 'off' }),
    q: h('input', { class: 'input', type: 'search', placeholder: '关键字（路由/目标）', autocapitalize: 'off', autocomplete: 'off' }),
    since: h('input', { class: 'input', type: 'datetime-local' }),
    until: h('input', { class: 'input', type: 'datetime-local' }),
  };
  const applyBtn = h('button', { class: 'btn btn-primary btn-small', type: 'submit' }, '筛选');
  const resetBtn = h('button', { class: 'btn btn-small', type: 'button' }, '重置');
  const filterForm = h('form', { class: 'filter-bar' },
    f.user, f.q,
    h('label', { class: 'filter-time' }, h('span', null, '起'), f.since),
    h('label', { class: 'filter-time' }, h('span', null, '止'), f.until),
    h('div', { class: 'filter-actions' }, resetBtn, applyBtn));
  body.appendChild(filterForm);

  const tableHost = h('div', { class: 'admin-list' });
  const moreBtn = h('button', { class: 'btn btn-block more-btn', type: 'button', hidden: true }, '加载更多');
  body.appendChild(tableHost);
  body.appendChild(moreBtn);

  let disposed = false;
  let cursor = null;
  let rows = [];
  let loading = false;

  function params(before) {
    const p = { limit: PAGE };
    if (f.user.value.trim()) p.user = f.user.value.trim();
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
      const data = await adminActivity(params(reset ? null : cursor));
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
      { label: '用户', cell: (r) => r.user || '—' },
      { label: '页面', cell: (r) => routeLabel(r.route) },
      { label: '目标', cell: (r) => r.target || '—', cls: 'mono-cell' },
      { label: '路由', cell: (r) => r.route || '—', cls: 'mono-cell col-detail' },
      { label: 'IP', cell: (r) => r.ip || '—', cls: 'mono-cell' },
    ], rows, { empty: '没有匹配的活动记录' }));
  }

  filterForm.addEventListener('submit', (e) => { e.preventDefault(); load(true); });
  resetBtn.addEventListener('click', () => { for (const el of Object.values(f)) el.value = ''; load(true); });
  moreBtn.addEventListener('click', () => load(false));

  load(true);
  return () => { disposed = true; };
}
