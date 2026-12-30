// Live spectate "#/w/<owner>/<machine>/<sid>": read-only xterm fed by
// /ws/watch (admin only). Binary frames are raw output; a text {"type":"exit"}
// frame means the session ended.
import { pageUserParam } from './api.js';
import { h, nameFromId, toast } from './util.js';
import { makeTerm, termAvailable } from './xterm-common.js';

export function mountWatch(root, { owner, machine, sid }) {
  if (!termAvailable()) {
    root.appendChild(h('div', { class: 'boot' }, '终端组件加载失败，请刷新页面。'));
    return null;
  }

  const st = { disposed: false, ws: null, ended: false };
  const name = nameFromId(sid);

  const statusDot = h('span', { class: 'live-dot connecting', title: '连接中' });
  const header = h('header', { class: 'topbar term-top' },
    h('a', { class: 'icon-btn', href: '#/admin/machines', 'aria-label': '返回' }, '‹'),
    h('div', { class: 'ttitle' },
      h('div', { class: 'tline' }, statusDot, h('div', { class: 'tname' }, name), h('span', { class: 'ro-tag' }, '旁观')),
      h('div', { class: 'tsub' }, `${owner} · ${machine}`)),
    h('span', { style: { width: '44px' } }));

  const bannerText = h('span', { class: 'banner-text' }, '只读旁观：实时显示会话输出，不能输入。');
  const banner = h('div', { class: 'banner' }, bannerText);
  const host = h('div', { class: 'term-host' });
  const termWrap = h('div', { class: 'term-wrap' }, host);
  const page = h('div', { class: 'term-page' }, header, banner, termWrap);
  root.appendChild(page);
  document.documentElement.classList.add('in-term');

  const { term, fit, dispose } = makeTerm(host, { fontSize: window.matchMedia('(max-width: 600px)').matches ? 12 : 14 });

  let fitRaf = 0;
  const scheduleFit = () => {
    if (fitRaf) return;
    fitRaf = requestAnimationFrame(() => { fitRaf = 0; if (!st.disposed && host.clientWidth) { try { fit.fit(); } catch { /* ignore */ } } });
  };
  const ro = new ResizeObserver(scheduleFit);
  ro.observe(host);

  function setStatus(s, title) { statusDot.className = 'live-dot ' + s; statusDot.title = title; }

  function connect() {
    const u = new URL('ws/watch', location.href);
    u.protocol = location.protocol === 'https:' ? 'wss:' : 'ws:';
    u.search = new URLSearchParams(pageUserParam({ owner, machine, session: sid })).toString();
    let ws;
    try { ws = new WebSocket(u.toString()); } catch (e) { fail('无法建立连接：' + e.message); return; }
    ws.binaryType = 'arraybuffer';
    st.ws = ws;
    ws.onopen = () => { if (st.ws === ws) setStatus('live', '实时旁观'); };
    ws.onmessage = (ev) => {
      if (st.disposed) return;
      if (typeof ev.data === 'string') {
        try { const m = JSON.parse(ev.data); if (m && m.type === 'exit') end(m.error); } catch { /* ignore */ }
        return;
      }
      term.write(new Uint8Array(ev.data));
    };
    ws.onclose = () => {
      if (st.disposed || st.ws !== ws) return;
      st.ws = null;
      if (!st.ended) { setStatus('down', '已断开'); bannerText.textContent = '连接已断开。'; }
    };
    ws.onerror = () => { /* onclose handles it */ };
  }

  function end(err) {
    st.ended = true;
    setStatus('down', '已结束');
    bannerText.textContent = err ? `会话已结束：${err}` : '会话已结束。';
    term.write('\r\n\x1b[2m—— 已结束 ——\x1b[0m\r\n');
  }
  function fail(msg) {
    setStatus('down', '失败');
    bannerText.textContent = msg;
    toast(msg, 'error');
  }

  const onVis = () => { if (!document.hidden && !st.ws && !st.ended) connect(); };
  document.addEventListener('visibilitychange', onVis);

  scheduleFit();
  connect();

  return () => {
    st.disposed = true;
    document.removeEventListener('visibilitychange', onVis);
    ro.disconnect();
    if (fitRaf) cancelAnimationFrame(fitRaf);
    const ws = st.ws; st.ws = null;
    if (ws) { ws.onopen = ws.onmessage = ws.onclose = ws.onerror = null; try { ws.close(1000); } catch { /* ignore */ } }
    dispose();
    document.documentElement.classList.remove('in-term');
  };
}
