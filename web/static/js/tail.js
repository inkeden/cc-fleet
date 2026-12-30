// Live log tail tool (/ws/tail): open a WebSocket that replays the last N lines
// of a file and follows appended bytes. Output goes to a monospace scroller
// with auto-scroll (pausable). The socket is closed when the page unmounts.
import { tailWsUrl } from './api.js';
import { decodeText, h, toast } from './util.js';

const MAX_CHARS = 400000; // trim the buffer so long-running tails stay light

export function mountTail(body, { machine, owner, query }) {
  let disposed = false;
  let ws = null;
  let decoder = null;
  let paused = false;
  let atBottom = true;

  const pathInput = h('input', {
    class: 'input', type: 'text', placeholder: '/var/log/syslog', value: query.get('path') || '',
    autocapitalize: 'off', autocorrect: 'off', spellcheck: 'false', enterkeyhint: 'go',
  });
  const linesInput = h('input', { class: 'input ctl-lines', type: 'number', min: '0', value: query.get('lines') || '200', 'aria-label': '回放行数' });
  const startBtn = h('button', { class: 'btn btn-small btn-primary', type: 'button' }, '开始');
  const dot = h('span', { class: 'live-dot', title: '未连接' });
  const pauseBtn = h('button', { class: 'btn btn-small', type: 'button' }, '暂停滚动');
  const clearBtn = h('button', { class: 'btn btn-small', type: 'button' }, '清屏');

  const form = h('form', { class: 'tail-form' },
    pathInput,
    h('div', { class: 'tail-form-row' },
      h('label', { class: 'tail-lines-label' }, h('span', { class: 'muted' }, '回放'), linesInput, h('span', { class: 'muted' }, '行')),
      startBtn));
  const toolbar = h('div', { class: 'tail-toolbar' }, dot, h('span', { class: 'tail-status muted' }, '未连接'), pauseBtn, clearBtn);
  const out = h('pre', { class: 'tail-out mono' });
  body.appendChild(form);
  body.appendChild(toolbar);
  body.appendChild(out);
  const statusEl = toolbar.querySelector('.tail-status');

  function setStatus(cls, text) {
    dot.className = 'live-dot ' + cls;
    dot.title = text;
    statusEl.textContent = text;
  }

  out.addEventListener('scroll', () => {
    atBottom = out.scrollHeight - out.scrollTop - out.clientHeight < 24;
  });

  function append(text) {
    if (!text) return;
    out.appendChild(document.createTextNode(text));
    // Trim from the front when the buffer grows too large.
    if (out.textContent.length > MAX_CHARS) {
      out.textContent = out.textContent.slice(-MAX_CHARS);
    }
    if (!paused && atBottom) out.scrollTop = out.scrollHeight;
  }

  function closeWs() {
    const w = ws;
    ws = null;
    if (w) {
      w.onopen = w.onmessage = w.onclose = w.onerror = null;
      try { w.close(1000); } catch { /* ignore */ }
    }
  }

  function start() {
    const path = pathInput.value.trim();
    if (!path) { toast('请输入文件路径', 'warn'); return; }
    closeWs();
    decoder = new TextDecoder('utf-8');
    out.textContent = '';
    atBottom = true;
    const lines = Math.max(0, parseInt(linesInput.value, 10) || 0);
    setStatus('connecting', '连接中…');
    let w;
    try {
      w = new WebSocket(tailWsUrl({ machine, owner, path, lines, follow: true }));
    } catch (e) {
      setStatus('down', '无法连接：' + (e && e.message));
      return;
    }
    w.binaryType = 'arraybuffer';
    ws = w;
    w.onopen = () => setStatus('live', '跟踪中：' + path);
    w.onmessage = (ev) => {
      if (typeof ev.data === 'string') {
        // Hub may send a trailing text control/error frame; show it dimmed.
        append('\n[' + ev.data + ']\n');
        return;
      }
      append(decoder.decode(new Uint8Array(ev.data), { stream: true }));
    };
    w.onclose = (ev) => {
      if (ws !== w || disposed) return;
      ws = null;
      setStatus('down', ev.code === 1000 ? '已断开' : `连接已关闭（${ev.code}）`);
    };
    w.onerror = () => { if (ws === w) setStatus('down', '连接出错'); };
  }

  pauseBtn.addEventListener('click', () => {
    paused = !paused;
    pauseBtn.textContent = paused ? '继续滚动' : '暂停滚动';
    pauseBtn.setAttribute('aria-pressed', String(paused));
    if (!paused) { atBottom = true; out.scrollTop = out.scrollHeight; }
  });
  clearBtn.addEventListener('click', () => { out.textContent = ''; });
  form.addEventListener('submit', (e) => { e.preventDefault(); start(); });

  if (pathInput.value.trim()) start();
  else { setStatus('', '未连接'); pathInput.focus(); }

  return () => {
    disposed = true;
    closeWs();
  };
}
