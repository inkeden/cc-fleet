// Web Push subscription + a settings dialog opened from the user menu.
// Handles browsers without Push/Notification, servers with push unconfigured,
// denied permission, and iOS (which only allows push once the PWA is installed
// to the home screen) — all with friendly messages, never a thrown error.
import { getVapid, pushSubscribe, pushUnsubscribe } from './api.js';
import { h, load, modal, save, toast } from './util.js';

// pushSupported reports whether this browser can subscribe to Web Push at all.
export function pushSupported() {
  return 'serviceWorker' in navigator
    && 'PushManager' in window
    && 'Notification' in window
    && window.isSecureContext;
}

function isIOS() {
  const ua = navigator.userAgent || '';
  return /iPad|iPhone|iPod/.test(ua)
    || (navigator.platform === 'MacIntel' && navigator.maxTouchPoints > 1); // iPadOS
}

function isStandalone() {
  return window.matchMedia('(display-mode: standalone)').matches || navigator.standalone === true;
}

// urlBase64ToUint8Array decodes a base64url VAPID key into the Uint8Array the
// PushManager wants as applicationServerKey.
function urlBase64ToUint8Array(base64String) {
  const padding = '='.repeat((4 - (base64String.length % 4)) % 4);
  const base64 = (base64String + padding).replace(/-/g, '+').replace(/_/g, '/');
  const raw = atob(base64);
  const out = new Uint8Array(raw.length);
  for (let i = 0; i < raw.length; i++) out[i] = raw.charCodeAt(i);
  return out;
}

async function currentSubscription() {
  if (!pushSupported()) return null;
  try {
    // Not .ready: it never settles when no worker is registered.
    const reg = await navigator.serviceWorker.getRegistration();
    return reg ? await reg.pushManager.getSubscription() : null;
  } catch {
    return null;
  }
}

// dropPush ends this browser's subscription and clears notifications still on
// screen, before another account uses the browser. Never blocks for long.
export async function dropPush() {
  const work = (async () => {
    const sub = await currentSubscription();
    if (sub) await sub.unsubscribe();
    save('push.user', '');
    const reg = await navigator.serviceWorker?.getRegistration();
    for (const n of (await reg?.getNotifications?.()) || []) n.close();
  })().catch(() => {});
  await Promise.race([work, new Promise((r) => setTimeout(r, 3000))]);
}

// bindPush ties an existing subscription to the current login, so that ending
// the login ends the notifications. Subscriptions of another account are
// dropped. always=false: only if it was never tied (made by an older version).
export async function bindPush(username, always) {
  const owner = load('push.user', '');
  if (owner && owner !== username) { await dropPush(); return; }
  if (owner && !always) return;
  const sub = await currentSubscription();
  if (!sub) return;
  await pushSubscribe(sub.toJSON());
  save('push.user', username);
}

// subscribe fetches the VAPID key, asks for permission, subscribes the push
// manager and registers the subscription with the hub. Throws with a readable
// Chinese message on any failure the dialog should surface.
async function subscribe() {
  const vapid = await getVapid().catch(() => null);
  const pub = vapid && vapid.public_key;
  if (!pub) throw new Error('服务器未配置推送');
  const perm = await Notification.requestPermission();
  if (perm !== 'granted') throw new Error(perm === 'denied' ? '通知权限被拒绝' : '未授予通知权限');
  const reg = await navigator.serviceWorker.ready;
  let sub = await reg.pushManager.getSubscription();
  if (!sub) {
    sub = await reg.pushManager.subscribe({
      userVisibleOnly: true,
      applicationServerKey: urlBase64ToUint8Array(pub),
    });
  }
  await pushSubscribe(sub.toJSON());
  save('push.user', load('username', ''));
  return sub;
}

async function unsubscribe() {
  const sub = await currentSubscription();
  if (!sub) return;
  const endpoint = sub.endpoint;
  try { await sub.unsubscribe(); } catch { /* keep going: still tell the hub */ }
  await pushUnsubscribe(endpoint).catch(() => {});
}

// openPushSettings shows the notification on/off dialog.
export function openPushSettings() {
  const stateLine = h('div', { class: 'push-state' });
  const hint = h('p', { class: 'push-hint' });
  const toggle = h('button', { class: 'btn btn-primary btn-block', type: 'button' }, '…');
  const body = h('div', { class: 'push-box' }, stateLine, toggle, hint);
  const m = modal({
    title: '通知设置',
    body,
    actions: [h('button', { class: 'btn', type: 'button', onclick: () => m.close() }, '关闭')],
  });

  let busy = false;
  const setState = (cls, text) => stateLine.replaceChildren(
    h('span', { class: 'dot ' + cls }), h('span', null, text));

  async function unsupportedHint() {
    if (!('Notification' in window) || !('PushManager' in window)) {
      if (isIOS() && !isStandalone()) {
        return '当前浏览器要先把本站「添加到主屏幕」，再从主屏幕打开才能开启通知（iOS 限制）。';
      }
      return '当前浏览器不支持 Web 推送通知。';
    }
    if (!window.isSecureContext) return '推送通知需要 HTTPS 环境。';
    return '';
  }

  async function refresh() {
    hint.textContent = '';
    if (!pushSupported()) {
      toggle.hidden = true;
      setState('off', '不可用');
      hint.textContent = await unsupportedHint();
      return;
    }
    // Check whether the server has push configured at all.
    const vapid = await getVapid().catch(() => null);
    if (!vapid || !vapid.public_key) {
      toggle.hidden = true;
      setState('off', '未启用');
      hint.textContent = '服务器尚未配置推送，暂时无法开启通知。';
      return;
    }
    const sub = await currentSubscription();
    const perm = Notification.permission;
    toggle.hidden = false;
    if (sub && perm === 'granted') {
      setState('on', '已开启');
      toggle.textContent = '关闭通知';
      toggle.className = 'btn btn-block';
      hint.textContent = '待批准、空闲和会话结束时，这台设备会收到推送。';
    } else {
      setState('off', '已关闭');
      toggle.textContent = '开启通知';
      toggle.className = 'btn btn-primary btn-block';
      hint.textContent = perm === 'denied'
        ? '通知权限已被拒绝，请在浏览器/系统设置里允许本站通知后再试。'
        : '开启后，这台设备会在会话待批准、空闲或结束时收到推送。';
    }
  }

  toggle.addEventListener('click', async () => {
    if (busy) return;
    busy = true;
    toggle.disabled = true;
    const turningOn = toggle.textContent === '开启通知';
    try {
      if (turningOn) {
        await subscribe();
        toast('已开启通知', 'ok');
      } else {
        await unsubscribe();
        toast('已关闭通知', 'ok');
      }
    } catch (e) {
      if (!e || e.status !== 401) toast((e && e.message) || '操作失败', 'error');
    } finally {
      busy = false;
      toggle.disabled = false;
      await refresh();
    }
  });

  setState('', '检查中…');
  refresh();
}
