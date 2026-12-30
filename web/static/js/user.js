// Current user: name shown in the top bar, user menu (machines / password / logout)
// and the change-password dialog.
import { changePassword, getMe, logout, setPageUser } from './api.js';
import { MIN_PASSWORD_LEN, errMsg, h, modal, toast } from './util.js';
import { dropPush, openPushSettings } from './push.js';
import { canInstall, promptInstall } from './install.js';

let username = '';
let role = '';

export function setUser(name) { username = name || ''; setPageUser(username); }
export function setMe(me) { setUser(me && me.username); role = (me && me.role) || ''; }
export function currentUser() { return username; }
export function currentRole() { return role; }
export function isAdmin() { return role === 'admin'; }

// userButton returns a top-bar button showing the user name that opens the user menu.
export function userButton() {
  const label = h('span', { class: 'user-name' }, username || '…');
  const btn = h('button', { class: 'user-btn', type: 'button', 'aria-label': '用户菜单', 'aria-haspopup': 'menu' },
    h('span', { class: 'user-avatar', 'aria-hidden': 'true' }, initial(username)), label, h('span', { class: 'user-caret', 'aria-hidden': 'true' }, '▾'));
  btn.addEventListener('click', () => openUserMenu());
  if (!username || !role) {
    getMe().then((me) => {
      setMe(me);
      label.textContent = username || '未知用户';
      btn.querySelector('.user-avatar').textContent = initial(username);
    }).catch(() => {});
  }
  return btn;
}

function initial(name) {
  return name ? name[0].toUpperCase() : '?';
}

function openUserMenu() {
  const item = (label, fn, cls) => h('button', { class: 'menu-item' + (cls ? ' ' + cls : ''), type: 'button', role: 'menuitem', onclick: () => { close(); fn(); } }, label);
  const go = (hash) => () => { location.hash = hash; };
  const adminItems = isAdmin() ? [
    h('div', { class: 'menu-sep', role: 'separator' }, '管理员'),
    item('用户管理', go('#/admin/users')),
    item('全部机器', go('#/admin/machines')),
    item('审计日志', go('#/admin/audit')),
    item('用户活动', go('#/admin/activity')),
    item('录像', go('#/admin/recordings')),
    item('存储', go('#/admin/storage')),
  ] : [];
  const menu = h('div', { class: 'menu', role: 'menu' },
    h('div', { class: 'menu-user' },
      h('span', { class: 'muted' }, '当前用户'),
      h('strong', null, username || '未知'),
      isAdmin() ? h('span', { class: 'role-tag admin' }, '管理员') : null),
    item('活动事件', go('#/events')),
    item('机器管理', go('#/machines')),
    // Android/Chrome only: shown when the browser offered an install prompt.
    canInstall() ? item('安装到桌面', () => { promptInstall(); }) : null,
    item('通知设置', openPushSettings),
    item('修改密码', openPasswordDialog),
    adminItems,
    item('退出登录', doLogout, 'danger'));
  const back = h('div', { class: 'menu-back' }, menu);
  const close = () => { back.remove(); document.removeEventListener('keydown', onKey, true); };
  const onKey = (e) => { if (e.key === 'Escape') close(); };
  back.addEventListener('click', (e) => { if (e.target === back) close(); });
  document.addEventListener('keydown', onKey, true);
  document.body.appendChild(back);
  setTimeout(() => menu.querySelector('.menu-item')?.focus({ preventScroll: true }), 30);
}

export async function doLogout() {
  await dropPush(); // the next user of this browser must not get our notifications
  try { await logout(); } catch { /* ignore */ }
  // Reload drops all in-memory state (machine cache, user) before the next login.
  location.hash = '#/login';
  location.reload();
}

export function openPasswordDialog() {
  const pwInput = (ac, placeholder) => h('input', {
    class: 'input', type: 'password', autocomplete: ac, placeholder, required: true,
    autocapitalize: 'off', autocorrect: 'off', spellcheck: 'false',
  });
  const oldPw = pwInput('current-password', '');
  const newPw = pwInput('new-password', `至少 ${MIN_PASSWORD_LEN} 个字符`);
  const newPw2 = pwInput('new-password', '再输入一次');
  const err = h('div', { class: 'field-err', role: 'alert' });
  const ok = h('button', { class: 'btn btn-primary', type: 'submit' }, '修改');
  const field = (label, input) => h('label', { class: 'field' }, h('span', { class: 'field-label' }, label), input);
  const form = h('form', { class: 'form' },
    // Lets password managers associate the new password with the account.
    h('input', { type: 'text', autocomplete: 'username', value: username, hidden: true, readonly: true, tabindex: '-1', 'aria-hidden': 'true' }),
    field('旧密码', oldPw), field('新密码', newPw), field('确认新密码', newPw2),
    h('p', { class: 'field-hint' }, '修改后，其他设备上的登录会失效，当前设备保持登录。'),
    err);

  const validate = () => {
    if (!oldPw.value) return '请输入旧密码';
    if (newPw.value.length < MIN_PASSWORD_LEN) return `新密码至少 ${MIN_PASSWORD_LEN} 个字符`;
    if (newPw.value !== newPw2.value) return '两次输入的新密码不一致';
    return '';
  };
  let busy = false;
  const submit = async (e) => {
    e.preventDefault();
    if (busy) return;
    const msg = validate();
    err.textContent = msg;
    if (msg) return;
    busy = true;
    ok.disabled = true;
    ok.textContent = '修改中…';
    try {
      await changePassword(oldPw.value, newPw.value);
      m.close();
      toast('已修改，其他设备上的登录已失效', 'ok', 4000);
    } catch (ex) {
      if (ex.status === 403) {
        err.textContent = '旧密码错误';
        oldPw.select();
      } else if (ex.status === 400) {
        err.textContent = `新密码不符合要求（至少 ${MIN_PASSWORD_LEN} 个字符）`;
      } else if (ex.status !== 401) {
        err.textContent = errMsg(ex);
      }
    } finally {
      busy = false;
      ok.disabled = false;
      ok.textContent = '修改';
    }
  };
  // Clear the error as soon as the user edits after a failed attempt.
  form.addEventListener('input', () => { if (err.textContent) err.textContent = ''; });
  form.addEventListener('submit', submit);
  // The submit button lives outside the form (modal actions) and the form has
  // several fields, so Enter doesn't submit implicitly.
  form.addEventListener('keydown', (e) => { if (e.key === 'Enter' && !e.isComposing) submit(e); });
  ok.addEventListener('click', submit);
  const m = modal({
    title: '修改密码',
    body: form,
    actions: [h('button', { class: 'btn', type: 'button', onclick: () => m.close() }, '取消'), ok],
  });
  setTimeout(() => oldPw.focus(), 30);
}
