// Entry point: auth check, hash router, service worker registration.
import { getMe, onUnauthorized, reportActivity, restart, setMachinesCache } from './api.js';
import { clear, h, load, save } from './util.js';
import { bindPush, dropPush } from './push.js';
import { mountLogin } from './login.js';
import { mountOverview } from './overview.js';
import { mountSession } from './session.js';
import { mountMachines } from './machines.js';
import { mountWatch } from './watch.js';
import { mountEvents } from './events.js';
import { mountAdminUsers } from './admin-users.js';
import { mountAdminMachines } from './admin-machines.js';
import { mountAdminAudit } from './admin-audit.js';
import { mountAdminActivity } from './admin-activity.js';
import { mountAdminRecordings } from './admin-recordings.js';
import { mountAdminStorage } from './admin-storage.js';
import { mountControl } from './control.js';
import { mountVnc } from './vnc.js';
import { setMe, setUser } from './user.js';
import './install.js'; // registers beforeinstallprompt/appinstalled listeners early

const root = document.getElementById('app');
let cleanup = null;
let authed = false;
let booted = false;

const routes = [
  { re: /^#\/login$/, mount: (el) => mountLogin(el, { onLogin }) },
  {
    // Optional ?owner= lets an admin open another user's session.
    re: /^#\/m\/([^/?]+)\/s\/([^/?]+)(?:\?owner=([^/]+))?$/,
    mount: (el, m) => mountSession(el, {
      machine: decodeURIComponent(m[1]), sid: decodeURIComponent(m[2]),
      owner: m[3] ? decodeURIComponent(m[3]) : '',
    }),
  },
  {
    // Live spectate (admin): #/w/<owner>/<machine>/<sid>.
    re: /^#\/w\/([^/?]+)\/([^/?]+)\/([^/?]+)$/,
    mount: (el, m) => mountWatch(el, {
      owner: decodeURIComponent(m[1]), machine: decodeURIComponent(m[2]), sid: decodeURIComponent(m[3]),
    }),
  },
  {
    // "#/machines?add" opens the add dialog; the hash is normalised afterwards.
    re: /^#\/machines(\?add)?$/,
    mount: (el, m) => {
      if (m[1]) history.replaceState(null, '', '#/machines');
      return mountMachines(el, { openAdd: !!m[1] });
    },
  },
  {
    // Machine control (M4 system tools): #/c/<machine>/<tool>?owner=&...
    // tool defaults to "sys"; the rest of the query is parsed per tool.
    re: /^#\/c\/([^/?]+)(?:\/([a-z]+))?(?:\?(.*))?$/,
    mount: (el, m) => mountControl(el, {
      machine: decodeURIComponent(m[1]),
      tool: m[2] || 'sys',
      query: new URLSearchParams(m[3] || ''),
    }),
  },
  {
    // Browser remote desktop (noVNC): #/vnc/<machine>?owner=&port=
    re: /^#\/vnc\/([^/?]+)(?:\?(.*))?$/,
    mount: (el, m) => {
      const q = new URLSearchParams(m[2] || '');
      return mountVnc(el, {
        machine: decodeURIComponent(m[1]),
        owner: q.get('owner') || '',
        port: q.get('port') || '',
      });
    },
  },
  { re: /^#\/events$/, mount: (el) => mountEvents(el) },
  { re: /^#\/admin\/users$/, mount: (el) => mountAdminUsers(el) },
  { re: /^#\/admin\/machines$/, mount: (el) => mountAdminMachines(el) },
  { re: /^#\/admin\/audit$/, mount: (el) => mountAdminAudit(el) },
  { re: /^#\/admin\/activity$/, mount: (el) => mountAdminActivity(el) },
  { re: /^#\/admin\/recordings$/, mount: (el) => mountAdminRecordings(el) },
  { re: /^#\/admin\/storage$/, mount: (el) => mountAdminStorage(el) },
  { re: /^(#\/?)?(\?all=1)?$/, mount: (el, m) => mountOverview(el, { all: !!m[2] }) },
];

function route() {
  const hash = location.hash;
  if (!authed && hash !== '#/login') {
    goLogin();
    return;
  }
  if (cleanup) {
    try { cleanup(); } catch (e) { console.error(e); }
    cleanup = null;
  }
  clear(root);
  // Close leftover dialogs from the previous page.
  document.querySelectorAll('.modal-back, .menu-back').forEach((n) => n.remove());
  if (authed && hash !== '#/login') recordActivity(hash);
  for (const r of routes) {
    const m = hash.match(r.re);
    if (m) {
      cleanup = r.mount(root, m) || null;
      return;
    }
  }
  root.appendChild(h('div', { class: 'boot' }, '页面不存在，', h('a', { href: '#/' }, '返回总览')));
}

// ---- activity reporting: batch page views, throttled to >= 2s ----
let activityQueue = [];
let activityTimer = null;
function targetFromRoute(route) {
  let m = route.match(/^\/m\/([^/?]+)\/s\/([^/?]+)/);
  if (m) return `${decodeURIComponent(m[1])}/${decodeURIComponent(m[2])}`;
  m = route.match(/^\/w\/([^/?]+)\/([^/?]+)\/([^/?]+)/);
  if (m) return `${decodeURIComponent(m[1])}/${decodeURIComponent(m[2])}/${decodeURIComponent(m[3])}`;
  return '';
}
function recordActivity(hash) {
  const route = hash.replace(/^#/, '') || '/';
  activityQueue.push({ t: Date.now(), route, target: targetFromRoute(route) });
  if (!activityTimer) activityTimer = setTimeout(flushActivity, 2000);
}
function flushActivity() {
  activityTimer = null;
  if (!authed || activityQueue.length === 0) { activityQueue = []; return; }
  const events = activityQueue;
  activityQueue = [];
  reportActivity(events).catch(() => { /* reporting is best-effort */ });
}
// Flush the last batch when the tab is hidden/closed so a final view isn't lost.
document.addEventListener('visibilitychange', () => { if (document.hidden) flushActivity(); });

function goLogin() {
  if (location.hash !== '#/login') {
    if (location.hash && location.hash !== '#/' && location.hash !== '#') {
      // Only for the account that was here: the hash names its machines.
      sessionStorage.setItem('ccf.after_login', JSON.stringify({ user: load('username', ''), hash: location.hash }));
    }
    location.hash = '#/login';
  } else {
    route();
  }
}

// takeAfterLogin returns where username wanted to go before logging in.
function takeAfterLogin(username) {
  const raw = sessionStorage.getItem('ccf.after_login');
  sessionStorage.removeItem('ccf.after_login');
  try {
    const { user, hash } = JSON.parse(raw);
    if (hash && (!user || user === username)) return hash;
  } catch { /* none, or written by an older version */ }
  return '#/';
}

async function onLogin(username, previous) {
  if (previous && previous !== username) {
    // Another account used this browser: start over with nothing of it left.
    sessionStorage.removeItem('ccf.after_login');
    await dropPush();
    restart();
    return;
  }
  authed = true;
  setUser(username);
  setMachinesCache(null);
  // Fetch role so the admin menu appears right after login.
  getMe().then(setMe).catch(() => {});
  bindPush(username, true).catch(() => {});
  location.hash = takeAfterLogin(username);
}

// Another tab logged in as somebody else: this page belongs to the old account.
window.addEventListener('storage', (e) => {
  if (e.key === 'ccf.username' && e.newValue !== e.oldValue) restart();
});

onUnauthorized(() => {
  authed = false;
  setMachinesCache(null);
  if (booted) goLogin(); // during boot, boot() routes itself
});

window.addEventListener('hashchange', route);

async function boot() {
  try {
    const me = await getMe();
    setMe(me);
    authed = true;
    if (load('username', '') !== me.username) save('username', me.username);
    bindPush(me.username, false).catch(() => {});
    if (location.hash === '#/login') location.hash = '#/';
  } catch (e) {
    if (e.status !== 401) {
      // Hub unreachable: still show the login page with the error.
      authed = false;
    }
  }
  booted = true;
  route();
}

boot();

if ('serviceWorker' in navigator && window.isSecureContext) {
  window.addEventListener('load', () => {
    navigator.serviceWorker.register('sw.js').catch((e) => console.warn('service worker:', e));
  });
  // A notification click may ask us to deep-link (fallback when the SW can't
  // navigate the client itself). The URL is same-origin; only honour its hash.
  navigator.serviceWorker.addEventListener('message', (e) => {
    const d = e.data;
    if (!d || d.type !== 'navigate' || typeof d.url !== 'string') return;
    try {
      const u = new URL(d.url, location.href);
      if (u.origin === location.origin && u.hash) location.hash = u.hash;
    } catch { /* ignore */ }
  });
}
