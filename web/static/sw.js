// Minimal service worker: network-first for static assets with a cache
// fallback (so the shell opens offline). Never touches anything holding user
// data (/api/, /ws/, port-forward previews under /fwd/) or downloads (/dl/).
const CACHE = 'ccf-static-v21';
const ASSETS = [
  './', 'index.html', 'app.css', 'manifest.webmanifest',
  'js/app.js', 'js/api.js', 'js/util.js', 'js/install.js', 'js/login.js', 'js/overview.js', 'js/create.js', 'js/session.js', 'js/keys.js',
  'js/user.js', 'js/machines.js', 'js/xterm-common.js', 'js/watch.js',
  'js/status.js', 'js/push.js', 'js/events.js',
  'js/admin.js', 'js/admin-users.js', 'js/admin-machines.js', 'js/admin-audit.js',
  'js/admin-activity.js', 'js/admin-recordings.js', 'js/admin-storage.js',
  'js/control.js', 'js/sysinfo.js', 'js/procs.js', 'js/services.js', 'js/files.js', 'js/tail.js', 'js/forwards.js', 'js/remote.js', 'js/vnc.js',
  // vendor/novnc/* 不预缓存：网页远程桌面本质是在线功能（需实时连远端桌面，离线无意义），
  // 首次在线打开时由下方 network-first 逻辑运行时缓存即可，避免给不用此功能的用户徒增安装体积。
  'vendor/xterm.js', 'vendor/xterm.css', 'vendor/addon-fit.js',
  'icons/icon.svg', 'icons/icon-192.png', 'icons/apple-touch-icon.png',
];

self.addEventListener('install', (event) => {
  event.waitUntil(
    caches.open(CACHE)
      .then((c) => Promise.all(ASSETS.map((a) => c.add(a).catch(() => {}))))
      .then(() => self.skipWaiting()),
  );
});

self.addEventListener('activate', (event) => {
  event.waitUntil(
    caches.keys()
      .then((keys) => Promise.all(keys.filter((k) => k !== CACHE).map((k) => caches.delete(k))))
      .then(() => self.clients.claim()),
  );
});

// ---- Web Push ----
// The hub sends a JSON payload {title, body, url, tag}. url is a relative hash
// deep link like "#/m/<machine>/s/<session>". Be defensive: fall back to text.
self.addEventListener('push', (event) => {
  let p = {};
  try { p = event.data ? event.data.json() : {}; }
  catch { p = { body: event.data ? event.data.text() : '' }; }
  const title = p.title || 'cc-fleet';
  const url = p.url || './';
  // An approval push can be answered inline via action buttons (see
  // notificationclick): approve -> Enter, reject -> Escape, POSTed to the hub.
  const respond = !!(p.respond && p.machine && p.session);
  const options = {
    body: p.body || '',
    data: { url, respond, owner: p.owner || '', machine: p.machine || '', session: p.session || '', user: p.user || '' },
    tag: p.tag || url, // coalesce repeated notifications for the same session
    renotify: !!p.tag,
    icon: 'icons/icon-192.png',
    badge: 'icons/icon-192.png',
    actions: respond ? [{ action: 'approve', title: '批准' }, { action: 'reject', title: '拒绝' }] : undefined,
  };
  event.waitUntil(self.registration.showNotification(title, options));
});

self.addEventListener('notificationclick', (event) => {
  event.notification.close();
  const d = event.notification.data || {};
  // Action button: answer the approval prompt without opening a window. The
  // POST is same-origin, so the session cookie rides along automatically.
  if ((event.action === 'approve' || event.action === 'reject') && d.respond && d.machine && d.session) {
    event.waitUntil((async () => {
      const q = d.owner ? ('?owner=' + encodeURIComponent(d.owner)) : '';
      const respondURL = new URL('api/machines/' + encodeURIComponent(d.machine) + '/respond' + q, self.registration.scope).href;
      try {
        await fetch(respondURL, {
          method: 'POST',
          credentials: 'same-origin',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ session: d.session, action: event.action, user: d.user }),
        });
      } catch { /* best-effort; the user can still open the session */ }
    })());
    return;
  }
  const rel = d.url || './';
  const target = new URL(rel, self.registration.scope).href;
  event.waitUntil((async () => {
    const all = await clients.matchAll({ type: 'window', includeUncontrolled: true });
    for (const c of all) {
      if (new URL(c.url).origin !== self.location.origin) continue;
      await c.focus();
      // Navigate the existing SPA to the deep link (same document, hash change).
      // navigate() rejects on an uncontrolled client, so always fall back to a
      // postMessage the app handles itself; otherwise the deep link is lost.
      let navigated = false;
      if ('navigate' in c) {
        try { await c.navigate(target); navigated = true; } catch { /* uncontrolled: fall back */ }
      }
      if (!navigated) c.postMessage({ type: 'navigate', url: target });
      return;
    }
    if (clients.openWindow) await clients.openWindow(target);
  })());
});

self.addEventListener('fetch', (event) => {
  const req = event.request;
  if (req.method !== 'GET') return;
  const url = new URL(req.url);
  if (url.origin !== self.location.origin) return;
  const scopePath = new URL(self.registration.scope).pathname;
  const rel = url.pathname.startsWith(scopePath) ? url.pathname.slice(scopePath.length) : url.pathname;
  if (/^(api|ws|fwd|dl)(\/|$)/.test(rel)) return;
  event.respondWith(
    fetch(req)
      .then((res) => {
        if (res.ok && res.type === 'basic') {
          const copy = res.clone();
          caches.open(CACHE).then((c) => c.put(req, copy)).catch(() => {});
        }
        return res;
      })
      .catch(() => caches.match(req).then((r) => r || (req.mode === 'navigate' ? caches.match('index.html') : undefined))
        .then((r) => r || new Response('离线，且没有缓存', { status: 503, headers: { 'Content-Type': 'text/plain; charset=utf-8' } }))),
  );
});
