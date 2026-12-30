// Machine control page "#/c/<machine>/<tool>": the M4 system tools (metrics,
// processes, services, files, log tail, port forwards) for one machine. An
// admin opens another user's machine with ?owner=<user>.
import { h } from './util.js';
import { userButton } from './user.js';
import { mountSysInfo } from './sysinfo.js';
import { mountProcs } from './procs.js';
import { mountServices } from './services.js';
import { mountFiles } from './files.js';
import { mountTail } from './tail.js';
import { mountForwards } from './forwards.js';
import { mountRemote } from './remote.js';

const TOOLS = [
  { key: 'sys', label: '系统', mount: mountSysInfo },
  { key: 'proc', label: '进程', mount: mountProcs },
  { key: 'svc', label: '服务', mount: mountServices },
  { key: 'files', label: '文件', mount: mountFiles },
  { key: 'tail', label: '日志', mount: mountTail },
  { key: 'fwd', label: '转发', mount: mountForwards },
  { key: 'rd', label: '远程桌面', mount: mountRemote },
];

// controlHash builds "#/c/<machine>/<tool>" with ?owner= and extra params.
export function controlHash(machine, tool, { owner = '', ...params } = {}) {
  const q = new URLSearchParams();
  if (owner) q.set('owner', owner);
  for (const [k, v] of Object.entries(params)) {
    if (v != null && v !== '') q.set(k, String(v));
  }
  const s = q.toString();
  return `#/c/${encodeURIComponent(machine)}/${tool}${s ? '?' + s : ''}`;
}

export function mountControl(root, { machine, tool, query }) {
  const owner = query.get('owner') || '';
  const def = TOOLS.find((t) => t.key === tool) || TOOLS[0];

  const nav = h('nav', { class: 'admin-nav', 'aria-label': '机器控制导航' },
    TOOLS.map((t) => h('a', {
      class: 'admin-tab' + (t.key === def.key ? ' active' : ''),
      href: controlHash(machine, t.key, { owner }),
      'aria-current': t.key === def.key ? 'page' : null,
    }, t.label)));

  const titleText = owner ? `${owner} · ${machine}` : machine;
  const body = h('main', { class: 'admin-body ctl-body' });
  const page = h('div', { class: 'page' },
    h('header', { class: 'topbar' },
      h('a', { class: 'icon-btn', href: owner ? '#/?all=1' : '#/', 'aria-label': '返回总览' }, '‹'),
      h('div', { class: 'brand' }, h('span', { class: 'ctl-title' }, titleText)),
      userButton()),
    nav, body);
  root.appendChild(page);
  document.title = `${machine} 控制 — cc-fleet`;

  // Tools navigate with location.hash = controlHash(...) (re-routes) or manage
  // their own in-page state with history.replaceState (no re-route); ctx just
  // carries the machine/owner/query they need.
  const ctx = { machine, owner, query };

  let cleanup = null;
  try {
    cleanup = def.mount(body, ctx) || null;
  } catch (e) {
    body.appendChild(h('div', { class: 'empty' }, '页面加载失败：' + (e && e.message)));
  }

  return () => {
    document.title = 'cc-fleet';
    if (cleanup) { try { cleanup(); } catch { /* ignore */ } }
  };
}
