// Overview page "#/": all machines and their sessions, polled every 3s.
// Admins can switch to "all users" (#/?all=1), grouped by owner.
import { getMachines, setMachinesCache, machinesCache } from './api.js';
import { clear, errMsg, fmtDate, h, relTime, sessionHash, shortPath, toast } from './util.js';
import { openCreateDialog } from './create.js';
import { controlHash } from './control.js';
import { openInstallHelp } from './machines.js';
import { isAdmin, userButton } from './user.js';
import { statusBadge, statusRank } from './status.js';
import { maybeShowIOSInstallHint } from './install.js';

const POLL_MS = 3000;
// Per-machine collapsed state, kept across navigations (name -> bool).
const collapsed = new Map();
let lastQuery = '';
let statusFilter = ''; // '' | running | waiting_input | waiting_approval | ended

// Status filter chips shown above the session list.
const STATUS_CHIPS = [
  { key: '', label: '全部' },
  { key: 'waiting_approval', label: '待批准' },
  { key: 'running', label: '运行中' },
  { key: 'waiting_input', label: '待输入' },
];

export function mountOverview(root, { all = false } = {}) {
  // Only admins may list every user's machines.
  const allMode = all && isAdmin();
  let machines = allMode ? null : machinesCache();
  let error = null;
  let timer = null;
  let disposed = false;
  let lastKey = '';

  const search = h('input', {
    class: 'input search', type: 'search', placeholder: '搜索会话名 / 目录 / 命令',
    autocapitalize: 'off', autocorrect: 'off', spellcheck: 'false', enterkeyhint: 'search', value: lastQuery,
  });
  const status = h('span', { class: 'conn-status', title: '' });
  const searchbar = h('div', { class: 'searchbar' }, search);
  const list = h('main', { class: 'overview' });

  // Status filter chips (with live counts). Each toggles statusFilter.
  const chipEls = new Map();
  const statusbar = h('div', { class: 'status-filter', role: 'group', 'aria-label': '按状态筛选' },
    STATUS_CHIPS.map((c) => {
      const count = c.key ? h('span', { class: 'chip-count' }, '') : null;
      const b = h('button', { class: 'chip', type: 'button', 'aria-pressed': String(statusFilter === c.key) },
        c.label, count);
      b.addEventListener('click', () => {
        statusFilter = statusFilter === c.key ? '' : c.key;
        for (const [k, el] of chipEls) el.btn.setAttribute('aria-pressed', String(statusFilter === k));
        render(true);
      });
      chipEls.set(c.key, { btn: b, count });
      return b;
    }));

  // Admin scope toggle (mine / all users).
  let scopeBar = null;
  if (isAdmin()) {
    const mk = (label, active, hash) => {
      const b = h('button', { class: 'seg-btn', type: 'button', 'aria-pressed': String(active) }, label);
      b.addEventListener('click', () => { if (!active) location.hash = hash; });
      return b;
    };
    scopeBar = h('div', { class: 'scope-bar' },
      h('div', { class: 'seg' }, mk('我的机器', !allMode, '#/'), mk('所有用户', allMode, '#/?all=1')));
  }

  // Stable slot (not re-rendered) for the one-time iOS add-to-home-screen hint.
  const hintSlot = h('div', { class: 'install-slot' });
  root.appendChild(h('div', { class: 'page' },
    h('header', { class: 'topbar' },
      h('div', { class: 'brand' }, h('img', { src: 'icons/icon.svg', alt: '' }), h('span', null, 'cc-fleet'), status),
      userButton()),
    scopeBar,
    hintSlot,
    searchbar,
    statusbar,
    list));
  maybeShowIOSInstallHint(hintSlot);

  search.addEventListener('input', () => {
    lastQuery = search.value;
    render(true);
  });

  async function poll() {
    timer = null;
    if (disposed) return;
    try {
      const data = await getMachines(allMode);
      if (disposed) return;
      machines = Array.isArray(data) ? data : [];
      // In all-users mode the list isn't the current user's own machines, so it
      // must not overwrite the shared cache used by the session page.
      if (!allMode) setMachinesCache(machines);
      if (error) toast('已重新连接到 Hub', 'ok');
      error = null;
    } catch (e) {
      if (disposed || e.status === 401) return;
      if (!error) toast(errMsg(e), 'error');
      error = e;
    }
    render(false);
    schedule();
  }
  function schedule() {
    if (disposed || timer || document.hidden) return;
    timer = setTimeout(poll, POLL_MS);
  }
  function onVisibility() {
    if (!document.hidden && !timer) poll();
  }
  document.addEventListener('visibilitychange', onVisibility);

  function render(force) {
    status.className = 'conn-status ' + (error ? 'bad' : machines ? 'good' : '');
    status.title = error ? errMsg(error) : '已连接';
    status.textContent = error ? '连接中断' : '';
    const q = search.value.trim().toLowerCase();
    const key = JSON.stringify([machines, q, statusFilter, [...collapsed]]);
    if (!force && key === lastKey) return;
    lastKey = key;
    clear(list);
    if (!machines) {
      list.appendChild(h('div', { class: 'empty' }, error ? errMsg(error) : '加载中…'));
      return;
    }
    searchbar.hidden = machines.length === 0;
    updateChipCounts();
    statusbar.hidden = machines.length === 0;
    if (machines.length === 0) {
      if (allMode) { list.appendChild(h('div', { class: 'empty' }, '还没有任何用户的机器。')); return; }
      list.appendChild(h('div', { class: 'onboard' },
        h('img', { class: 'onboard-icon', src: 'icons/icon.svg', alt: '' }),
        h('h2', null, '还没有接入机器'),
        h('p', { class: 'muted' }, '添加一台机器，会生成一条安装命令；在那台机器（Linux / macOS）上运行后，它的 tmux / screen 会话就会出现在这里。'),
        h('a', { class: 'btn btn-primary', href: '#/machines?add' }, '＋ 添加机器')));
      return;
    }
    let shown = 0;
    let lastOwner = null;
    const ordered = allMode
      ? [...machines].sort((a, b) => (a.owner || '').localeCompare(b.owner || '') || a.name.localeCompare(b.name))
      : machines;
    for (const mv of ordered) {
      const sec = renderMachine(mv, q);
      if (!sec) continue;
      if (allMode && mv.owner !== lastOwner) {
        lastOwner = mv.owner;
        list.appendChild(h('h2', { class: 'owner-group' }, h('span', { class: 'user-avatar small' }, (mv.owner || '?')[0].toUpperCase()), mv.owner));
      }
      list.appendChild(sec); shown++;
    }
    if (shown === 0) {
      const msg = q ? `没有匹配“${q}”的会话` : statusFilter ? '没有该状态的会话' : '没有会话';
      list.appendChild(h('div', { class: 'empty' }, msg));
    }
  }

  // Count sessions per status across all machines, for the filter chips.
  function updateChipCounts() {
    const counts = {};
    for (const mv of machines || []) {
      for (const s of mv.sessions || []) {
        if (s.status) counts[s.status] = (counts[s.status] || 0) + 1;
      }
    }
    for (const [k, el] of chipEls) {
      if (!el.count) continue;
      const n = counts[k] || 0;
      el.count.textContent = n ? String(n) : '';
      el.btn.hidden = false;
    }
  }

  function ownerQuery(mv) {
    return allMode && mv.owner ? `?owner=${encodeURIComponent(mv.owner)}` : '';
  }

  function renderMachine(mv, q) {
    const sessions = mv.sessions || [];
    const home = mv.machine && mv.machine.home;
    let matched = sessions.filter((s) => (!q || matches(s, q, home)) && (!statusFilter || s.status === statusFilter));
    // waiting_approval floats to the top, then running, then waiting_input.
    matched = matched.slice().sort((a, b) => statusRank(a.status) - statusRank(b.status));
    const filtering = q || statusFilter;
    if (filtering && matched.length === 0) return null;
    const m = mv.machine;
    if (!m) return filtering ? null : renderPending(mv);
    const ckey = (allMode && mv.owner ? mv.owner + '/' : '') + mv.name;
    const isCollapsed = filtering ? false : collapsed.has(ckey) ? collapsed.get(ckey) : !mv.online;
    const meta = [];
    if (m) {
      if (m.hostname && m.hostname !== mv.name) meta.push(m.hostname);
      meta.push([m.os, m.arch].filter(Boolean).join('/'));
      if (m.user) meta.push(m.user);
    }
    if (!mv.online) meta.push(`最后在线 ${relTime(mv.last_seen)}`);

    const toggle = h('button', { class: 'mhead-toggle', type: 'button', 'aria-expanded': String(!isCollapsed) },
      h('span', { class: 'chev' + (isCollapsed ? '' : ' open') }, '›'),
      h('span', { class: 'dot ' + (mv.online ? 'on' : 'off'), title: mv.online ? '在线' : '离线' }),
      h('span', { class: 'mname' }, mv.name),
      h('span', { class: 'mstate ' + (mv.online ? 'on' : 'off') }, mv.online ? '在线' : '离线'),
      h('span', { class: 'mcount' }, filtering ? `${matched.length}/${sessions.length}` : String(sessions.length)),
      h('span', { class: 'mmeta' }, meta.filter(Boolean).join(' · ')));
    toggle.addEventListener('click', () => {
      collapsed.set(ckey, !isCollapsed);
      render(true);
    });
    const add = h('button', { class: 'btn btn-small btn-add', type: 'button', disabled: !mv.online, title: mv.online ? '新建会话' : '机器离线' }, '＋ 新建会话');
    add.addEventListener('click', () => openCreateDialog(mv));
    // System control (M4 tools); needs the agent online.
    const ctl = mv.online
      ? h('a', { class: 'btn btn-small btn-add', href: controlHash(mv.name, 'sys', { owner: allMode && mv.owner ? mv.owner : '' }), title: '系统控制' }, '⚙ 控制')
      : null;

    const sec = h('section', { class: 'machine' + (mv.online ? '' : ' offline') },
      h('div', { class: 'mhead' }, toggle, ctl, add));
    if (!isCollapsed) {
      if (matched.length === 0) {
        sec.appendChild(h('div', { class: 'empty small' }, mv.online ? '没有会话，点“＋ 新建会话”创建一个。' : '机器离线。'));
      } else {
        sec.appendChild(h('div', { class: 'cards' }, matched.map((s) => renderCard(mv, s, home))));
      }
    }
    return sec;
  }

  // A machine that has a token but never connected (machine == null).
  function renderPending(mv) {
    const help = h('button', { class: 'btn btn-small btn-add', type: 'button' }, '查看安装方法');
    help.addEventListener('click', () => openInstallHelp(mv.name));
    return h('section', { class: 'machine offline pending' },
      h('div', { class: 'mhead' },
        h('div', { class: 'mhead-toggle mhead-static' },
          h('span', { class: 'chev' }, ''),
          h('span', { class: 'dot off', title: '未接入' }),
          h('span', { class: 'mname' }, mv.name),
          h('span', { class: 'mstate new' }, '未接入'),
          h('span', { class: 'mmeta' }, `添加于 ${fmtDate(mv.created)}`)),
        help));
  }

  function renderCard(mv, s, home) {
    const badges = [];
    const sb = statusBadge(s.status);
    if (sb) badges.push(sb);
    badges.push(h('span', { class: 'badge kind-' + s.kind }, s.kind));
    if (s.agent) badges.push(h('span', { class: 'badge ai ai-' + s.agent }, s.agent === 'claude' ? 'Claude' : s.agent === 'codex' ? 'Codex' : s.agent));
    if (s.attached) badges.push(h('span', { class: 'badge attached', title: '有客户端已附加' }, '已附加'));
    if (s.windows > 1) badges.push(h('span', { class: 'badge' }, `${s.windows} 窗口`));
    const line2 = [shortPath(s.cwd, home), s.command].filter(Boolean);
    const approval = s.status === 'waiting_approval';
    return h('a', { class: 'card' + (s.agent ? ' card-ai card-' + s.agent : '') + (approval ? ' card-approval' : ''), href: sessionHash(mv.name, s.id) + ownerQuery(mv) },
      h('div', { class: 'card-top' }, h('span', { class: 'sname' }, s.name), h('span', { class: 'badges' }, badges)),
      line2.length ? h('div', { class: 'card-meta' },
        s.cwd ? h('span', { class: 'cwd', title: s.cwd }, shortPath(s.cwd, home)) : null,
        s.command ? h('span', { class: 'cmd' }, s.command) : null) : null,
      h('div', { class: 'preview' + (s.preview ? '' : ' empty-preview') }, s.preview || (s.kind === 'screen' ? '（无预览）' : '（无输出）')));
  }

  render(true);
  poll();

  return () => {
    disposed = true;
    if (timer) clearTimeout(timer);
    document.removeEventListener('visibilitychange', onVisibility);
  };
}

function matches(s, q, home) {
  return [s.name, s.cwd, shortPath(s.cwd, home), s.command, s.agent]
    .some((v) => v && v.toLowerCase().includes(q));
}
