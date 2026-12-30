// Shared scaffolding for the admin pages: page shell with a section nav and a
// low-space banner, a responsive table helper, Chinese event labels, and a
// common error handler (admin APIs answer 404 for non-admins, so a non-admin
// who reaches an admin route is bounced back to the overview).
import { adminStorage } from './api.js';
import { clear, errMsg, fmtBytes, h, toast } from './util.js';
import { userButton } from './user.js';

export const ADMIN_NAV = [
  { hash: '#/admin/users', label: '用户' },
  { hash: '#/admin/machines', label: '机器' },
  { hash: '#/admin/audit', label: '审计' },
  { hash: '#/admin/activity', label: '活动' },
  { hash: '#/admin/recordings', label: '录像' },
  { hash: '#/admin/storage', label: '存储' },
];

// Chinese labels for audit event types. Unknown events are shown as-is.
export const EVENT_LABELS = {
  login: '登录', logout: '登出', 'login.fail': '登录失败',
  'password.change': '改密码', 'password.reset': '重置密码',
  'user.create': '新建用户', 'user.update': '改用户', 'user.delete': '删除用户',
  'agent.add': '添加机器', 'agent.revoke': '吊销机器',
  'machine.call': 'RPC 调用', 'term.open': '打开终端', 'term.close': '关闭终端',
  'watch.open': '开始旁观', 'watch.close': '结束旁观',
  'record.config': '录制开关',
};
export function eventLabel(ev) {
  return EVENT_LABELS[ev] || ev || '—';
}

// adminShell builds the page chrome and returns { page, body, setBanner }.
// `body` is the container pages fill; `setBanner` shows an arbitrary node above it.
export function adminShell(active, title) {
  const banner = h('div', { class: 'admin-banner', hidden: true });
  const body = h('main', { class: 'admin-body' });
  const nav = h('nav', { class: 'admin-nav', 'aria-label': '管理面导航' },
    ADMIN_NAV.map((n) => h('a', {
      class: 'admin-tab' + (n.hash === active ? ' active' : ''),
      href: n.hash,
      'aria-current': n.hash === active ? 'page' : null,
    }, n.label)));
  const page = h('div', { class: 'page admin-page' },
    h('header', { class: 'topbar' },
      h('a', { class: 'icon-btn', href: '#/', 'aria-label': '返回总览' }, '‹'),
      h('div', { class: 'brand' }, h('span', null, title || '管理')),
      userButton()),
    nav, banner, body);
  const setBanner = (node) => {
    clear(banner);
    if (node) { banner.appendChild(node); banner.hidden = false; }
    else banner.hidden = true;
  };
  return { page, body, setBanner };
}

// loadStorageBanner fetches storage once and shows a red low-space warning via
// setBanner when the hub reports low_space. Best-effort; errors are ignored.
export function loadStorageBanner(setBanner) {
  adminStorage().then((s) => {
    if (!s || !s.low_space) return;
    setBanner(h('div', { class: 'lowspace' },
      h('strong', null, '磁盘空间不足'),
      h('span', null, `数据目录 ${fmtBytes(s.used_bytes)}，剩余 ${fmtBytes(s.free_bytes)} / ${fmtBytes(s.total_bytes)}。请尽快清理，否则录制可能停止。`),
      h('a', { class: 'btn btn-small', href: '#/admin/storage' }, '查看存储')));
  }).catch(() => {});
}

// handleAdminError returns true when it fully handled the error (401 / 404),
// so callers can `if (handleAdminError(e)) return;`.
export function handleAdminError(e) {
  if (!e) return false;
  if (e.status === 401) return true; // api layer already redirects to login
  if (e.status === 404) {
    toast('没有管理员权限', 'warn');
    location.hash = '#/';
    return true;
  }
  return false;
}

// table builds a responsive <table>. cols: [{key, label, cell?(row), cls?}].
// On narrow screens the wrapper scrolls horizontally.
export function table(cols, rows, { rowKey, onRow, empty = '没有数据' } = {}) {
  const wrap = h('div', { class: 'table-wrap' });
  if (!rows || rows.length === 0) {
    wrap.appendChild(h('div', { class: 'empty' }, empty));
    return wrap;
  }
  const thead = h('thead', null, h('tr', null, cols.map((c) => h('th', { class: c.cls }, c.label))));
  const tbody = h('tbody', null, rows.map((row) => {
    const tr = h('tr', onRow ? { class: 'row-click', tabindex: '0', role: 'button' } : null,
      cols.map((c) => h('td', { class: c.cls, 'data-label': c.label },
        c.cell ? c.cell(row) : (row[c.key] ?? ''))));
    if (onRow) {
      tr.addEventListener('click', () => onRow(row));
      tr.addEventListener('keydown', (e) => { if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); onRow(row); } });
    }
    return tr;
  }));
  wrap.appendChild(h('table', { class: 'admin-table' }, thead, tbody));
  return wrap;
}

// okBadge renders a pass/fail/neutral pill from an optional boolean.
export function okBadge(ok) {
  if (ok == null) return h('span', { class: 'muted' }, '—');
  return h('span', { class: 'pill ' + (ok ? 'pill-ok' : 'pill-bad') }, ok ? '成功' : '失败');
}

// standardErr toasts a readable message for an error the page didn't special-case.
export function standardErr(e, prefix) {
  if (e && e.status === 401) return;
  toast((prefix ? prefix + '：' : '') + errMsg(e), 'error');
}
