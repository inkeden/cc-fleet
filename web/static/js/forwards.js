// Port-forward preview tool (/api/.../forward, /api/forwards): create a
// temporary PUBLIC reverse-proxy link to a local port, list active forwards and
// revoke them. The UI stresses, repeatedly, that the link exposes the port to
// the public internet.
import { createForward, listForwards, revokeForward } from './api.js';
import { copyField } from './machines.js';
import { clear, confirmDialog, errMsg, fmtDateTime, h, modal, toast } from './util.js';
import { isAdmin } from './user.js';

const TTL_OPTS = [
  { label: '15 分钟', v: 15 * 60 },
  { label: '1 小时', v: 60 * 60 },
  { label: '6 小时', v: 6 * 60 * 60 },
  { label: '24 小时（上限）', v: 24 * 60 * 60 },
];

export function mountForwards(body, { machine, owner }) {
  let disposed = false;
  let showAll = false;
  const admin = isAdmin();

  // ---- big public-exposure warning ----
  const warn = h('div', { class: 'warn-box fwd-warn', role: 'alert' },
    h('strong', null, '⚠ 这会把本机端口暴露到公网'),
    h('span', null, '生成的链接任何人拿到都能直接访问这台机器上对应的本地端口，没有登录保护，只靠无法猜测的随机 token 和较短的有效期。'),
    h('span', null, '请只转发你确实需要临时公开的服务，用完立刻吊销，切勿分享给不信任的人。'));

  const portInput = h('input', { class: 'input', type: 'number', min: '1', max: '65535', placeholder: '本地端口，如 8080', 'aria-label': '本地端口' });
  const ttlSel = h('select', { class: 'input', 'aria-label': '有效期' }, TTL_OPTS.map((o) => h('option', { value: String(o.v) }, o.label)));
  ttlSel.value = String(60 * 60);
  const createBtn = h('button', { class: 'btn btn-primary', type: 'submit' }, '创建转发');
  const form = h('form', { class: 'form fwd-form' },
    h('label', { class: 'field' }, h('span', { class: 'field-label' }, '本地端口'), portInput),
    h('label', { class: 'field' }, h('span', { class: 'field-label' }, '有效期'), ttlSel),
    createBtn);

  const refreshBtn = h('button', { class: 'btn btn-small btn-primary', type: 'button' }, '刷新');
  const listHead = h('div', { class: 'admin-head ctl-head' }, h('p', { class: 'muted' }, '当前转发'), refreshBtn);
  const listHost = h('div', { class: 'fwd-list' });

  // Admin-only toggle: all users' / machines' forwards.
  let scopeBar = null;
  if (admin) {
    const mk = (label, want) => {
      const b = h('button', { class: 'seg-btn', type: 'button', 'aria-pressed': String(showAll === want) }, label);
      b.addEventListener('click', () => { if (showAll !== want) { showAll = want; syncScope(); load(); } });
      return b;
    };
    const mine = mk('本机', false);
    const all = mk('全部（所有机器）', true);
    var syncScope = () => { mine.setAttribute('aria-pressed', String(!showAll)); all.setAttribute('aria-pressed', String(showAll)); };
    scopeBar = h('div', { class: 'scope-bar ctl-scope' }, h('div', { class: 'seg' }, mine, all));
  }

  body.appendChild(warn);
  body.appendChild(h('section', { class: 'admin-card fwd-create' }, h('h3', { class: 'ctl-card-title' }, '新建转发'), form));
  if (scopeBar) body.appendChild(scopeBar);
  body.appendChild(listHead);
  body.appendChild(listHost);
  listHost.appendChild(h('div', { class: 'empty' }, '加载中…'));

  function fwdRow(f) {
    const revoke = h('button', { class: 'btn btn-small btn-danger-outline', type: 'button' }, '吊销');
    revoke.addEventListener('click', () => doRevoke(f));
    const open = h('a', { class: 'btn btn-small', href: f.url, target: '_blank', rel: 'noopener noreferrer' }, '打开');
    const meta = [
      `端口 ${f.port}`,
      showAll && f.owner ? `归属 ${f.owner} · ${f.machine}` : null,
      f.expires ? '到期 ' + fmtDateTime(f.expires) : null,
    ].filter(Boolean).join(' · ');
    return h('section', { class: 'admin-card fwd-item' },
      h('a', { class: 'fwd-url mono', href: f.url, target: '_blank', rel: 'noopener noreferrer', title: f.url }, f.url),
      h('div', { class: 'fwd-meta muted' }, meta),
      h('div', { class: 'card-actions' }, open, revoke));
  }

  function render(list) {
    clear(listHost);
    const rows = showAll ? list : list.filter((f) => f.machine === machine && (!owner || f.owner === owner || !f.owner));
    if (!rows.length) {
      listHost.appendChild(h('div', { class: 'empty' }, showAll ? '当前没有任何转发。' : '这台机器当前没有转发。'));
      return;
    }
    for (const f of rows) listHost.appendChild(fwdRow(f));
  }

  async function load() {
    if (disposed) return;
    refreshBtn.disabled = true;
    try {
      // When an admin targets another user's machine (owner set), fetch the
      // cross-user list so a forward just created for that machine (Owner=that
      // user) shows up; render() then filters it down to this machine+owner.
      const list = await listForwards(showAll || !!owner);
      if (disposed) return;
      render(Array.isArray(list) ? list : []);
    } catch (e) {
      if (disposed || e.status === 401) return;
      clear(listHost);
      listHost.appendChild(h('div', { class: 'empty' }, '加载失败：' + errMsg(e)));
    } finally {
      refreshBtn.disabled = false;
    }
  }

  async function doCreate() {
    const port = parseInt(portInput.value, 10);
    if (!(port >= 1 && port <= 65535)) { toast('请输入 1–65535 的端口', 'warn'); return; }
    createBtn.disabled = true;
    try {
      const f = await createForward(machine, port, parseInt(ttlSel.value, 10), owner);
      portInput.value = '';
      showCreated(f);
      load();
    } catch (e) {
      if (e.status !== 401) toast('创建失败：' + errMsg(e), 'error');
    } finally {
      createBtn.disabled = false;
    }
  }

  function showCreated(f) {
    const open = h('a', { class: 'btn btn-primary', href: f.url, target: '_blank', rel: 'noopener noreferrer' }, '在新窗口打开');
    const m = modal({
      title: '转发已创建',
      body: h('div', { class: 'form' },
        h('div', { class: 'warn-box', role: 'alert' },
          h('strong', null, '这是公开链接'),
          h('span', null, '任何拿到它的人都能访问本机端口 ' + f.port + '，用完请尽快吊销。')),
        copyField('公开链接', f.url, 2),
        f.expires ? h('p', { class: 'field-hint' }, '到期时间：' + fmtDateTime(f.expires)) : null),
      actions: [h('button', { class: 'btn', type: 'button', onclick: () => m.close() }, '关闭'), open],
    });
  }

  async function doRevoke(f) {
    const ok = await confirmDialog('吊销转发',
      `确定吊销这个转发吗？\n端口 ${f.port}\n${f.url}\n\n吊销后该公开链接立即失效。`,
      { okText: '吊销', danger: true });
    if (!ok || disposed) return;
    try {
      await revokeForward(f.token);
      toast('已吊销', 'ok');
      load();
    } catch (e) {
      if (e.status === 404) { toast('该转发已不存在', 'warn'); load(); }
      else if (e.status !== 401) toast('吊销失败：' + errMsg(e), 'error');
    }
  }

  form.addEventListener('submit', (e) => { e.preventDefault(); doCreate(); });
  refreshBtn.addEventListener('click', load);
  load();

  return () => { disposed = true; };
}
