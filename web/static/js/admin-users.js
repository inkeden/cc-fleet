// Admin user management "#/admin/users": list users and create / reset / change
// role / disable / delete them.
import { adminCreateUser, adminDeleteUser, adminUpdateUser, adminUsers } from './api.js';
import {
  MIN_PASSWORD_LEN, USER_RE, clear, confirmDialog, fmtDate, h, modal, relTime, toast,
} from './util.js';
import { copyField } from './machines.js';
import { adminShell, handleAdminError, loadStorageBanner, standardErr } from './admin.js';

const USER_HINT = '小写字母开头，只能包含小写字母、数字、_ -，长度 2-32';

export function mountAdminUsers(root) {
  const { page, body, setBanner } = adminShell('#/admin/users', '用户管理');
  root.appendChild(page);
  loadStorageBanner(setBanner);

  const addBtn = h('button', { class: 'btn btn-primary btn-small', type: 'button' }, '＋ 新建用户');
  const list = h('div', { class: 'admin-list' });
  body.appendChild(h('div', { class: 'admin-head' },
    h('p', { class: 'muted' }, '管理所有登录用户。密码重置只显示一次。'),
    addBtn));
  body.appendChild(list);

  let disposed = false;
  addBtn.addEventListener('click', () => openCreate(refresh));

  async function refresh() {
    if (disposed) return;
    try {
      const users = await adminUsers();
      if (disposed) return;
      render(Array.isArray(users) ? users : []);
    } catch (e) {
      if (handleAdminError(e)) return;
      list.replaceChildren(h('div', { class: 'empty' }, '加载失败，' + (e && e.message)));
    }
  }

  function render(users) {
    clear(list);
    if (users.length === 0) { list.appendChild(h('div', { class: 'empty' }, '没有用户。')); return; }
    const adminCount = users.filter((u) => u.role === 'admin' && !u.disabled).length;
    for (const u of users) list.appendChild(renderCard(u, adminCount, refresh));
  }

  refresh();
  return () => { disposed = true; };
}

function renderCard(u, adminCount, refresh) {
  const isAdminRole = u.role === 'admin';
  const tags = [
    h('span', { class: 'role-tag ' + (isAdminRole ? 'admin' : 'user') }, isAdminRole ? '管理员' : '普通用户'),
  ];
  if (u.disabled) tags.push(h('span', { class: 'pill pill-bad' }, '已停用'));

  const info = [
    ['机器', String(u.machines || 0)],
    ['在线', String(u.online_agents || 0)],
    ['活跃会话', String(u.live_sessions || 0)],
    ['最后登录', u.last_login ? relTime(u.last_login) : '从未', u.last_login ? fmtDate(u.last_login) : ''],
    ['创建时间', fmtDate(u.created)],
  ];

  const btn = (label, fn, cls) => {
    const b = h('button', { class: 'btn btn-small' + (cls ? ' ' + cls : ''), type: 'button' }, label);
    b.addEventListener('click', fn);
    return b;
  };
  const actions = h('div', { class: 'card-actions' },
    btn('重置密码', () => openReset(u.name, refresh)),
    btn(isAdminRole ? '降为普通' : '设为管理员', () => changeRole(u, refresh)),
    btn(u.disabled ? '启用' : '停用', () => toggleDisabled(u, refresh)),
    btn('删除', () => deleteUser(u, refresh), 'btn-danger-outline'));

  return h('section', { class: 'admin-card' + (u.disabled ? ' dim' : '') },
    h('div', { class: 'admin-card-head' },
      h('span', { class: 'admin-card-name' }, u.name),
      h('span', { class: 'admin-card-tags' }, tags)),
    h('dl', { class: 'admin-card-info' }, info.map(([k, v, title]) =>
      h('div', null, h('dt', null, k), h('dd', title ? { title } : null, v)))),
    actions);
}

// ---- one-time password result ----
function showPassword(name, password) {
  const done = h('button', { class: 'btn btn-primary', type: 'button' }, '我已保存');
  const m = modal({
    title: `用户“${name}”`,
    backdrop: false,
    body: h('div', { class: 'form' },
      h('div', { class: 'warn-box', role: 'alert' },
        h('strong', null, '密码只显示这一次，请立即保存。'),
        h('span', null, '关闭后无法再次查看；丢失只能再次重置。')),
      copyField('密码', password, 1),
      h('p', { class: 'field-hint' }, '把密码交给该用户，建议其首次登录后自行修改。')),
    actions: [done],
  });
  done.addEventListener('click', () => m.close());
}

// ---- create ----
function openCreate(onDone) {
  const name = h('input', {
    class: 'input', type: 'text', placeholder: '例如 carol', autocapitalize: 'off', autocorrect: 'off',
    spellcheck: 'false', autocomplete: 'off', maxlength: '32',
  });
  const nameErr = h('div', { class: 'field-err', role: 'alert' });
  const adminChk = h('input', { type: 'checkbox' });
  const { modeRow, getMode, pwInput, pwErr } = passwordModeFields();
  const formErr = h('div', { class: 'field-err', role: 'alert' });
  const ok = h('button', { class: 'btn btn-primary', type: 'submit' }, '创建');

  const form = h('form', { class: 'form' },
    h('label', { class: 'field' }, h('span', { class: 'field-label' }, '用户名'), name,
      h('span', { class: 'field-hint' }, USER_HINT), nameErr),
    h('label', { class: 'switch-row' }, adminChk, h('span', null, '设为管理员')),
    h('div', { class: 'field' }, h('span', { class: 'field-label' }, '初始密码'), modeRow, pwInput, pwErr),
    formErr);

  const validate = () => {
    const v = name.value.trim();
    nameErr.textContent = v && !USER_RE.test(v) ? '用户名不合法：' + USER_HINT : '';
    if (getMode() === 'manual') {
      pwErr.textContent = pwInput.value.length && pwInput.value.length < MIN_PASSWORD_LEN ? `至少 ${MIN_PASSWORD_LEN} 个字符` : '';
    } else pwErr.textContent = '';
    return !!v && !nameErr.textContent && !pwErr.textContent;
  };
  name.addEventListener('input', validate);
  pwInput.addEventListener('input', validate);

  let busy = false;
  const submit = async (e) => {
    e.preventDefault();
    if (busy) return;
    const v = name.value.trim();
    if (!v) { nameErr.textContent = '请输入用户名'; return; }
    if (!validate()) return;
    if (getMode() === 'manual' && pwInput.value.length < MIN_PASSWORD_LEN) { pwErr.textContent = `至少 ${MIN_PASSWORD_LEN} 个字符`; return; }
    const req = { name: v, role: adminChk.checked ? 'admin' : 'user' };
    if (getMode() === 'random') req.random = true; else req.new_password = pwInput.value;
    busy = true; ok.disabled = true; ok.textContent = '创建中…';
    try {
      const r = await adminCreateUser(req);
      m.close();
      toast(`已创建用户“${v}”`, 'ok');
      if (r && r.password) showPassword(r.name || v, r.password);
      onDone();
    } catch (ex) {
      if (ex.status === 409) formErr.textContent = '已存在同名用户';
      else if (ex.status === 400) formErr.textContent = '用户名或密码不合法';
      else if (ex.status !== 401) formErr.textContent = ex.message;
    } finally {
      busy = false; ok.disabled = false; ok.textContent = '创建';
    }
  };
  form.addEventListener('submit', submit);
  ok.addEventListener('click', submit);
  const m = modal({
    title: '新建用户',
    body: form,
    actions: [h('button', { class: 'btn', type: 'button', onclick: () => m.close() }, '取消'), ok],
  });
  setTimeout(() => name.focus(), 30);
}

// passwordModeFields renders a random/manual segmented control plus a password
// input shown only in manual mode.
function passwordModeFields() {
  let mode = 'random';
  const pwInput = h('input', { class: 'input', type: 'text', placeholder: `至少 ${MIN_PASSWORD_LEN} 个字符`, autocomplete: 'off', autocapitalize: 'off', autocorrect: 'off', spellcheck: 'false', hidden: true });
  const pwErr = h('div', { class: 'field-err' });
  const btns = [['random', '随机生成'], ['manual', '手动设置']].map(([val, label]) => {
    const b = h('button', { class: 'seg-btn', type: 'button', 'aria-pressed': String(val === mode) }, label);
    b.addEventListener('click', () => {
      mode = val;
      btns.forEach((x, i) => x.setAttribute('aria-pressed', String((i === 0 ? 'random' : 'manual') === mode)));
      pwInput.hidden = mode !== 'manual';
      pwErr.textContent = '';
      if (mode === 'manual') setTimeout(() => pwInput.focus(), 10);
    });
    return b;
  });
  return { modeRow: h('div', { class: 'seg' }, btns), getMode: () => mode, pwInput, pwErr };
}

// ---- reset password ----
function openReset(username, onDone) {
  const { modeRow, getMode, pwInput, pwErr } = passwordModeFields();
  const formErr = h('div', { class: 'field-err', role: 'alert' });
  const ok = h('button', { class: 'btn btn-primary', type: 'submit' }, '重置');
  const form = h('form', { class: 'form' },
    h('div', { class: 'field' }, h('span', { class: 'field-label' }, `为“${username}”设置新密码`), modeRow, pwInput, pwErr),
    formErr);
  let busy = false;
  const submit = async (e) => {
    e.preventDefault();
    if (busy) return;
    const manual = getMode() === 'manual';
    if (manual && pwInput.value.length < MIN_PASSWORD_LEN) { pwErr.textContent = `至少 ${MIN_PASSWORD_LEN} 个字符`; return; }
    const req = manual ? { new_password: pwInput.value } : { random: true };
    busy = true; ok.disabled = true; ok.textContent = '重置中…';
    try {
      const r = await adminUpdateUser(username, req);
      m.close();
      toast(`已重置“${username}”的密码`, 'ok');
      if (r && r.password) showPassword(username, r.password);
      onDone();
    } catch (ex) {
      if (ex.status === 400) formErr.textContent = `密码不合法（至少 ${MIN_PASSWORD_LEN} 个字符）`;
      else if (ex.status !== 401) formErr.textContent = ex.message;
    } finally { busy = false; ok.disabled = false; ok.textContent = '重置'; }
  };
  form.addEventListener('submit', submit);
  ok.addEventListener('click', submit);
  const m = modal({
    title: '重置密码',
    body: form,
    actions: [h('button', { class: 'btn', type: 'button', onclick: () => m.close() }, '取消'), ok],
  });
}

// ---- change role ----
async function changeRole(u, onDone) {
  const toAdmin = u.role !== 'admin';
  const ok = await confirmDialog(
    toAdmin ? '设为管理员' : '降为普通用户',
    toAdmin
      ? `确定把“${u.name}”设为管理员吗？管理员可以管理所有用户、机器和录像。`
      : `确定把“${u.name}”降为普通用户吗？TA 将失去所有管理权限。`,
    { okText: '确定', danger: !toAdmin });
  if (!ok) return;
  try {
    await adminUpdateUser(u.name, { role: toAdmin ? 'admin' : 'user' });
    toast('已更新角色', 'ok');
    onDone();
  } catch (e) {
    if (e.status === 409) toast('不能降级最后一个管理员', 'error');
    else standardErr(e, '更新角色失败');
  }
}

// ---- disable / enable ----
async function toggleDisabled(u, onDone) {
  const disable = !u.disabled;
  if (disable) {
    const ok = await confirmDialog('停用用户',
      `确定停用“${u.name}”吗？TA 将无法登录，现有登录会话会失效，但机器和录像会保留。`,
      { okText: '停用', danger: true });
    if (!ok) return;
  }
  try {
    await adminUpdateUser(u.name, { disabled: disable });
    toast(disable ? '已停用' : '已启用', 'ok');
    onDone();
  } catch (e) {
    if (e.status === 409) toast('不能停用最后一个管理员', 'error');
    else standardErr(e, '操作失败');
  }
}

// ---- delete ----
async function deleteUser(u, onDone) {
  const ok = await confirmDialog('删除用户',
    `确定删除用户“${u.name}”吗？\n\n会同时吊销 TA 的全部机器、清除登录会话和录像索引，无法恢复。`,
    { okText: '删除', danger: true });
  if (!ok) return;
  try {
    await adminDeleteUser(u.name);
    toast(`已删除“${u.name}”`, 'ok');
    onDone();
  } catch (e) {
    if (e.status === 409) toast('不能删除最后一个管理员', 'error');
    else if (e.status === 404) { toast('用户已不存在', 'warn'); onDone(); }
    else standardErr(e, '删除失败');
  }
}
