// Admin storage usage "#/admin/storage": data-dir size, free space, low-space
// warning.
import { adminStorage } from './api.js';
import { clear, fmtBytes, h } from './util.js';
import { adminShell, handleAdminError } from './admin.js';

export function mountAdminStorage(root) {
  const { page, body } = adminShell('#/admin/storage', '存储用量');
  root.appendChild(page);

  const host = h('div', { class: 'admin-list' }, h('div', { class: 'empty' }, '加载中…'));
  body.appendChild(host);

  let disposed = false;
  (async () => {
    try {
      const s = await adminStorage();
      if (disposed) return;
      render(s || {});
    } catch (e) {
      if (handleAdminError(e)) return;
      host.replaceChildren(h('div', { class: 'empty' }, '加载失败，' + (e && e.message)));
    }
  })();

  function render(s) {
    clear(host);
    const total = Number(s.total_bytes) || 0;
    const free = Number(s.free_bytes) || 0;
    const used = Number(s.used_bytes) || 0;
    // Disk-level usage (whole filesystem), with the data dir highlighted.
    const diskUsed = Math.max(0, total - free);
    const usedPct = total ? Math.min(100, (diskUsed / total) * 100) : 0;
    const dirPct = total ? Math.min(100, (used / total) * 100) : 0;

    if (s.low_space) {
      host.appendChild(h('div', { class: 'lowspace', role: 'alert' },
        h('strong', null, '磁盘空间不足'),
        h('span', null, `剩余 ${fmtBytes(free)}，低于告警阈值。请清理数据目录或扩容，否则录制可能停止。`)));
    }

    host.appendChild(h('section', { class: 'admin-card' },
      h('div', { class: 'admin-card-head' }, h('span', { class: 'admin-card-name' }, '磁盘使用')),
      h('div', { class: 'bar' + (s.low_space ? ' bar-danger' : '') },
        h('div', { class: 'bar-fill', style: { width: usedPct.toFixed(1) + '%' } }),
        h('div', { class: 'bar-fill bar-dir', style: { width: dirPct.toFixed(1) + '%' } })),
      h('dl', { class: 'admin-card-info' },
        stat('数据目录占用', fmtBytes(used)),
        stat('磁盘已用', fmtBytes(diskUsed)),
        stat('磁盘剩余', fmtBytes(free)),
        stat('磁盘总量', fmtBytes(total)),
        stat('低空间告警', s.low_space ? '是' : '否')),
      h('p', { class: 'field-hint mono' }, s.data_dir || '')));

    host.appendChild(h('div', { class: 'storage-legend' },
      h('span', null, h('i', { class: 'swatch dir' }), '数据目录'),
      h('span', null, h('i', { class: 'swatch other' }), '磁盘其他占用'),
      h('span', null, h('i', { class: 'swatch free' }), '剩余')));
  }

  function stat(k, v) {
    return h('div', null, h('dt', null, k), h('dd', null, v));
  }

  return () => { disposed = true; };
}
