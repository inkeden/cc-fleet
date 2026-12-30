// Small DOM / UI helpers shared by all pages.

// Session/machine name rule, mirrors proto.NameRe.
// No "." or ":" (tmux rewrites "." and parses both as target separators).
// Existing names that don't match (e.g. screen's "1234.foo") are still shown as-is;
// the rule only applies to create/rename.
export const NAME_RE = /^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$/;
export const NAME_HINT = '字母或数字开头，只能包含字母、数字、_ -（不能有 .），最长 64 个字符';

// Mirrors proto.MachineNameRe / proto.UserRe / proto.MinPasswordLen.
export const MACHINE_NAME_RE = /^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$/;
export const MACHINE_NAME_HINT = '字母或数字开头，只能包含字母、数字、_ -，最长 64 个字符';
export const USER_RE = /^[a-z][a-z0-9_-]{1,31}$/;
export const MIN_PASSWORD_LEN = 10;

// sanitizeName turns arbitrary text into a NAME_RE-compatible stem (without
// length padding for suffixes): illegal chars become "-", runs of "-" collapse,
// leading/trailing "-" and "_" are trimmed; empty -> fallback.
export function sanitizeName(s, maxLen = 64, fallback = 'session') {
  let n = String(s || '').replace(/[^A-Za-z0-9_-]/g, '-').replace(/-{2,}/g, '-')
    .replace(/^[-_]+/, '').slice(0, maxLen).replace(/-+$/, '');
  return n || fallback;
}

// h(tag, attrs, ...children) builds an element. Attributes starting with "on"
// whose value is a function become event listeners (no inline handlers: CSP).
export function h(tag, attrs, ...children) {
  const el = document.createElement(tag);
  if (attrs) {
    for (const [k, v] of Object.entries(attrs)) {
      if (v == null || v === false) continue;
      if (k === 'class') el.className = v;
      else if (k === 'style' && typeof v === 'object') Object.assign(el.style, v);
      else if (k === 'dataset') Object.assign(el.dataset, v);
      else if (k.startsWith('on') && typeof v === 'function') el.addEventListener(k.slice(2), v);
      else if (k === 'value') el.value = v;
      else if (v === true) el.setAttribute(k, '');
      else el.setAttribute(k, String(v));
    }
  }
  append(el, children);
  return el;
}

function append(el, children) {
  for (const c of children) {
    if (c == null || c === false) continue;
    if (Array.isArray(c)) append(el, c);
    else if (c instanceof Node) el.appendChild(c);
    else el.appendChild(document.createTextNode(String(c)));
  }
}

export function clear(el) {
  while (el.firstChild) el.removeChild(el.firstChild);
}

// ---- toast ----
export function toast(msg, kind = 'info', ms) {
  const box = document.getElementById('toasts');
  if (!box) return;
  const t = h('div', { class: `toast toast-${kind}`, role: kind === 'error' ? 'alert' : 'status' }, msg);
  t.addEventListener('click', () => t.remove());
  box.appendChild(t);
  while (box.children.length > 4) box.firstChild.remove();
  setTimeout(() => {
    t.classList.add('toast-out');
    setTimeout(() => t.remove(), 300);
  }, ms ?? (kind === 'error' ? 5000 : 2500));
}

export function errMsg(e) {
  return (e && e.message) || String(e);
}

// ---- formatting ----
export function shortPath(p, home) {
  if (!p) return '';
  if (home && home !== '/' && (p === home || p.startsWith(home + '/'))) return '~' + p.slice(home.length);
  return p;
}

export function relTime(unix) {
  if (!unix) return '未知';
  const d = Math.max(0, Date.now() / 1000 - unix);
  if (d < 60) return '刚刚';
  if (d < 3600) return `${Math.floor(d / 60)} 分钟前`;
  if (d < 86400) return `${Math.floor(d / 3600)} 小时前`;
  return `${Math.floor(d / 86400)} 天前`;
}

// fmtDate formats unix seconds as local "YYYY-MM-DD HH:mm".
export function fmtDate(unix) {
  if (!unix) return '未知';
  const d = new Date(unix * 1000);
  const p = (n) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}`;
}

// fmtDateTime formats an ISO/RFC3339 time string (audit/activity rows) in local
// time; falls back to the raw string when it can't be parsed.
export function fmtDateTime(s) {
  if (!s) return '';
  const d = new Date(s);
  if (isNaN(d.getTime())) return s;
  const p = (n) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`;
}

// fmtBytes turns a byte count into a human-readable string (1 KiB = 1024 B).
export function fmtBytes(n) {
  n = Number(n) || 0;
  if (n < 1024) return `${n} B`;
  const units = ['KB', 'MB', 'GB', 'TB', 'PB'];
  let i = -1;
  do { n /= 1024; i++; } while (n >= 1024 && i < units.length - 1);
  return `${n < 10 ? n.toFixed(1) : Math.round(n)} ${units[i]}`;
}

// fmtDuration formats a number of seconds as "H:MM:SS" or "M:SS".
export function fmtDuration(sec) {
  sec = Math.max(0, Math.floor(Number(sec) || 0));
  const h = Math.floor(sec / 3600);
  const m = Math.floor((sec % 3600) / 60);
  const s = sec % 60;
  const p = (n) => String(n).padStart(2, '0');
  return h ? `${h}:${p(m)}:${p(s)}` : `${m}:${p(s)}`;
}

// fmtClock is like fmtDuration but always MM:SS with tenths, for a player.
export function fmtClock(sec) {
  sec = Math.max(0, Number(sec) || 0);
  const m = Math.floor(sec / 60);
  const s = Math.floor(sec % 60);
  const p = (n) => String(n).padStart(2, '0');
  return `${p(m)}:${p(s)}`;
}

export function sessionHash(machine, id) {
  return `#/m/${encodeURIComponent(machine)}/s/${encodeURIComponent(id)}`;
}

// Fallback display name from a session ID ("tmux:<name>", "screen:<pid>.<name>").
export function nameFromId(id) {
  if (id.startsWith('tmux:')) return id.slice(5);
  if (id.startsWith('screen:')) {
    const rest = id.slice(7);
    const dot = rest.indexOf('.');
    return dot >= 0 ? rest.slice(dot + 1) : rest;
  }
  return id;
}

// ---- storage ----
export function load(key, def) {
  try {
    const v = localStorage.getItem('ccf.' + key);
    return v == null ? def : JSON.parse(v);
  } catch {
    return def;
  }
}
export function save(key, v) {
  try { localStorage.setItem('ccf.' + key, JSON.stringify(v)); } catch { /* private mode */ }
}

// ---- modal dialogs ----
// modal({title, body, actions}) shows a bottom sheet (mobile) / centered dialog
// (desktop). Returns {el, close}. onClose is called once on any close.
// backdrop=false: clicking outside does not close (for dialogs whose content
// can't be recovered, e.g. a one-time token).
export function modal({ title, body, actions, onClose, wide, backdrop = true }) {
  const prevFocus = document.activeElement;
  let closed = false;
  const close = () => {
    if (closed) return;
    closed = true;
    document.removeEventListener('keydown', onKey, true);
    back.classList.add('modal-out');
    setTimeout(() => back.remove(), 150);
    if (onClose) onClose();
    if (prevFocus && prevFocus.focus && document.contains(prevFocus)) prevFocus.focus({ preventScroll: true });
  };
  const onKey = (e) => {
    if (e.key === 'Escape') { e.stopPropagation(); close(); }
  };
  const box = h('div', { class: 'modal' + (wide ? ' modal-wide' : ''), role: 'dialog', 'aria-modal': 'true', 'aria-label': title },
    h('div', { class: 'modal-head' },
      h('h2', null, title),
      h('button', { class: 'icon-btn', type: 'button', 'aria-label': '关闭', onclick: close }, '✕')),
    h('div', { class: 'modal-body' }, body),
    actions && actions.length ? h('div', { class: 'modal-actions' }, actions) : null);
  const back = h('div', { class: 'modal-back' }, box);
  if (backdrop) back.addEventListener('mousedown', (e) => { if (e.target === back) close(); });
  document.addEventListener('keydown', onKey, true);
  document.body.appendChild(back);
  return { el: box, close };
}

export function confirmDialog(title, message, { okText = '确定', danger = false } = {}) {
  return new Promise((resolve) => {
    let result = false;
    const ok = h('button', { class: 'btn ' + (danger ? 'btn-danger' : 'btn-primary'), type: 'button' }, okText);
    const cancel = h('button', { class: 'btn', type: 'button' }, '取消');
    const m = modal({
      title,
      body: h('p', { class: 'confirm-msg' }, message),
      actions: [cancel, ok],
      onClose: () => resolve(result),
    });
    ok.addEventListener('click', () => { result = true; m.close(); });
    cancel.addEventListener('click', () => m.close());
    setTimeout(() => cancel.focus(), 30);
  });
}

// promptDialog resolves to the entered string, or null when cancelled.
// validate(v) returns an error string or "".
export function promptDialog(title, { label, value = '', placeholder = '', validate, okText = '确定', hint } = {}) {
  return new Promise((resolve) => {
    let result = null;
    const input = h('input', { class: 'input', type: 'text', value, placeholder, autocapitalize: 'off', autocorrect: 'off', spellcheck: 'false', autocomplete: 'off', enterkeyhint: 'done' });
    const err = h('div', { class: 'field-err' });
    const ok = h('button', { class: 'btn btn-primary', type: 'submit' }, okText);
    const form = h('form', { class: 'form' },
      h('label', { class: 'field' }, h('span', { class: 'field-label' }, label || ''), input,
        hint ? h('span', { class: 'field-hint' }, hint) : null, err));
    const check = () => {
      const msg = validate ? validate(input.value.trim()) : '';
      err.textContent = msg || '';
      ok.disabled = !!msg;
      return !msg;
    };
    input.addEventListener('input', check);
    const m = modal({
      title,
      body: form,
      actions: [h('button', { class: 'btn', type: 'button', onclick: () => m.close() }, '取消'), ok],
      onClose: () => resolve(result),
    });
    const submit = (e) => {
      e.preventDefault();
      if (!check()) return;
      result = input.value.trim();
      m.close();
    };
    form.addEventListener('submit', submit);
    ok.addEventListener('click', submit);
    check();
    setTimeout(() => { input.focus(); input.select(); }, 30);
  });
}

// ---- base64 / bytes (M4 file.read / file.write carry []byte as base64) ----
// b64ToBytes decodes a base64 string (JSON []byte) to a Uint8Array.
export function b64ToBytes(b64) {
  const bin = atob(b64 || '');
  const u = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) u[i] = bin.charCodeAt(i);
  return u;
}
// bytesToB64 encodes a Uint8Array to a base64 string (chunked to avoid blowing
// the argument stack on large buffers).
export function bytesToB64(bytes) {
  let bin = '';
  const chunk = 0x8000;
  for (let i = 0; i < bytes.length; i += chunk) {
    bin += String.fromCharCode.apply(null, bytes.subarray(i, i + chunk));
  }
  return btoa(bin);
}
// decodeText turns bytes into a UTF-8 string (lossy for invalid sequences).
export function decodeText(bytes) {
  return new TextDecoder('utf-8').decode(bytes);
}
// encodeTextToB64 turns a string into base64 of its UTF-8 bytes.
export function encodeTextToB64(str) {
  return bytesToB64(new TextEncoder().encode(str));
}

// ---- clipboard ----
// copyFrom copies the text of a readonly <input>/<textarea>. navigator.clipboard
// only exists in secure contexts (HTTPS / localhost); otherwise fall back to
// selecting the text and execCommand('copy'), and if even that fails leave the
// text selected so the user can copy it by hand.
export async function copyFrom(field) {
  const text = field.value;
  if (navigator.clipboard && window.isSecureContext) {
    try {
      await navigator.clipboard.writeText(text);
      toast('已复制', 'ok', 1500);
      return true;
    } catch { /* fall through */ }
  }
  field.focus({ preventScroll: true });
  field.select();
  field.setSelectionRange(0, text.length);
  let ok = false;
  try { ok = document.execCommand('copy'); } catch { ok = false; }
  if (ok) toast('已复制', 'ok', 1500);
  else toast('已选中，请手动复制（长按或 Ctrl+C）', 'warn', 4000);
  return ok;
}
