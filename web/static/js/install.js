// PWA install helpers. On Android/Chrome we capture `beforeinstallprompt` so we
// can offer our own in-app "安装" entry (the user menu) instead of relying on
// the browser's mini-infobar. On iOS Safari (which has no such event) we show a
// one-time, dismissible "添加到主屏幕" hint — only when not already installed.
import { h, load, save } from './util.js';

let deferredPrompt = null;
const listeners = new Set();

// Captured as early as the module loads (app.js imports it during boot) so the
// event isn't missed before any menu is opened.
window.addEventListener('beforeinstallprompt', (e) => {
  e.preventDefault(); // suppress Chrome's default mini-infobar; we offer our own entry
  deferredPrompt = e;
  emit();
});
window.addEventListener('appinstalled', () => {
  deferredPrompt = null;
  save('installed', true);
  emit();
});

function emit() {
  for (const fn of [...listeners]) { try { fn(); } catch { /* ignore */ } }
}
// onInstallChange lets a mounted view refresh its install entry when the prompt
// becomes available (or is consumed). Returns an unsubscribe function.
export function onInstallChange(fn) {
  listeners.add(fn);
  return () => listeners.delete(fn);
}

export function isStandalone() {
  return window.matchMedia('(display-mode: standalone)').matches || navigator.standalone === true;
}

// canInstall reports whether we can trigger the native install prompt now
// (Android/Chrome only; false once installed or already standalone).
export function canInstall() {
  return !!deferredPrompt && !isStandalone();
}

// promptInstall triggers the saved native prompt; resolves to true if accepted.
// The event can only be used once, so it's cleared either way.
export async function promptInstall() {
  const p = deferredPrompt;
  if (!p) return false;
  deferredPrompt = null;
  emit();
  try {
    p.prompt();
    const choice = await p.userChoice;
    return choice && choice.outcome === 'accepted';
  } catch {
    return false;
  }
}

function isIOS() {
  const ua = navigator.userAgent || '';
  return /iPad|iPhone|iPod/.test(ua)
    || (navigator.platform === 'MacIntel' && navigator.maxTouchPoints > 1); // iPadOS
}

// isIOSSafari: the only iOS engine whose share sheet has "添加到主屏幕". Chrome/
// Firefox/Edge on iOS (CriOS/FxiOS/EdgiOS) and in-app webviews can't, so the
// hint would be wrong there.
function isIOSSafari() {
  if (!isIOS()) return false;
  const ua = navigator.userAgent || '';
  if (/CriOS|FxiOS|EdgiOS|OPiOS|GSA|FBAN|FBAV|Line|MicroMessenger/i.test(ua)) return false;
  return /Safari/i.test(ua);
}

// maybeShowIOSInstallHint prepends a lightweight, dismissible add-to-home-screen
// banner to `container` — only on iOS Safari, only when not already installed,
// and only once ever (dismissal is remembered). Does nothing otherwise, so it
// never nags. Returns true if the hint was shown.
export function maybeShowIOSInstallHint(container) {
  if (!container || isStandalone() || !isIOSSafari()) return false;
  if (load('iosInstallHintDone', false)) return false;
  const dismiss = () => { save('iosInstallHintDone', true); banner.remove(); };
  const banner = h('div', { class: 'install-hint', role: 'note' },
    h('img', { class: 'install-hint-icon', src: 'icons/icon.svg', alt: '' }),
    h('div', { class: 'install-hint-text' },
      h('strong', null, '装到主屏，像 App 一样用'),
      h('span', null, '点底部的「分享」按钮（方框里一个向上箭头），再选「添加到主屏幕」。')),
    h('button', { class: 'icon-btn install-hint-x', type: 'button', 'aria-label': '不再提示', onclick: dismiss }, '✕'));
  container.insertBefore(banner, container.firstChild);
  return true;
}
