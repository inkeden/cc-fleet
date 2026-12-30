// System metrics tool (sys.info): host / OS / uptime, CPU, load, memory, swap
// and disk cards. Manual refresh; optional polling (off by default to save
// resources on the agent).
import { sysInfo } from './api.js';
import { clear, errMsg, fmtBytes, fmtDuration, h, toast } from './util.js';

const POLL_MS = 3000;

// fmtUptime: "3 天 4 小时" / "5 小时 12 分" / fall back to H:MM:SS under an hour.
function fmtUptime(sec) {
  sec = Math.max(0, Math.floor(Number(sec) || 0));
  const d = Math.floor(sec / 86400);
  const hrs = Math.floor((sec % 86400) / 3600);
  const min = Math.floor((sec % 3600) / 60);
  if (d) return `${d} 天 ${hrs} 小时`;
  if (hrs) return `${hrs} 小时 ${min} 分`;
  return fmtDuration(sec);
}

// meter builds a labelled percentage bar; it turns amber >75% and red >90%.
function meter(pct) {
  pct = Math.max(0, Math.min(100, pct || 0));
  const level = pct >= 90 ? ' danger' : pct >= 75 ? ' warn' : '';
  return h('div', { class: 'meter' },
    h('div', { class: 'meter-fill' + level, style: { width: pct.toFixed(1) + '%' } }));
}

function kv(label, value) {
  return h('div', { class: 'kv' }, h('span', { class: 'kv-k' }, label), h('span', { class: 'kv-v' }, value));
}

export function mountSysInfo(body, { machine, owner }) {
  let disposed = false;
  let timer = null;
  let auto = false;

  const refreshBtn = h('button', { class: 'btn btn-small btn-primary', type: 'button' }, '刷新');
  const autoChk = h('input', { type: 'checkbox' });
  const updated = h('span', { class: 'muted ctl-updated' });
  const head = h('div', { class: 'admin-head ctl-head' },
    h('p', { class: 'muted' }, '系统指标快照', updated),
    h('label', { class: 'noenter' }, autoChk, h('span', null, '自动刷新')),
    refreshBtn);
  const grid = h('div', { class: 'ctl-cards' });
  body.appendChild(head);
  body.appendChild(grid);
  grid.appendChild(h('div', { class: 'empty' }, '加载中…'));

  function card(title, ...kids) {
    return h('section', { class: 'admin-card ctl-card' }, h('h3', { class: 'ctl-card-title' }, title), ...kids);
  }

  function render(s) {
    clear(grid);
    // Host.
    const hostRows = [
      kv('主机名', s.hostname || '—'),
      kv('系统', [s.os, s.arch].filter(Boolean).join(' / ') || '—'),
      s.kernel ? kv('内核', s.kernel) : null,
      kv('运行时长', fmtUptime(s.uptime)),
    ].filter(Boolean);
    grid.appendChild(card('主机', h('div', { class: 'kv-list' }, hostRows)));

    // CPU.
    const cpuPct = s.cpu_pct || 0;
    const load = Array.isArray(s.load) ? s.load : [0, 0, 0];
    grid.appendChild(card('CPU',
      h('div', { class: 'meter-row' }, h('span', { class: 'meter-pct' }, cpuPct.toFixed(1) + '%'), meter(cpuPct)),
      h('div', { class: 'kv-list' },
        kv('核心数', String(s.cpu_count || 0)),
        kv('负载 (1/5/15m)', load.map((x) => (x || 0).toFixed(2)).join(' / ')))));

    // Memory + swap.
    const memPct = s.mem_total ? (s.mem_used / s.mem_total) * 100 : 0;
    const memKids = [
      h('div', { class: 'meter-row' }, h('span', { class: 'meter-pct' }, memPct.toFixed(0) + '%'), meter(memPct)),
      h('div', { class: 'kv-list' },
        kv('已用 / 总', `${fmtBytes(s.mem_used)} / ${fmtBytes(s.mem_total)}`),
        s.mem_avail ? kv('可用', fmtBytes(s.mem_avail)) : null),
    ];
    if (s.swap_total) {
      const swapPct = (s.swap_used / s.swap_total) * 100;
      memKids.push(h('div', { class: 'sub-label' }, '交换'));
      memKids.push(h('div', { class: 'meter-row' }, h('span', { class: 'meter-pct' }, swapPct.toFixed(0) + '%'), meter(swapPct)));
      memKids.push(h('div', { class: 'kv-list' }, kv('已用 / 总', `${fmtBytes(s.swap_used)} / ${fmtBytes(s.swap_total)}`)));
    }
    grid.appendChild(card('内存', ...memKids));

    // Disks.
    const disks = Array.isArray(s.disks) ? s.disks : [];
    const diskKids = disks.length
      ? disks.map((d) => {
        const pct = d.total ? (d.used / d.total) * 100 : 0;
        return h('div', { class: 'disk-row' },
          h('div', { class: 'disk-head' },
            h('span', { class: 'disk-mount mono' }, d.mount),
            h('span', { class: 'muted' }, `${fmtBytes(d.used)} / ${fmtBytes(d.total)} · ${pct.toFixed(0)}%`)),
          meter(pct));
      })
      : [h('div', { class: 'muted' }, '没有磁盘信息')];
    grid.appendChild(card('磁盘', ...diskKids));
  }

  async function load(showSpin) {
    if (disposed) return;
    if (showSpin) refreshBtn.disabled = true;
    try {
      const s = await sysInfo(machine, owner);
      if (disposed) return;
      render(s || {});
      updated.textContent = ' · 更新于 ' + new Date().toLocaleTimeString();
    } catch (e) {
      if (disposed || e.status === 401) return;
      clear(grid);
      grid.appendChild(h('div', { class: 'empty' }, '获取失败：' + errMsg(e)));
      if (!showSpin) toast(errMsg(e), 'error');
    } finally {
      refreshBtn.disabled = false;
    }
  }

  function schedule() {
    if (disposed || !auto || timer || document.hidden) return;
    timer = setTimeout(async () => { timer = null; await load(false); schedule(); }, POLL_MS);
  }
  function stop() { if (timer) { clearTimeout(timer); timer = null; } }

  refreshBtn.addEventListener('click', () => load(true));
  autoChk.addEventListener('change', () => {
    auto = autoChk.checked;
    if (auto) schedule(); else stop();
  });
  const onVis = () => { if (!document.hidden && auto && !timer) schedule(); };
  document.addEventListener('visibilitychange', onVis);

  load(true);

  return () => {
    disposed = true;
    stop();
    document.removeEventListener('visibilitychange', onVis);
  };
}
