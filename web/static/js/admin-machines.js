// Admin all-machines page "#/admin/machines": every user's machines, with
// add / revoke, and links into each session (and live spectate).
import { adminAddMachine, adminMachines, adminRevokeMachine, adminSetMachineRecord, adminUsers } from './api.js';
import {
  MACHINE_NAME_HINT, MACHINE_NAME_RE, clear, confirmDialog, fmtDate, h, modal, relTime, sessionHash, toast,
} from './util.js';
import { showResult } from './machines.js';
import { controlHash } from './control.js';
import { adminShell, handleAdminError, loadStorageBanner, standardErr } from './admin.js';

export function mountAdminMachines(root) {
  const { page, body, setBanner } = adminShell('#/admin/machines', '全部机器');
  root.appendChild(page);
  loadStorageBanner(setBanner);

  const addBtn = h('button', { class: 'btn btn-primary btn-small', type: 'button' }, '＋ 添加机器');
  const list = h('div', { class: 'admin-list' });
  body.appendChild(h('div', { class: 'admin-head' },
    h('p', { class: 'muted' }, '所有用户的机器。点会话进入，或旁观实时输出。'),
    addBtn));
  body.appendChild(list);

  let disposed = false;
  addBtn.addEventListener('click', () => openAdd(refresh));

  async function refresh() {
    if (disposed) return;
    try {
      const data = await adminMachines();
      if (disposed) return;
      render(Array.isArray(data) ? data : []);
    } catch (e) {
      if (handleAdminError(e)) return;
      list.replaceChildren(h('div', { class: 'empty' }, '加载失败，' + (e && e.message)));
    }
  }

  function render(machines) {
    clear(list);
    if (machines.length === 0) { list.appendChild(h('div', { class: 'empty' }, '还没有任何机器。')); return; }
    for (const mv of machines) list.appendChild(renderCard(mv, refresh));
  }

  refresh();
  return () => { disposed = true; };
}

function spectateHash(owner, machine, sid) {
  return `#/w/${encodeURIComponent(owner)}/${encodeURIComponent(machine)}/${encodeURIComponent(sid)}`;
}

function renderCard(mv, refresh) {
  const m = mv.machine;
  const state = mv.online ? 'on' : m ? 'off' : 'new';
  const stateText = { on: '在线', off: '离线', new: '未接入' }[state];
  const sessions = mv.sessions || [];

  const revoke = h('button', { class: 'btn btn-small btn-danger-outline', type: 'button' }, '吊销');
  revoke.addEventListener('click', () => doRevoke(mv.owner, mv.name, refresh));

  const rec = h('button',
    { class: 'btn btn-small ' + (mv.recording ? 'btn-danger-outline' : ''), type: 'button',
      title: mv.recording ? '正在录制该机器的全部会话，点击关闭' : '未录制，点击开启' },
    mv.recording ? '● 录制中' : '录制已关');
  rec.addEventListener('click', () => doToggleRecord(mv.owner, mv.name, !mv.recording, refresh));

  // System control (M4 tools) for this user's machine; needs the agent online.
  const ctl = mv.online
    ? h('a', { class: 'btn btn-small', href: controlHash(mv.name, 'sys', { owner: mv.owner }), title: '系统控制' }, '⚙ 控制')
    : null;

  const head = h('div', { class: 'admin-card-head' },
    h('span', { class: 'dot ' + (mv.online ? 'on' : 'off'), 'aria-hidden': 'true' }),
    h('span', { class: 'admin-card-name' }, mv.name),
    h('span', { class: 'owner-tag' }, mv.owner),
    h('span', { class: 'mstate ' + state }, stateText),
    h('span', { class: 'mcount' }, `${sessions.length} 会话`),
    h('span', { class: 'card-actions inline' }, ctl, rec, revoke));

  const info = [
    ['最后在线', mv.online ? '现在' : m ? relTime(mv.last_seen) : '—'],
    ['系统', m ? [m.os, m.arch].filter(Boolean).join(' / ') || '—' : '—'],
    ['添加时间', fmtDate(mv.created)],
  ];
  const infoDl = h('dl', { class: 'admin-card-info' }, info.map(([k, v]) =>
    h('div', null, h('dt', null, k), h('dd', null, v))));

  const sessList = sessions.length
    ? h('ul', { class: 'sess-list' }, sessions.map((s) => {
      const watch = h('button', { class: 'btn btn-small', type: 'button' }, '旁观');
      watch.addEventListener('click', () => { location.hash = spectateHash(mv.owner, mv.name, s.id); });
      return h('li', null,
        h('a', { class: 'sess-link', href: sessionHash(mv.name, s.id) + `?owner=${encodeURIComponent(mv.owner)}` },
          h('span', { class: 'badge kind-' + s.kind }, s.kind),
          h('span', { class: 'sname' }, s.name),
          s.agent ? h('span', { class: 'badge ai ai-' + s.agent }, s.agent) : null),
        watch);
    }))
    : h('div', { class: 'empty small' }, mv.online ? '没有会话。' : state === 'new' ? '从未连接。' : '机器离线。');

  return h('section', { class: 'admin-card' + (mv.online ? '' : ' dim') }, head, infoDl, sessList);
}

async function doToggleRecord(owner, name, enable, refresh) {
  if (enable) {
    const ok = await confirmDialog('开启录制',
      `将开始录制“${owner}”的机器“${name}”上的全部会话（含本机直接操作）的输出，并永久保留。\n\n录制对会话本身无打扰，但内容会被持久记录、管理员可回放。`,
      { okText: '开启录制' });
    if (!ok) return;
  }
  try {
    await adminSetMachineRecord(owner, name, enable);
    toast(enable ? `已开启“${name}”的录制` : `已关闭“${name}”的录制`, 'ok');
    refresh();
  } catch (e) {
    if (e.status === 404) { toast('机器已不存在', 'warn'); refresh(); }
    else standardErr(e, '切换录制失败');
  }
}

async function doRevoke(owner, name, refresh) {
  const ok = await confirmDialog('吊销机器',
    `确定吊销“${owner}”的机器“${name}”吗？\n\n该机器会立即离线，token 永久失效。`,
    { okText: '吊销', danger: true });
  if (!ok) return;
  try {
    await adminRevokeMachine(owner, name);
    toast(`已吊销“${name}”`, 'ok');
    refresh();
  } catch (e) {
    if (e.status === 404) { toast('机器已不存在', 'warn'); refresh(); }
    else standardErr(e, '吊销失败');
  }
}

// ---- add machine for a user ----
function openAdd(onDone) {
  const ownerSel = h('select', { class: 'input' }, h('option', { value: '' }, '加载用户中…'));
  const name = h('input', {
    class: 'input', type: 'text', placeholder: '例如 aws-dev', autocapitalize: 'off', autocorrect: 'off',
    spellcheck: 'false', autocomplete: 'off', maxlength: '64',
  });
  const err = h('div', { class: 'field-err', role: 'alert' });
  const ok = h('button', { class: 'btn btn-primary', type: 'submit' }, '添加');
  const form = h('form', { class: 'form' },
    h('label', { class: 'field' }, h('span', { class: 'field-label' }, '归属用户'), ownerSel),
    h('label', { class: 'field' }, h('span', { class: 'field-label' }, '机器名字'), name,
      h('span', { class: 'field-hint' }, MACHINE_NAME_HINT), err));

  adminUsers().then((users) => {
    clear(ownerSel);
    (users || []).forEach((u) => ownerSel.appendChild(h('option', { value: u.name }, u.name + (u.role === 'admin' ? '（管理员）' : ''))));
  }).catch(() => { clear(ownerSel); ownerSel.appendChild(h('option', { value: '' }, '无法加载用户')); });

  let busy = false;
  const submit = async (e) => {
    e.preventDefault();
    if (busy) return;
    const owner = ownerSel.value;
    const v = name.value.trim();
    if (!owner) { err.textContent = '请选择归属用户'; return; }
    if (!MACHINE_NAME_RE.test(v)) { err.textContent = '名字不合法：' + MACHINE_NAME_HINT; return; }
    busy = true; ok.disabled = true; ok.textContent = '添加中…';
    try {
      const r = await adminAddMachine(owner, v);
      m.close();
      showResult(r.name || v, r.token);
      onDone();
    } catch (ex) {
      if (ex.status === 409) err.textContent = '该用户已有同名机器';
      else if (ex.status === 400) err.textContent = '名字不合法：' + MACHINE_NAME_HINT;
      else if (ex.status === 404) err.textContent = '用户不存在';
      else if (ex.status !== 401) err.textContent = ex.message;
    } finally { busy = false; ok.disabled = false; ok.textContent = '添加'; }
  };
  form.addEventListener('submit', submit);
  ok.addEventListener('click', submit);
  const m = modal({
    title: '为用户添加机器',
    body: form,
    actions: [h('button', { class: 'btn', type: 'button', onclick: () => m.close() }, '取消'), ok],
  });
}
