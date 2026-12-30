// Browser remote desktop viewer "#/vnc/<machine>?owner=&port=": a full-screen
// noVNC (RFB) client wired to /ws/vnc, which the hub bridges to a loopback VNC
// server on the agent machine. The VNC server's own RFB password is entered
// here in the browser; cc-fleet never handles it. noVNC is vendored under
// web/static/vendor/novnc (MPL-2.0), pure ESM, no build step.
import { pageUserParam } from './api.js';
import RFB from '../vendor/novnc/core/rfb.js';
import { h, clear, toast, modal } from './util.js';

export function mountVnc(root, { machine, owner, port }) {
  let disposed = false;
  let rfb = null;

  const statusDot = h('span', { class: 'live-dot connecting', title: '连接中' });
  const title = h('span', { class: 'vnc-title' }, machine);
  const backBtn = h('a', { class: 'icon-btn', href: '#/', 'aria-label': '返回' }, '‹');
  const cadBtn = h('button', { class: 'btn btn-small', type: 'button', title: '发送 Ctrl+Alt+Del' }, 'C-A-D');
  const reconnectBtn = h('button', { class: 'btn btn-small btn-primary', type: 'button', hidden: true }, '重连');
  const bar = h('div', { class: 'vnc-bar' },
    backBtn, title, statusDot,
    h('span', { class: 'spacer' }),
    cadBtn, reconnectBtn);
  const screen = h('div', { class: 'vnc-screen' });
  const page = h('div', { class: 'vnc-page' }, bar, screen);
  clear(root);
  root.appendChild(page);

  function setStatus(cls, text) {
    statusDot.className = 'live-dot ' + cls;
    statusDot.title = text;
  }

  function wsURL() {
    const u = new URL('ws/vnc', location.href);
    u.protocol = location.protocol === 'https:' ? 'wss:' : 'ws:';
    const params = { machine };
    if (owner) params.owner = owner;
    if (port) params.port = String(port);
    u.search = new URLSearchParams(pageUserParam(params)).toString();
    return u.toString();
  }

  // passwordPrompt asks for the VNC server's RFB password (masked), locally.
  function passwordPrompt() {
    return new Promise((resolve) => {
      let result = null;
      // The modal renders `actions` outside `body`, so the submit button lives
      // outside the <form>. Associate them explicitly (form id + button form=)
      // so clicking 连接 submits the form (and Enter in the field does too);
      // without this the button is an orphan type=submit and does nothing.
      const formId = 'vnc-pw-form';
      const input = h('input', { class: 'input', type: 'password', autocomplete: 'off', placeholder: 'VNC 密码' });
      const ok = h('button', { class: 'btn btn-primary', type: 'submit', form: formId }, '连接');
      const form = h('form', { class: 'form', id: formId },
        h('label', { class: 'field' }, h('span', { class: 'field-label' }, '该 VNC 服务要求密码'), input));
      const m = modal({
        title: '输入 VNC 密码',
        body: form,
        actions: [h('button', { class: 'btn', type: 'button', onclick: () => m.close() }, '取消'), ok],
        onClose: () => resolve(result),
      });
      form.addEventListener('submit', (e) => { e.preventDefault(); result = input.value; m.close(); });
      setTimeout(() => input.focus(), 30);
    });
  }

  function cleanupRFB() {
    if (rfb) {
      try { rfb.disconnect(); } catch (_) { /* ignore */ }
      rfb = null;
    }
  }

  function connect() {
    if (disposed) return;
    cleanupRFB();
    clear(screen);
    reconnectBtn.hidden = true;
    setStatus('connecting', '连接中');
    let thisRfb;
    try {
      thisRfb = new RFB(screen, wsURL(), {});
      rfb = thisRfb;
    } catch (e) {
      setStatus('down', '连接失败');
      reconnectBtn.hidden = false;
      toast('无法建立连接：' + (e && e.message ? e.message : e), 'error');
      return;
    }
    // Fit the whole desktop into the viewport (phone-friendly); do not resize
    // the remote session.
    rfb.scaleViewport = true;
    rfb.clipViewport = false;
    rfb.resizeSession = false;
    rfb.background = '#0b0b0b';
    // Tune for responsiveness over the hub relay (the agent sits behind NAT, so
    // every framebuffer byte takes the browser→hub→agent detour). Favour fewer
    // bytes on the wire: max compression + a moderate JPEG quality. Trades a
    // little image crispness and some VNC-server CPU for a snappier feel on
    // high-latency / long-haul links. (noVNC defaults: quality 6, compress 2.)
    rfb.compressionLevel = 9;
    rfb.qualityLevel = 5;

    // stale(): an event from a prior connection (reconnect disconnects the old
    // RFB asynchronously, so its late 'disconnect'/'securityfailure' must not
    // clobber the new connection's status). Also ignore everything once disposed.
    const stale = () => disposed || rfb !== thisRfb;

    thisRfb.addEventListener('connect', () => {
      if (stale()) return;
      setStatus('live', '已连接');
      reconnectBtn.hidden = true;
    });
    thisRfb.addEventListener('disconnect', (e) => {
      if (stale()) return;
      const clean = e && e.detail && e.detail.clean;
      setStatus('down', clean ? '已断开' : '连接中断');
      reconnectBtn.hidden = false;
      if (!clean) toast('远程桌面连接中断', 'warn');
    });
    thisRfb.addEventListener('credentialsrequired', async () => {
      if (stale()) return;
      const pw = await passwordPrompt();
      if (stale()) return;
      if (pw === null) { cleanupRFB(); setStatus('down', '已取消'); reconnectBtn.hidden = false; return; }
      thisRfb.sendCredentials({ password: pw });
    });
    thisRfb.addEventListener('securityfailure', (e) => {
      if (stale()) return;
      const reason = e && e.detail && e.detail.reason ? e.detail.reason : '鉴权失败';
      setStatus('down', '鉴权失败');
      reconnectBtn.hidden = false;
      toast('VNC 鉴权失败：' + reason, 'error');
    });
    thisRfb.addEventListener('desktopname', (e) => {
      if (stale()) return;
      const name = e && e.detail && e.detail.name;
      if (name) title.textContent = machine + ' · ' + name;
    });
  }

  cadBtn.addEventListener('click', () => { if (rfb) rfb.sendCtrlAltDel(); });
  reconnectBtn.addEventListener('click', connect);

  connect();

  return () => {
    disposed = true;
    cleanupRFB();
  };
}
