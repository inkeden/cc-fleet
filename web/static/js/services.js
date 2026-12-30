// Services tool (svc.list / svc.action): user/system scope toggle, each unit
// with start/stop/restart/enable/disable; destructive actions (stop/restart/
// disable) ask for confirmation. Refreshes after each action.
import { svcAction, svcList } from './api.js';
import { clear, confirmDialog, errMsg, h, toast } from './util.js';

const DANGER = new Set(['stop', 'restart', 'disable']);
const ACTION_LABEL = { start: '启动', stop: '停止', restart: '重启', enable: '开机自启', disable: '取消自启' };

export function mountServices(body, { machine, owner }) {
  let disposed = false;
  let scope = 'user';
  let services = [];
  let manager = '';

  const userBtn = segBtn('用户', true);
  const sysBtn = segBtn('系统', false);
  function segBtn(label, active) {
    return h('button', { class: 'seg-btn', type: 'button', 'aria-pressed': String(active) }, label);
  }
  const refreshBtn = h('button', { class: 'btn btn-small btn-primary', type: 'button' }, '刷新');
  const head = h('div', { class: 'admin-head ctl-head' },
    h('div', { class: 'seg ctl-seg' }, userBtn, sysBtn),
    refreshBtn);
  const search = h('input', {
    class: 'input', type: 'search', placeholder: '搜索服务名 / 描述',
    autocapitalize: 'off', autocorrect: 'off', spellcheck: 'false', enterkeyhint: 'search',
  });
  const searchbar = h('div', { class: 'ctl-searchbar' }, search);
  const listHost = h('div', { class: 'svc-list' });
  body.appendChild(head);
  body.appendChild(searchbar);
  body.appendChild(listHost);
  listHost.appendChild(h('div', { class: 'empty' }, '加载中…'));

  function setScope(s) {
    if (scope === s) return;
    scope = s;
    userBtn.setAttribute('aria-pressed', String(s === 'user'));
    sysBtn.setAttribute('aria-pressed', String(s === 'system'));
    load(true);
  }
  userBtn.addEventListener('click', () => setScope('user'));
  sysBtn.addEventListener('click', () => setScope('system'));

  function activeCls(a) {
    return a === 'active' ? 'pill-ok' : a === 'failed' ? 'pill-bad' : '';
  }

  function svcRow(s) {
    const actBtn = (action) => {
      const b = h('button', { class: 'btn btn-small' + (DANGER.has(action) ? ' btn-danger-outline' : ''), type: 'button' }, ACTION_LABEL[action]);
      b.addEventListener('click', () => doAction(s, action));
      return b;
    };
    const badges = [
      s.active ? h('span', { class: 'pill ' + activeCls(s.active) }, s.active) : null,
      s.sub && s.sub !== s.active ? h('span', { class: 'ev-tag' }, s.sub) : null,
      s.enabled ? h('span', { class: 'ev-tag' }, s.enabled) : null,
    ].filter(Boolean);
    return h('section', { class: 'admin-card svc-card' },
      h('div', { class: 'svc-head' },
        h('span', { class: 'svc-name mono' }, s.name),
        h('span', { class: 'svc-badges' }, badges)),
      s.description ? h('div', { class: 'svc-desc muted' }, s.description) : null,
      h('div', { class: 'card-actions svc-actions' },
        actBtn('start'), actBtn('stop'), actBtn('restart'), actBtn('enable'), actBtn('disable')));
  }

  function render() {
    clear(listHost);
    if (manager === 'none') {
      listHost.appendChild(h('div', { class: 'empty' }, '该机器没有可用的服务管理器（systemd / launchd）。'));
      return;
    }
    const q = search.value.trim().toLowerCase();
    const rows = services.filter((s) => !q || (s.name || '').toLowerCase().includes(q) || (s.description || '').toLowerCase().includes(q));
    if (!rows.length) {
      listHost.appendChild(h('div', { class: 'empty' }, services.length ? '没有匹配的服务' : '没有服务'));
      return;
    }
    for (const s of rows) listHost.appendChild(svcRow(s));
  }

  async function doAction(s, action) {
    if (DANGER.has(action)) {
      const ok = await confirmDialog(`${ACTION_LABEL[action]}服务`,
        `确定对服务「${s.name}」执行「${ACTION_LABEL[action]}」吗？`,
        { okText: ACTION_LABEL[action], danger: true });
      if (!ok || disposed) return;
    }
    try {
      await svcAction(machine, s.name, scope, action, owner);
      toast(`已对 ${s.name} 执行 ${ACTION_LABEL[action]}`, 'ok');
      setTimeout(() => load(false), 400);
    } catch (e) {
      if (e.status !== 401) toast('操作失败：' + errMsg(e), 'error');
    }
  }

  async function load(showSpin) {
    if (disposed) return;
    if (showSpin) refreshBtn.disabled = true;
    try {
      const r = await svcList(machine, scope, owner);
      if (disposed) return;
      services = (r && r.services) || [];
      manager = (r && r.manager) || '';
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
