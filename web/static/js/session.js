// Session page "#/m/<machine>/s/<sessionId>": live xterm terminal over
// /ws/term, quick-key bar, text input; falls back to snapshot polling.
import { call, findSession, getMachines, pageUserParam, setMachinesCache } from './api.js';
import { QUICK_KEYS, arrowSeq, ctrlChar, toSendOps } from './keys.js';
import {
  NAME_HINT, NAME_RE, confirmDialog, errMsg, h, load, modal, nameFromId, promptDialog, save, sessionHash, toast,
} from './util.js';
import { THEMES } from './xterm-common.js';
import { isAdmin } from './user.js';
import { statusBadge } from './status.js';

const SNAP_MS = 2000;
const STATUS_POLL_MS = 5000;
const CONNECT_TIMEOUT_MS = 10000;
const FONT_MIN = 8;
const FONT_MAX = 28;

export function mountSession(root, { machine, sid, owner = '' }) {
  if (typeof window.Terminal !== 'function' || !window.FitAddon) {
    root.appendChild(h('div', { class: 'boot' }, '终端组件加载失败，请刷新页面。'));
    return null;
  }

  const enc = new TextEncoder();
  const st = {
    sid,
    name: nameFromId(sid),
    mode: 'term', // term | snap
    ws: null,
    readonly: false,
    gotData: false,
    ctrl: false,
    pasting: false,
    disposed: false,
    snapTimer: null,
    snapBusy: false,
    lastSnap: null,
    snapFails: 0,
    lastCols: 0,
    lastRows: 0,
    autoReconnect: false,
  };
  const cleanups = [];
  const listen = (target, ev, fn, opts) => {
    target.addEventListener(ev, fn, opts);
    cleanups.push(() => target.removeEventListener(ev, fn, opts));
  };

  // ---- DOM ----
  const titleName = h('div', { class: 'tname' }, st.name);
  const titleSub = h('div', { class: 'tsub' });
  const statusDot = h('span', { class: 'live-dot connecting', title: '连接中' });
  const roTag = h('span', { class: 'ro-tag', hidden: true }, '只读');
  const stBadgeHost = h('span', { class: 'tstatus' });
  const menuBtn = h('button', { class: 'icon-btn', type: 'button', 'aria-label': '更多操作' }, '⋯');
  const backBtn = h('a', { class: 'icon-btn', href: '#/', 'aria-label': '返回' }, '‹');
  const header = h('header', { class: 'topbar term-top' },
    backBtn,
    h('div', { class: 'ttitle' }, h('div', { class: 'tline' }, statusDot, titleName, roTag, stBadgeHost), titleSub),
    menuBtn);

  // Prominent bar shown when Claude/Codex is waiting for the user to approve a
  // tool/command. The buttons map to real keypresses the user triggers:
  // 批准 -> Enter (accept the highlighted default, fail-safe), 拒绝 -> Escape.
  // The key bar below stays available for prompts needing a specific option.
  const approvalText = h('span', { class: 'approval-text' }, '正在请求批准');
  const approveBtn = h('button', { class: 'btn btn-small approve-btn', type: 'button' }, '批准');
  const rejectBtn = h('button', { class: 'btn btn-small reject-btn', type: 'button' }, '拒绝');
  const approvalBar = h('div', { class: 'approval-bar', role: 'alert', hidden: true },
    h('span', { class: 'approval-dot', 'aria-hidden': 'true' }),
    approvalText,
    h('span', { class: 'approval-actions' }, approveBtn, rejectBtn));

  const bannerText = h('span', { class: 'banner-text' });
  const bannerBtn = h('button', { class: 'btn btn-small', type: 'button' }, '重试实时终端');
  const banner = h('div', { class: 'banner', hidden: true }, bannerText, bannerBtn);

  const host = h('div', { class: 'term-host' });
  const overlayMsg = h('div', { class: 'ov-msg' });
  const overlayBtns = h('div', { class: 'ov-btns' });
  const overlay = h('div', { class: 'term-overlay', hidden: true },
    h('div', { class: 'ov-card' }, h('div', { class: 'ov-title' }, '已断开'), overlayMsg, overlayBtns));
  const termWrap = h('div', { class: 'term-wrap' }, host, overlay);

  const keyBtns = [];
  let ctrlBtn = null;
  const keybar = h('div', { class: 'keybar', role: 'toolbar', 'aria-label': '快捷键' },
    QUICK_KEYS.map((k) => {
      const b = h('button', { class: 'key' + (k.cls ? ' key-' + k.cls : '') + (k.ctrl ? ' key-ctrl' : ''), type: 'button', title: k.title || k.label }, k.label);
      if (k.ctrl) ctrlBtn = b;
      keyBtns.push([b, k]);
      return b;
    }));

  const ta = h('textarea', {
    class: 'send-input', rows: '1', placeholder: '输入文字，回车发送',
    autocapitalize: 'off', autocorrect: 'off', spellcheck: 'false', autocomplete: 'off', enterkeyhint: 'send',
  });
  const noEnter = h('input', { type: 'checkbox' });
  noEnter.checked = load('noEnter', false);
  const sendBtn = h('button', { class: 'btn btn-primary send-btn', type: 'button' }, '发送');
  const inputbar = h('div', { class: 'inputbar' },
    h('div', { class: 'input-row' }, ta, sendBtn),
    h('label', { class: 'noenter' }, noEnter, h('span', null, '不带回车')));

  const page = h('div', { class: 'term-page' }, header, approvalBar, banner, termWrap, keybar, inputbar);
  root.appendChild(page);
  document.documentElement.classList.add('in-term');
  cleanups.push(() => document.documentElement.classList.remove('in-term'));

  // ---- terminal ----
  const mqDark = window.matchMedia('(prefers-color-scheme: dark)');
  const defaultFont = window.matchMedia('(max-width: 600px)').matches ? 12 : 14;
  let fontSize = clampFont(load('fontSize', defaultFont));
  const term = new window.Terminal({
    fontSize,
    fontFamily: 'ui-monospace, "SF Mono", SFMono-Regular, Menlo, Consolas, "DejaVu Sans Mono", "Noto Sans Mono CJK SC", monospace',
    cursorBlink: true,
    scrollback: 5000,
    macOptionIsMeta: true,
    allowTransparency: false,
    theme: mqDark.matches ? THEMES.dark : THEMES.light,
  });
  const fit = new window.FitAddon.FitAddon();
  term.loadAddon(fit);
  term.open(host);
  cleanups.push(() => term.dispose());
  listen(mqDark, 'change', () => { term.options.theme = mqDark.matches ? THEMES.dark : THEMES.light; });

  // "Scroll to bottom" affordance: shown while the user has scrolled up (so new
  // output below isn't missed), hidden at the bottom.
  const scrollBtn = h('button', { class: 'scroll-bottom', type: 'button', hidden: true, 'aria-label': '滚到底部', title: '滚到底部' }, '↓');
  termWrap.appendChild(scrollBtn);
  scrollBtn.addEventListener('mousedown', (e) => e.preventDefault());
  scrollBtn.addEventListener('click', () => term.scrollToBottom());
  function updateScrollBtn() {
    try { const b = term.buffer.active; scrollBtn.hidden = b.viewportY >= b.baseY; }
    catch { scrollBtn.hidden = true; }
  }
  term.onScroll(updateScrollBtn);
  term.onLineFeed(updateScrollBtn);

  term.onData((d) => {
    if (st.ctrl && !st.pasting && d.length === 1) {
      const c = ctrlChar(d.toLowerCase());
      if (c) { setCtrl(false); sendInput(c); return; }
    }
    sendInput(d);
  });
  term.onBinary((d) => {
    if (st.mode !== 'term' || st.readonly) return;
    const buf = new Uint8Array(d.length);
    for (let i = 0; i < d.length; i++) buf[i] = d.charCodeAt(i) & 0xff;
    wsSend(buf);
  });

  // ---- layout: visual viewport (soft keyboard) + fit ----
  const vv = window.visualViewport;
  function applyViewport() {
    if (!vv) return;
    page.style.height = `${Math.round(vv.height)}px`;
    page.style.transform = `translateY(${Math.round(vv.offsetTop)}px)`;
    // iOS may scroll the layout viewport when the keyboard opens.
    if (window.scrollY !== 0 && vv.offsetTop === 0) window.scrollTo(0, 0);
  }
  if (vv) {
    listen(vv, 'resize', applyViewport);
    listen(vv, 'scroll', applyViewport);
  }
  applyViewport();

  let fitRaf = 0;
  function scheduleFit() {
    if (fitRaf) return;
    fitRaf = requestAnimationFrame(() => {
      fitRaf = 0;
      doFit();
    });
  }
  function doFit() {
    if (st.disposed || !host.clientWidth || !host.clientHeight) return;
    try { fit.fit(); } catch { return; }
    if (term.cols !== st.lastCols || term.rows !== st.lastRows) {
      st.lastCols = term.cols;
      st.lastRows = term.rows;
      sendResize();
    }
  }
  const ro = new ResizeObserver(scheduleFit);
  ro.observe(host);
  cleanups.push(() => { ro.disconnect(); if (fitRaf) cancelAnimationFrame(fitRaf); });

  // ---- status / title ----
  function setStatus(s) {
    const titles = { connecting: '连接中', live: '实时终端', snap: '快照模式', down: '已断开' };
    statusDot.className = 'live-dot ' + s;
    statusDot.title = titles[s] || s;
  }
  function titleFrom(mv, s) {
    if (s) st.name = s.name;
    titleName.textContent = st.name;
    const parts = owner ? [`${owner} · ${machine}`] : [machine];
    if (s) parts.push(s.kind + (s.agent ? ' · ' + s.agent : ''));
    if (mv && !mv.online) parts.push('离线');
    titleSub.textContent = parts.join(' · ');
    document.title = `${st.name} · ${machine} — cc-fleet`;
    setSessionStatus(s);
  }

  // setSessionStatus refreshes the status badge and the approval banner from the
  // latest session view. The approval command/tool can arrive a poll after the
  // status itself, so re-render when either changes, not just the status.
  function setSessionStatus(s) {
    const status = s ? (s.status || '') : '';
    const cmd = s ? (s.approval_command || '') : '';
    const tool = s ? (s.approval_tool || '') : '';
    if (status === st.status && cmd === st.approvalCmd && tool === st.approvalTool) return;
    st.status = status;
    st.approvalCmd = cmd;
    st.approvalTool = tool;
    const badge = statusBadge(status);
    stBadgeHost.replaceChildren(badge || '');
    const approval = status === 'waiting_approval';
    renderApproval(approval, tool, cmd, s ? (s.agent || '') : '');
    page.classList.toggle('awaiting-approval', approval);
  }

  // renderApproval updates the approval bar text and button state. Claude sends
  // a structured tool/command; Codex (detected from its OSC 9 notification) has
  // only a free-form sentence, so show it verbatim rather than labelling it as a
  // command to run.
  function renderApproval(on, tool, cmd, agent) {
    approvalBar.hidden = !on;
    if (!on) return;
    if (agent === 'codex') {
      approvalText.textContent = cmd || '正在请求批准';
    } else {
      approvalText.textContent = cmd ? '请求执行：' + cmd : (tool ? '请求使用工具：' + tool : '正在请求批准');
    }
    approveBtn.disabled = rejectBtn.disabled = st.readonly;
  }

  // answer sends the approve/reject keypress the user tapped. Never automatic.
  function answer(action) {
    if (st.readonly) { toast('只读模式，不能输入', 'warn'); return; }
    if (st.mode === 'term') {
      if (!wsSend(enc.encode(action === 'approve' ? '\r' : '\x1b'))) toast('终端未连接', 'warn');
    } else {
      snapSend({ keys: [action === 'approve' ? 'Enter' : 'Escape'] });
    }
  }
  function refreshTitle() {
    if (owner) { refreshTitleFromServer(); return; }
    const { mv, s } = findSession(machine, st.sid);
    titleFrom(mv, s);
  }
  function refreshTitleFromServer() {
    getMachines(!!owner).then((list) => {
      if (st.disposed || !Array.isArray(list)) return;
      if (!owner) setMachinesCache(list);
      const mv = list.find((m) => m.name === machine && (!owner || m.owner === owner));
      const s = mv && (mv.sessions || []).find((x) => x.id === st.sid);
      titleFrom(mv, s);
    }).catch(() => {});
  }
  refreshTitle();
  if (!owner) refreshTitleFromServer();
  cleanups.push(() => { document.title = 'cc-fleet'; });

  // Poll the session list for live status (badge + approval banner) while the
  // page is visible; the terminal WebSocket only carries raw output.
  let statusTimer = null;
  function scheduleStatusPoll() {
    if (st.disposed || statusTimer || document.hidden) return;
    statusTimer = setTimeout(() => {
      statusTimer = null;
      refreshTitleFromServer();
      scheduleStatusPoll();
    }, STATUS_POLL_MS);
  }
  cleanups.push(() => { if (statusTimer) clearTimeout(statusTimer); });

  function setReadonly(ro) {
    st.readonly = ro;
    roTag.hidden = !ro;
    term.options.disableStdin = ro;
    page.classList.toggle('readonly', ro);
    ta.disabled = ro;
    sendBtn.disabled = ro;
    approveBtn.disabled = rejectBtn.disabled = ro;
    ta.placeholder = ro ? '只读模式：不能输入' : '输入文字，回车发送';
  }

  // ---- terminal WebSocket ----
  function wsSend(data) {
    const ws = st.ws;
    if (ws && ws.readyState === WebSocket.OPEN) {
      ws.send(data);
      return true;
    }
    return false;
  }
  function sendResize() {
    if (st.mode === 'term') wsSend(JSON.stringify({ type: 'resize', cols: term.cols, rows: term.rows }));
  }
  function closeWs() {
    const ws = st.ws;
    st.ws = null;
    if (ws) {
      ws.onopen = ws.onmessage = ws.onclose = ws.onerror = null;
      try { ws.close(1000); } catch { /* ignore */ }
    }
  }

  function connect() {
    closeWs();
    stopSnap();
    hideOverlay();
    banner.hidden = true;
    st.mode = 'term';
    st.gotData = false;
    st.autoReconnect = false;
    setStatus('connecting');
    doFit();
    term.reset();
    const u = new URL('ws/term', location.href);
    u.protocol = location.protocol === 'https:' ? 'wss:' : 'ws:';
    const params = {
      machine, session: st.sid, cols: String(term.cols), rows: String(term.rows), readonly: st.readonly ? '1' : '0',
    };
    if (owner) params.owner = owner;
    u.search = new URLSearchParams(pageUserParam(params)).toString();
    let ws;
    try {
      ws = new WebSocket(u.toString());
    } catch (e) {
      enterSnapshot(errMsg(e));
      return;
    }
    ws.binaryType = 'arraybuffer';
    st.ws = ws;
    let opened = false;
    let exitErr = null;
    const timeout = setTimeout(() => {
      if (st.ws === ws && !st.gotData) {
        closeWs();
        enterSnapshot('连接超时');
      }
    }, CONNECT_TIMEOUT_MS);
    ws.onopen = () => {
      opened = true;
      sendResize();
    };
    ws.onmessage = (ev) => {
      if (typeof ev.data === 'string') {
        try {
          const m = JSON.parse(ev.data);
          if (m && m.type === 'exit') exitErr = m.error || '';
        } catch { /* ignore */ }
        return;
      }
      if (!st.gotData) {
        st.gotData = true;
        clearTimeout(timeout);
        setStatus('live');
      }
      term.write(new Uint8Array(ev.data));
    };
    ws.onclose = (ev) => {
      clearTimeout(timeout);
      if (st.ws !== ws || st.disposed) return;
      st.ws = null;
      if (!opened || !st.gotData) {
        // Never got a working terminal: degrade to snapshot mode.
        const why = exitErr || (opened ? '终端未返回数据' : '无法建立终端连接');
        enterSnapshot(why);
        return;
      }
      setStatus('down');
      if (exitErr !== null) {
        showOverlay(exitErr ? `终端已结束：${exitErr}` : '终端已结束（会话可能已退出或被分离）。');
      } else {
        st.autoReconnect = true;
        showOverlay(`连接已关闭（${ev.code}）。`);
      }
    };
  }

  function showOverlay(msg, { snapBtn = true } = {}) {
    overlayMsg.textContent = msg;
    overlayBtns.replaceChildren(
      h('button', { class: 'btn btn-primary', type: 'button', onclick: () => connect() }, '重连'),
      snapBtn ? h('button', { class: 'btn', type: 'button', onclick: () => enterSnapshot('手动切换') }, '快照模式') : null,
      h('a', { class: 'btn', href: '#/' }, '返回总览'));
    overlay.hidden = false;
  }
  function hideOverlay() {
    overlay.hidden = true;
  }

  // ---- snapshot mode ----
  function enterSnapshot(reason) {
    closeWs();
    hideOverlay();
    st.mode = 'snap';
    st.lastSnap = null;
    st.snapFails = 0;
    setStatus('snap');
    bannerText.textContent = `快照模式（每 2 秒刷新）：实时终端不可用，${reason}`;
    banner.hidden = false;
    term.reset();
    stopSnap();
    pollSnap();
  }
  function stopSnap() {
    if (st.snapTimer) clearTimeout(st.snapTimer);
    st.snapTimer = null;
  }
  // At most one pending snapshot timer exists at any time.
  function scheduleSnap(ms) {
    stopSnap();
    if (!st.disposed && st.mode === 'snap') st.snapTimer = setTimeout(pollSnap, ms);
  }
  async function pollSnap() {
    st.snapTimer = null;
    if (st.disposed || st.mode !== 'snap' || st.snapBusy) return;
    st.snapBusy = true;
    try {
      const snap = await call(machine, 'session.snapshot', { session: st.sid, lines: 200, ansi: true }, owner);
      if (st.disposed || st.mode !== 'snap') return;
      st.snapFails = 0;
      const text = (snap && snap.text) || '';
      if (text !== st.lastSnap) {
        st.lastSnap = text;
        term.reset();
        term.write(text.replace(/\r?\n/g, '\r\n'));
      }
      if (bannerText.dataset.err) {
        delete bannerText.dataset.err;
        bannerText.textContent = '快照模式：每 2 秒刷新，输入通过快速回复发送。';
      }
    } catch (e) {
      if (st.disposed || e.status === 401) return;
      st.snapFails++;
      bannerText.dataset.err = '1';
      bannerText.textContent = `快照获取失败：${errMsg(e)}`;
      if (st.snapFails >= 5) {
        setStatus('down');
        showOverlay(`无法获取会话内容：${errMsg(e)}`, { snapBtn: true });
        return;
      }
    } finally {
      st.snapBusy = false;
    }
    if (!document.hidden) scheduleSnap(SNAP_MS);
  }
  bannerBtn.addEventListener('click', () => connect());

  // Snapshot-mode input goes through session.send, serialized.
  let sendChain = Promise.resolve();
  function snapSend(params) {
    sendChain = sendChain.then(async () => {
      try {
        await call(machine, 'session.send', { session: st.sid, ...params }, owner);
      } catch (e) {
        if (e.status !== 401) toast(`发送失败：${errMsg(e)}`, 'error');
      }
    });
    sendChain.then(() => scheduleSnap(300));
    return sendChain;
  }

  // ---- input ----
  function sendInput(str) {
    if (!str) return;
    if (st.readonly) { toast('只读模式，不能输入', 'warn'); return; }
    if (st.mode === 'term') {
      if (!wsSend(enc.encode(str))) toast('终端未连接', 'warn');
      return;
    }
    const { ops, dropped } = toSendOps(str);
    if (dropped) toast('快照模式不支持该按键', 'warn');
    for (const op of ops) snapSend(op);
  }

  function setCtrl(on) {
    st.ctrl = on;
    if (ctrlBtn) ctrlBtn.setAttribute('aria-pressed', String(on));
  }

  let refocus = null;
  for (const [b, k] of keyBtns) {
    // Keep focus (and the soft keyboard) where it was.
    b.addEventListener('mousedown', (e) => e.preventDefault());
    b.addEventListener('pointerdown', () => {
      const a = document.activeElement;
      refocus = a === ta || (a && host.contains(a)) ? a : null;
    });
    b.addEventListener('click', () => {
      if (k.ctrl) {
        setCtrl(!st.ctrl);
      } else if (k.arrow) {
        sendInput(arrowSeq(k.arrow, st.mode === 'term' && term.modes.applicationCursorKeysMode));
      } else if (k.ch) {
        if (st.ctrl) { setCtrl(false); sendInput(ctrlChar(k.ch)); } else sendInput(k.ch);
      } else if (k.seq) {
        setCtrl(false);
        sendInput(k.seq);
      }
      if (refocus && document.contains(refocus)) refocus.focus({ preventScroll: true });
      refocus = null;
    });
  }

  for (const b of [approveBtn, rejectBtn]) b.addEventListener('mousedown', (e) => e.preventDefault());
  approveBtn.addEventListener('click', () => answer('approve'));
  rejectBtn.addEventListener('click', () => answer('reject'));

  function autosize() {
    if (!ta.value) { ta.style.height = ''; return; }
    ta.style.height = 'auto';
    ta.style.height = `${Math.min(ta.scrollHeight, 132)}px`;
  }
  let prevVal = '';
  ta.addEventListener('beforeinput', (e) => {
    if (!st.ctrl || e.inputType !== 'insertText' || !e.data || e.data.length !== 1) return;
    const c = ctrlChar(e.data.toLowerCase());
    if (!c) return;
    e.preventDefault();
    setCtrl(false);
    sendInput(c);
  });
  let composing = false;
  ta.addEventListener('compositionstart', () => { composing = true; });
  ta.addEventListener('compositionend', () => { composing = false; prevVal = ta.value; autosize(); });
  // Safety net: a composition cancelled without a compositionend must not leave
  // sticky-Ctrl permanently disabled.
  ta.addEventListener('blur', () => { composing = false; });
  ta.addEventListener('input', () => {
    // Fallback for IME/composition keyboards where beforeinput can't be cancelled.
    // Skip while a composition is in flight so sticky-Ctrl never grabs a half-
    // composed CJK/emoji character (behaviour was previously undefined there).
    if (st.ctrl && !composing && ta.value.length === prevVal.length + 1) {
      const pos = ta.selectionStart - 1;
      const ch = ta.value[pos];
      const c = ch ? ctrlChar(ch.toLowerCase()) : '';
      if (c && ta.value.slice(0, pos) + ta.value.slice(pos + 1) === prevVal) {
        ta.value = prevVal;
        ta.selectionStart = ta.selectionEnd = pos;
        setCtrl(false);
        sendInput(c);
      }
    }
    prevVal = ta.value;
    autosize();
  });
  ta.addEventListener('keydown', (e) => {
    if (e.key === 'Enter' && !e.shiftKey && !e.isComposing && e.keyCode !== 229) {
      e.preventDefault();
      doSend();
    }
  });
  sendBtn.addEventListener('mousedown', (e) => e.preventDefault());
  sendBtn.addEventListener('click', () => doSend());
  noEnter.addEventListener('change', () => save('noEnter', noEnter.checked));

  function doSend() {
    const text = ta.value;
    const enter = !noEnter.checked;
    if (!text && !enter) return;
    if (st.readonly) { toast('只读模式，不能输入', 'warn'); return; }
    if (st.mode === 'term') {
      if (!st.ws || st.ws.readyState !== WebSocket.OPEN) { toast('终端未连接', 'warn'); return; }
      if (text) {
        // term.paste handles newline conversion and bracketed paste mode. It
        // writes synchronously via onData, so the paste bytes are queued to the
        // WebSocket before the Enter below — no timer, no race/truncation even
        // for long multi-line prompts (the stream is ordered).
        st.pasting = true;
        try { term.paste(text); } finally { st.pasting = false; }
      }
      if (enter) wsSend(enc.encode('\r'));
    } else {
      const p = {};
      if (text) { p.text = text; if (text.includes('\n')) p.paste = true; }
      if (enter) p.enter = true;
      snapSend(p);
    }
    ta.value = '';
    prevVal = '';
    setCtrl(false);
    autosize();
  }

  // ---- menu ----
  menuBtn.addEventListener('click', openMenu);
  function openMenu() {
    const fontLabel = h('span', { class: 'font-val' }, String(fontSize));
    const item = (label, fn, cls) => h('button', { class: 'menu-item' + (cls ? ' ' + cls : ''), type: 'button', onclick: () => { close(); fn(); } }, label);
    const fontBtn = (label, d) => h('button', { class: 'key', type: 'button', onclick: () => { setFont(fontSize + d); fontLabel.textContent = String(fontSize); } }, label);
    const menu = h('div', { class: 'menu', role: 'menu' },
      item('重命名', rename),
      item(st.readonly ? '切换为可写' : '切换为只读', toggleReadonly),
      item('刷新快照', refreshSnapshot),
      item(st.mode === 'term' ? '重新连接' : '重试实时终端', connect),
      (isAdmin() && owner) ? item('旁观（只读实时）', spectate) : null,
      h('div', { class: 'menu-font' }, h('span', null, '字号'), fontBtn('A−', -1), fontLabel, fontBtn('A+', 1)),
      item('结束会话', killSession, 'danger'));
    const back = h('div', { class: 'menu-back' }, menu);
    const close = () => { back.remove(); document.removeEventListener('keydown', onKey, true); };
    const onKey = (e) => { if (e.key === 'Escape') close(); };
    back.addEventListener('click', (e) => { if (e.target === back) close(); });
    document.addEventListener('keydown', onKey, true);
    document.body.appendChild(back);
  }

  function spectate() {
    location.hash = `#/w/${encodeURIComponent(owner)}/${encodeURIComponent(machine)}/${encodeURIComponent(st.sid)}`;
  }

  function setFont(n) {
    fontSize = clampFont(n);
    term.options.fontSize = fontSize;
    save('fontSize', fontSize);
    scheduleFit();
  }

  function toggleReadonly() {
    setReadonly(!st.readonly);
    toast(st.readonly ? '已切换为只读' : '已切换为可写', 'ok');
    if (st.mode === 'term') connect();
  }

  async function rename() {
    const v = await promptDialog('重命名会话', {
      label: '新名字', value: st.name, hint: NAME_HINT, okText: '重命名',
      validate: (x) => (!x ? '请输入名字' : !NAME_RE.test(x) ? NAME_HINT : x === st.name ? '名字没有变化' : ''),
    });
    if (v == null || st.disposed) return;
    try {
      const s = await call(machine, 'session.rename', { session: st.sid, name: v }, owner);
      st.name = (s && s.name) || v;
      if (s && s.id) {
        st.sid = s.id;
        // Update the URL without remounting (the live terminal keeps running).
        history.replaceState(null, '', sessionHash(machine, s.id) + (owner ? `?owner=${encodeURIComponent(owner)}` : ''));
      }
      titleName.textContent = st.name;
      document.title = `${st.name} · ${machine} — cc-fleet`;
      toast('已重命名', 'ok');
      refreshTitleFromServer();
    } catch (e) {
      toast(`重命名失败：${errMsg(e)}`, 'error');
    }
  }

  async function killSession() {
    const ok = await confirmDialog('结束会话',
      `确定结束会话「${st.name}」（${machine}）吗？\n这会结束会话里运行的所有进程（包括 Claude / Codex 和长时间运行的任务），无法恢复。`,
      { okText: '结束会话', danger: true });
    if (!ok || st.disposed) return;
    try {
      await call(machine, 'session.kill', { session: st.sid }, owner);
      closeWs();
      stopSnap();
      toast(`会话 ${st.name} 已结束`, 'ok');
      location.hash = '#/';
    } catch (e) {
      toast(`结束失败：${errMsg(e)}`, 'error');
    }
  }

  // In snapshot mode: refresh now. In terminal mode: show a plain-text
  // snapshot with scrollback (easy to read / copy on a phone).
  function refreshSnapshot() {
    if (st.mode === 'snap') {
      scheduleSnap(0);
      return;
    }
    const pre = h('pre', { class: 'snap-pre' }, '加载中…');
    const reload = async () => {
      pre.textContent = '加载中…';
      try {
        const snap = await call(machine, 'session.snapshot', { session: st.sid, lines: 1000 }, owner);
        pre.textContent = (snap && snap.text) || '（空）';
        pre.scrollTop = pre.scrollHeight;
      } catch (e) {
        pre.textContent = `获取失败：${errMsg(e)}`;
      }
    };
    modal({
      title: `快照 · ${st.name}`,
      body: pre,
      wide: true,
      actions: [h('button', { class: 'btn', type: 'button', onclick: reload }, '刷新')],
    });
    reload();
  }

  // ---- lifecycle ----
  listen(document, 'visibilitychange', () => {
    if (document.hidden) return;
    if (st.mode === 'snap' && !st.snapTimer && overlay.hidden) pollSnap();
    else if (st.mode === 'term' && !st.ws && st.autoReconnect) connect();
    refreshTitleFromServer();
    scheduleStatusPoll();
  });

  setReadonly(false);
  setCtrl(false);
  doFit();
  connect();
  scheduleStatusPoll();
  if (!window.matchMedia('(pointer: coarse)').matches) term.focus();

  return () => {
    st.disposed = true;
    closeWs();
    stopSnap();
    for (const fn of cleanups.reverse()) {
      try { fn(); } catch { /* ignore */ }
    }
  };
}

function clampFont(n) {
  n = Number(n) || 13;
  return Math.max(FONT_MIN, Math.min(FONT_MAX, Math.round(n)));
}
