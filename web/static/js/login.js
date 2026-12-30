import { login } from './api.js';
import { errMsg, h, load, save } from './util.js';

// The last successful user name is remembered (never the password).
export function mountLogin(root, { onLogin }) {
  const lastUser = load('username', '');
  const user = h('input', {
    class: 'input', type: 'text', name: 'username', autocomplete: 'username', placeholder: '用户名',
    required: true, autocapitalize: 'off', autocorrect: 'off', spellcheck: 'false', enterkeyhint: 'next', value: lastUser,
  });
  const pw = h('input', {
    class: 'input', type: 'password', name: 'password', autocomplete: 'current-password',
    placeholder: '密码', required: true, enterkeyhint: 'go',
  });
  const err = h('div', { class: 'field-err', role: 'alert' });
  const btn = h('button', { class: 'btn btn-primary btn-block', type: 'submit' }, '登录');
  const form = h('form', { class: 'login-card' },
    h('img', { class: 'login-logo', src: 'icons/icon.svg', alt: '' }),
    h('h1', null, 'cc-fleet'),
    h('p', { class: 'muted' }, '多机会话管理'),
    user, pw, err, btn);
  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    const username = user.value.trim();
    if (!username) { user.focus(); return; }
    if (!pw.value) { pw.focus(); return; }
    btn.disabled = true;
    btn.textContent = '登录中…';
    err.textContent = '';
    try {
      await login(username, pw.value);
      // The other account's page state must be gone before this one starts.
      const previous = load('username', '');
      save('username', username); // also tells the other tabs (app.js)
      await onLogin(username, previous);
    } catch (ex) {
      err.textContent = ex.status === 401 ? '用户名或密码错误' : errMsg(ex);
      pw.select();
    } finally {
      btn.disabled = false;
      btn.textContent = '登录';
    }
  });
  root.appendChild(h('div', { class: 'login-page' }, form));
  setTimeout(() => (lastUser ? pw : user).focus(), 50);
}
