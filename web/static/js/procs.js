// Processes tool (proc.list / proc.kill): a collapsible process tree (built
// from ppid) or a flat table, with search and per-row "kill" (signal picker +
// confirmation).
import { procKill, procList } from './api.js';
import { clear, errMsg, fmtBytes, h, modal, toast } from './util.js';

export function mountProcs(body, { machine, owner }) {
  let disposed = false;
  let procs = [];
  let view = 'tree'; // tree | flat
  const collapsed = new Set(); // pids collapsed in tree view

  const search = h('input', {
    class: 'input', type: 'search', placeholder: '搜索命令 / 用户 / PID',
    autocapitalize: 'off', autocorrect: 'off', spellcheck: 'false', enterkeyhint: 'search',
  });
  const refreshBtn = h('button', { class: 'btn btn-small btn-primary', type: 'button' }, '刷新');
  const treeBtn = seg('进程树', true);
  const flatBtn = seg('平铺', false);
  function seg(label, active) {
    const b = h('button', { class: 'seg-btn', type: 'button', 'aria-pressed': String(active) }, label);
    return b;
  }
  const head = h('div', { class: 'admin-head ctl-head' },
    h('div', { class: 'seg ctl-seg' }, treeBtn, flatBtn),
    refreshBtn);
  const searchbar = h('div', { class: 'ctl-searchbar' }, search);
  const listHost = h('div', { class: 'proc-list' });
  body.appendChild(head);
  body.appendChild(searchbar);
  body.appendChild(listHost);
  listHost.appendChild(h('div', { class: 'empty' }, '加载中…'));

  function setView(v) {
    view = v;
    treeBtn.setAttribute('aria-pressed', String(v === 'tree'));
    flatBtn.setAttribute('aria-pressed', String(v === 'flat'));
    render();
  }
  treeBtn.addEventListener('click', () => setView('tree'));
  flatBtn.addEventListener('click', () => setView('flat'));

  function matchFn(p, q) {
    if (!q) return true;
    return String(p.pid).includes(q) || (p.command || '').toLowerCase().includes(q) || (p.user || '').toLowerCase().includes(q);
  }

  function procRow(p, depth, hasKids) {
    const toggle = hasKids
      ? h('button', {
        class: 'proc-toggle', type: 'button', 'aria-label': collapsed.has(p.pid) ? '展开' : '折叠',
        onclick: () => { if (collapsed.has(p.pid)) collapsed.delete(p.pid); else collapsed.add(p.pid); render(); },
      }, h('span', { class: 'chev' + (collapsed.has(p.pid) ? '' : ' open') }, '›'))
      : h('span', { class: 'proc-toggle-spacer' });
    const kill = h('button', { class: 'btn btn-small btn-danger-outline proc-kill', type: 'button', title: '结束进程' }, '结束');
    kill.addEventListener('click', () => openKill(p));
    return h('div', { class: 'proc-row', style: { paddingLeft: (10 + depth * 16) + 'px' } },
      toggle,
      h('div', { class: 'proc-main' },
        h('div', { class: 'proc-cmd mono', title: p.command }, p.command || '—'),
        h('div', { class: 'proc-meta muted' },
          `#${p.pid}`, p.user ? ' · ' + p.user : '',
          ` · cpu ${(p.pcpu || 0).toFixed(1)}%`,
          ` · mem ${(p.pmem || 0).toFixed(1)}%`,
          ` · ${fmtBytes(p.rss)}`,
          p.state ? ' · ' + p.state : '')),
      kill);
  }

  function render() {
    clear(listHost);
    const q = search.value.trim().toLowerCase();
    if (!procs.length) { listHost.appendChild(h('div', { class: 'empty' }, '没有进程数据')); return; }

    if (view === 'flat') {
      const rows = procs.filter((p) => matchFn(p, q)).slice().sort((a, b) => (b.pcpu || 0) - (a.pcpu || 0));
      if (!rows.length) { listHost.appendChild(h('div', { class: 'empty' }, '没有匹配的进程')); return; }
      for (const p of rows) listHost.appendChild(procRow(p, 0, false));
      return;
    }

    // Tree: build children by ppid; roots = procs whose ppid isn't in the set.
    const byPid = new Map(procs.map((p) => [p.pid, p]));
    const kids = new Map();
    const roots = [];
    for (const p of procs) {
      if (byPid.has(p.ppid) && p.ppid !== p.pid) {
        if (!kids.has(p.ppid)) kids.set(p.ppid, []);
        kids.get(p.ppid).push(p);
      } else roots.push(p);
    }
    // With a query, show only matches and their ancestors (auto-expanded).
    let visible = null;
    if (q) {
      visible = new Set();
      for (const p of procs) {
        if (!matchFn(p, q)) continue;
        let cur = p;
        while (cur && !visible.has(cur.pid)) { visible.add(cur.pid); cur = byPid.get(cur.ppid); }
      }
    }
    const sortByPid = (a, b) => a.pid - b.pid;
    let shown = 0;
    const walk = (p, depth) => {
      if (visible && !visible.has(p.pid)) return;
      const children = (kids.get(p.pid) || []).slice().sort(sortByPid);
      const visKids = visible ? children.filter((c) => visible.has(c.pid)) : children;
      const hasKids = visKids.length > 0;
      listHost.appendChild(procRow(p, depth, hasKids));
      shown++;
      if (hasKids && !(visible ? false : collapsed.has(p.pid))) {
        for (const c of visKids) walk(c, depth + 1);
      }
    };
    for (const r of roots.slice().sort(sortByPid)) walk(r, 0);
    if (!shown) listHost.appendChild(h('div', { class: 'empty' }, '没有匹配的进程'));
  }

  function openKill(p) {
    let sig = 'TERM';
    const mkRadio = (val, label) => {
      const input = h('input', { type: 'radio', name: 'sig', value: val });
      if (val === sig) input.checked = true;
      input.addEventListener('change', () => { sig = val; });
      return h('label', { class: 'radio-row' }, input, h('span', null, label));
    };
    const ok = h('button', { class: 'btn btn-danger', type: 'button' }, '结束进程');
    const m = modal({
      title: '结束进程',
      body: h('div', { class: 'form' },
        h('p', { class: 'confirm-msg' }, `将向进程发送信号。此操作无法撤销。`),
        h('div', { class: 'kv-list' },
          h('div', { class: 'kv' }, h('span', { class: 'kv-k' }, 'PID'), h('span', { class: 'kv-v mono' }, String(p.pid))),
          h('div', { class: 'kv' }, h('span', { class: 'kv-k' }, '命令'), h('span', { class: 'kv-v mono proc-kill-cmd' }, p.command || '—'))),
        h('div', { class: 'sub-label' }, '信号'),
        mkRadio('TERM', 'SIGTERM（请求优雅退出，默认）'),
        mkRadio('KILL', 'SIGKILL（强制结束，不可被捕获）')),
      actions: [h('button', { class: 'btn', type: 'button', onclick: () => m.close() }, '取消'), ok],
    });
    ok.addEventListener('click', async () => {
      ok.disabled = true;
      try {
        await procKill(machine, p.pid, sig, owner);
        m.close();
        toast(`已向 #${p.pid} 发送 SIG${sig}`, 'ok');
        setTimeout(() => load(false), 300);
      } catch (e) {
        ok.disabled = false;
        if (e.status !== 401) toast('结束失败：' + errMsg(e), 'error');
      }
    });
  }

  async function load(showSpin) {
    if (disposed) return;
    if (showSpin) refreshBtn.disabled = true;
    try {
      const r = await procList(machine, owner);
      if (disposed) return;
      procs = (r && r.procs) || [];
      render();
    } catch (e) {
      if (disposed || e.status === 401) return;
      clear(listHost);
      listHost.appendChild(h('div', { class: 'empty' }, '获取失败：' + errMsg(e)));
      if (!showSpin) toast(errMsg(e), 'error');
    } finally {
      refreshBtn.disabled = false;
    }
  }

  search.addEventListener('input', render);
  refreshBtn.addEventListener('click', () => load(true));
  load(true);

  return () => { disposed = true; };
}
